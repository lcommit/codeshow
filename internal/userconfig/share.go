package userconfig

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lcommit/codeshow/internal/exclude"
)

// GitRoot returns the git work tree containing dir, or "".
func GitRoot(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	return filepath.Clean(strings.TrimSpace(string(out)))
}

// ProjectRoot is the project a path belongs to: the deepest configured project containing it,
// else its git work tree. ok is false when neither exists.
func (c *Config) ProjectRoot(abs string) (string, bool) {
	if p := c.Project(abs); p != nil {
		return p.Path, true
	}
	dir := abs
	if st, err := os.Stat(abs); err == nil && !st.IsDir() {
		dir = filepath.Dir(abs)
	}
	if r := GitRoot(dir); r != "" {
		return r, true
	}
	return "", false
}

func realpath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}

// Rel returns abs relative to root ('/'-separated), with symlinks resolved on both sides.
func Rel(root, abs string) (string, error) {
	rr, ra := realpath(root), realpath(abs)
	if !Within(rr, ra) {
		return "", fmt.Errorf("%s is not inside the project %s", abs, root)
	}
	rel, err := filepath.Rel(rr, ra)
	if err != nil {
		return "", err
	}
	rel = filepath.ToSlash(rel)
	if rel == "." {
		return "", errors.New("that is the project folder itself; :Codeshow start shares it")
	}
	return rel, nil
}

// Refusal returns why a file or folder can never be shared, or "": the built-in secret rules,
// .gitignore, the key file, symlinks, and (for files) size, binary content and private keys.
// These cannot be overridden by :Codeshow share.
func Refusal(root, rel string) string {
	if why := exclude.Default().Path(rel); why != "" {
		return string(why) + " (a built-in secret rule)"
	}
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if kf := realpath(KeyFile()); kf == realpath(abs) {
		return "it is your codeshow key file"
	}
	st, err := os.Lstat(abs)
	if err != nil {
		return "it does not exist"
	}
	if st.Mode()&os.ModeSymlink != 0 {
		return "it is a symlink"
	}
	if _, err := exec.LookPath("git"); err != nil && hasGitFiles(root) {
		// Without git, .gitignore cannot be checked: refuse rather than share an ignored file.
		return "git is not installed, so .gitignore cannot be checked"
	}
	if GitRoot(root) != "" && gitIgnored(root, rel) {
		return "it is ignored by git (.gitignore); ignored files are never shared"
	}
	if st.IsDir() {
		return ""
	}
	if !st.Mode().IsRegular() {
		return "it is not a regular file"
	}
	if st.Size() > exclude.MaxFileSize {
		return fmt.Sprintf("it is larger than %d bytes", exclude.MaxFileSize)
	}
	b, err := os.ReadFile(abs)
	if err != nil {
		return "it cannot be read"
	}
	if why := exclude.Default().Content(b); why != "" {
		switch {
		case why == "binary":
			return "it is a binary file"
		case strings.HasPrefix(string(why), "contains"):
			return "it " + string(why)
		default:
			return "it is " + string(why)
		}
	}
	return ""
}

// gitIgnored is true when git says rel is ignored, or when git cannot tell (submodule, beyond a
// symlink): only a definite "not ignored" shares a file.
func gitIgnored(root, rel string) bool {
	err := exec.Command("git", "-C", root, "check-ignore", "-q", "--", rel).Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false
	}
	return true
}

// ShareResult is the answer of `codeshow config share|unshare --json`.
type ShareResult struct {
	OK      bool   `json:"ok"`
	Changed bool   `json:"changed"`
	Project string `json:"project,omitempty"`
	Rel     string `json:"rel,omitempty"`
	Reason  string `json:"reason,omitempty"`
}

// ShareFile marks a file or folder shared in its project's settings (adding the project if it is
// not listed yet) and saves the config. Built-in rules are never overridden.
func ShareFile(abs string, share bool) ShareResult {
	abs, _ = filepath.Abs(abs)
	c, _, err := Load()
	if err != nil {
		return ShareResult{Reason: err.Error()}
	}
	root, ok := c.ProjectRoot(abs)
	if !ok {
		return ShareResult{Reason: "it is not inside a configured project or a git repository"}
	}
	if why := UnsafeRoot(root); why != "" {
		return ShareResult{Reason: "refusing to share " + root + ": " + why}
	}
	rel, err := Rel(root, abs)
	if err != nil {
		return ShareResult{Project: root, Reason: err.Error()}
	}
	res := ShareResult{Project: root, Rel: rel}
	if share {
		if why := Refusal(root, rel); why != "" {
			res.Reason = "not shared: " + why
			return res
		}
	}
	// Work on a copy, so an unlisted project is only added when something actually changes.
	var p Project
	if cp := c.Project(abs); cp != nil && SamePath(cp.Path, root) {
		p = *cp
	} else {
		p = Project{Path: root, Only: []string{}, Exclude: []string{}, Share: []string{}}
	}
	if share {
		res.Changed = p.ShareRel(rel)
	} else {
		res.Changed = p.UnshareRel(rel)
	}
	if !res.Changed {
		res.OK = true
		return res
	}
	*c.AddProject(root) = p
	if err := Save(c); err != nil {
		res.Reason = err.Error()
		return res
	}
	res.OK = true
	return res
}

// hasGitFiles: root is (or looks like) a git work tree with ignore rules to honour.
func hasGitFiles(root string) bool {
	for _, n := range []string{".git", ".gitignore"} {
		if _, err := os.Lstat(filepath.Join(root, n)); err == nil {
			return true
		}
	}
	return false
}

// ChosenIn returns, for a folder dir being shared, whether a path relative to dir was chosen for
// sharing by the configured projects. Same rule as the plugin's config.rules_for + allowed: the
// deepest project containing dir applies (with dir's place inside it as a prefix), and projects
// configured inside dir decide for their own files (the deepest one). No project: everything.
func (c *Config) ChosenIn(dir string) func(rel string) bool {
	root := Resolve(dir)
	base := c.Project(root)
	prefix := ""
	if base != nil {
		if r, err := filepath.Rel(Resolve(base.Path), root); err == nil && r != "." {
			prefix = filepath.ToSlash(r)
		}
	}
	type nested struct {
		prefix string
		p      *Project
	}
	var inner []nested
	for i := range c.Projects {
		pr := Resolve(c.Projects[i].Path)
		if !SamePath(pr, root) && Within(root, pr) {
			if r, err := filepath.Rel(root, pr); err == nil {
				inner = append(inner, nested{filepath.ToSlash(r), &c.Projects[i]})
			}
		}
	}
	sort.Slice(inner, func(i, j int) bool { return len(inner[i].prefix) > len(inner[j].prefix) })
	return func(rel string) bool {
		for _, n := range inner {
			if rel == n.prefix {
				return true
			}
			if strings.HasPrefix(rel, n.prefix+"/") {
				return n.p.Allowed(rel[len(n.prefix)+1:])
			}
		}
		if base == nil {
			return true
		}
		if prefix != "" {
			rel = prefix + "/" + rel
		}
		return base.Allowed(rel)
	}
}
