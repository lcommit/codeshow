// Package publish exports a frozen snapshot (plus the viewer bundle in view/ and a root page: the
// landing page or a small forwarder, see layout.go) into a local checkout of the GitHub Pages
// branch and pushes it. It only runs with a review.Approval for the exact
// plan that was shown (see internal/review); there is no other entry point.
package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/exclude"
	"github.com/lcommit/codeshow/internal/review"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// Plan is everything a publish will do, computed before the review.
type Plan struct {
	Cfg      config.Publish
	Hash     string
	Title    string
	Manifest []byte
	M        *snapshot.Manifest
	Excluded []string
	Viewer   fs.FS
	Site     fs.FS    // landing page for the root, or nil (a forwarding page is written)
	SiteList []string // files of Site that are copied (view/ excluded)
	Link     string
	Summary  *review.Summary
	st       *store.Store
}

func humanSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

func git(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// NewPlan loads and checks the snapshot and builds the review summary.
func NewPlan(ctx context.Context, st *store.Store, cfg config.Publish, hash string, viewer fs.FS, rules *exclude.Rules) (*Plan, error) {
	if cfg.Remote == "" {
		return nil, errors.New("no Pages repository configured: set [publish] remote = \"git@github.com:OWNER/REPO.git\" in the config file")
	}
	b, _, err := st.Manifest(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", hash, err)
	}
	m, err := snapshot.Decode(b, hash)
	if err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", hash, err)
	}
	p := &Plan{Cfg: cfg, Hash: hash, Title: snapshot.CleanText(m.Title), Manifest: b, M: m, Viewer: viewer, st: st}
	finals, _ := st.ListFinal(ctx, 0)
	for _, f := range finals {
		if f.Hash == hash {
			p.Excluded = f.Excluded
		}
	}
	if cfg.SiteURL != "" {
		p.Link = strings.TrimSuffix(cfg.SiteURL, "/") + "/" + ViewerPath + "/#s=" + hash
	}

	var problems []string
	if _, err := exec.LookPath("git"); err != nil {
		problems = append(problems, "git is not installed")
	}
	if viewer == nil {
		problems = append(problems, "no viewer bundle (set viewer_dir or build with -tags embedviewer)")
	} else if _, err := fs.Stat(viewer, "index.html"); err != nil {
		problems = append(problems, "the viewer bundle has no index.html")
	}
	if cfg.SiteDir != "" {
		p.Site = os.DirFS(cfg.SiteDir)
		if _, err := fs.Stat(p.Site, "index.html"); err != nil {
			problems = append(problems, fmt.Sprintf("site_dir %s has no index.html (build it with scripts/build-site.sh)", cfg.SiteDir))
		} else if list, err := siteFiles(p.Site); err != nil {
			problems = append(problems, fmt.Sprintf("site_dir %s: %v", cfg.SiteDir, err))
		} else {
			p.SiteList = list
			for _, f := range list {
				if reason := rules.Path(f); reason != "" {
					problems = append(problems, fmt.Sprintf("site_dir: %s would be published but is excluded (%s)", f, reason))
				} else if data, err := fs.ReadFile(p.Site, f); err != nil {
					problems = append(problems, fmt.Sprintf("site_dir: %s: %v", f, err))
				} else if reason := rules.SiteContent(data); reason != "" { // fonts and images are fine here
					problems = append(problems, fmt.Sprintf("site_dir: %s: %s", f, reason))
				}
			}
		}
	}
	if m.Ended == "" {
		problems = append(problems, "this snapshot is not frozen (the session has not ended)")
	}
	if st.ManifestThrowaway(ctx, hash) {
		problems = append(problems, "this belongs to a throwaway session: throwaway sessions are never exported")
	}
	for _, f := range m.Files {
		if reason := rules.Path(f.Path); reason != "" {
			problems = append(problems, fmt.Sprintf("%s would be published but is excluded (%s)", f.Path, reason))
		}
		data, err := st.ReadBlob(f.SHA256)
		if err != nil || snapshot.Hash(data) != f.SHA256 {
			problems = append(problems, fmt.Sprintf("%s: blob missing or corrupt in the data dir", f.Path))
		} else if reason := rules.Content(data); reason != "" {
			problems = append(problems, fmt.Sprintf("%s: %s", f.Path, reason))
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.Checkout, ".git")); err == nil {
		if url, err := git(cfg.Checkout, "remote", "get-url", "origin"); err != nil || url != cfg.Remote {
			problems = append(problems, fmt.Sprintf("the local checkout %s points at %q, not %q", cfg.Checkout, url, cfg.Remote))
		}
		problems = append(problems, checkoutProblems(cfg)...)
	}

	files := make([]string, len(m.Files))
	for i, f := range m.Files {
		files[i] = fmt.Sprintf("%-60s %9s", f.Path, humanSize(f.Size))
	}
	// Titles and excluded names come from clients: never let them carry terminal escapes into
	// the review (older data was stored before the server cleaned them).
	excluded := make([]string, len(p.Excluded))
	for i, e := range p.Excluded {
		excluded[i] = snapshot.CleanText(e)
	}
	sort.Strings(excluded)
	link := p.Link
	if link == "" {
		link = "(set [publish] site_url to show the link)"
	}
	bundle := "missing"
	if viewer != nil {
		if bi, err := fs.ReadFile(viewer, "BUILD-INFO.txt"); err == nil {
			lines := strings.Split(strings.TrimSpace(string(bi)), "\n")
			if len(lines) > 1 {
				bundle = strings.TrimSpace(strings.TrimPrefix(lines[1], "viewer: "))
			}
		} else {
			bundle = "present"
		}
	}
	root := "a small page that forwards old links (/#s=…) to view/ (set `site_dir` in [publish] for the landing page)"
	if p.Site != nil {
		root = fmt.Sprintf("the landing page from %s (%d files; it forwards old /#s=… links to view/)", cfg.SiteDir, len(p.SiteList))
	}
	p.Summary = &review.Summary{
		Title:   "Publish a snapshot to GitHub Pages",
		Warning: "Everything listed here becomes PUBLIC on the internet, permanently (git history, caches, forks).",
		Facts: [][2]string{
			{"Snapshot", hash},
			{"Title", snapshot.CleanText(m.Title)},
			{"Recorded", strings.TrimSpace(m.Started + " → " + m.Ended)},
			{"Files", fmt.Sprintf("%d (%s)", len(m.Files), humanSize(m.TotalSize()))},
			{"Kept private", fmt.Sprintf("%d files excluded by codeshow", len(excluded))},
			{"Repository", cfg.Remote},
			{"Branch", cfg.Branch},
			{"Checkout", cfg.Checkout},
			{"Viewer", bundle + " → view/"},
			{"Site root", root},
			{"Public link", link},
		},
		Lists: []List{
			{Title: "Files that become public", Items: files, Empty: "(no files)"},
			{Title: "Kept private (excluded, NOT published)", Items: excluded, Empty: "(the editor reported no excluded files)"},
		},
		Checklist: []string{
			"Every file listed may be public forever.",
			"None of these files contain secrets, tokens, passwords or personal data.",
			fmt.Sprintf("Pushing to %s (branch %s) is what I intend.", cfg.Remote, cfg.Branch),
			"A GitHub Pages site is public even if the repository is private.",
		},
		Problems: problems,
		Confirm:  fmt.Sprintf("Publish %d files to %s now?", len(m.Files), cfg.Remote),
		Action:   "Publish",
	}
	if p.Site != nil {
		p.Summary.Lists = append(p.Summary.Lists, List{Title: "Landing page files (site root, public)", Items: p.SiteList, Empty: "(none)"})
		p.Summary.Confirm = fmt.Sprintf("Publish %d files and the landing page (%d files) to %s now?", len(m.Files), len(p.SiteList), cfg.Remote)
	}
	return p, nil
}

// List aliases review.List for brevity above.
type List = review.List

// Execute performs the publish. It refuses without an approval for this plan's summary.
func Execute(ctx context.Context, p *Plan, a review.Approval, log io.Writer) error {
	if !a.Approves(p.Summary.ID()) {
		return errors.New("refusing to publish without an approval from the review")
	}
	if len(p.Summary.Problems) > 0 {
		return errors.New("refusing to publish: pre-flight check failed")
	}
	c := p.Cfg
	say := func(format string, args ...any) { fmt.Fprintf(log, format+"\n", args...) }

	heads, err := git("", "ls-remote", "--heads", c.Remote, c.Branch)
	if err != nil {
		return err
	}
	remoteHasBranch := heads != ""
	if _, err := os.Stat(filepath.Join(c.Checkout, ".git")); err != nil {
		say("cloning %s into %s", c.Remote, c.Checkout)
		if err := os.MkdirAll(filepath.Dir(c.Checkout), 0o755); err != nil {
			return err
		}
		if _, err := git("", "clone", "--quiet", "--no-checkout", c.Remote, c.Checkout); err != nil {
			return err
		}
	} else if _, err := git(c.Checkout, "fetch", "--quiet", "origin"); err != nil {
		return err
	}
	if url, err := git(c.Checkout, "remote", "get-url", "origin"); err != nil || url != c.Remote {
		return fmt.Errorf("checkout %s points at %q, not %q", c.Checkout, url, c.Remote)
	}
	if remoteHasBranch {
		if _, err := git(c.Checkout, "checkout", "--quiet", "-B", c.Branch, "origin/"+c.Branch); err != nil {
			return err
		}
		if _, err := git(c.Checkout, "reset", "--quiet", "--hard", "origin/"+c.Branch); err != nil {
			return err
		}
	} else {
		if _, err := git(c.Checkout, "checkout", "--quiet", "--orphan", c.Branch); err != nil {
			// already on the orphan branch from an earlier failed attempt
			if cur, _ := git(c.Checkout, "symbolic-ref", "--short", "HEAD"); cur != c.Branch {
				return err
			}
		}
	}

	// Nothing that was not in the review may be committed: drop untracked leftovers (an earlier
	// failed run, files dropped into the checkout by hand).
	if _, err := git(c.Checkout, "clean", "-ffdxq"); err != nil {
		return err
	}

	// Replace everything except .git, snapshots/ and CNAME (this also removes a viewer bundle at the
	// root from before D138), then write the root page, view/ and the snapshot.
	entries, err := os.ReadDir(c.Checkout)
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch e.Name() {
		case ".git", "snapshots", "CNAME":
			continue
		}
		if err := os.RemoveAll(filepath.Join(c.Checkout, e.Name())); err != nil {
			return err
		}
	}
	say("copying the viewer bundle into %s/", ViewerPath)
	vfiles, err := viewerFiles(p.Viewer)
	if err != nil {
		return err
	}
	for _, f := range vfiles {
		if err := copyFile(p.Viewer, f, filepath.Join(c.Checkout, filepath.FromSlash(viewerTarget(f)))); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(c.Checkout, ViewerPath, "site.json"), []byte(viewerSiteJSON), 0o644); err != nil {
		return err
	}
	if p.Site != nil {
		say("copying the landing page (%d files)", len(p.SiteList))
		for _, f := range p.SiteList {
			if err := copyFile(p.Site, f, filepath.Join(c.Checkout, filepath.FromSlash(f))); err != nil {
				return err
			}
		}
	} else if err := os.WriteFile(filepath.Join(c.Checkout, "index.html"), ForwarderHTML(), 0o644); err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(c.Checkout, ".nojekyll"), nil, 0o644)
	dir := filepath.Join(c.Checkout, "snapshots", p.Hash)
	say("writing snapshots/%s (%d files)", p.Hash, len(p.M.Files))
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), p.Manifest, 0o644); err != nil {
		return err
	}
	for _, f := range p.M.Files {
		data, err := p.st.ReadBlob(f.SHA256)
		if err != nil || snapshot.Hash(data) != f.SHA256 {
			return fmt.Errorf("blob for %s is missing or corrupt", f.Path)
		}
		if err := os.WriteFile(filepath.Join(dir, "blobs", f.SHA256), data, 0o644); err != nil {
			return err
		}
	}
	// Read back and verify what will be committed.
	if b, err := os.ReadFile(filepath.Join(dir, "manifest.json")); err != nil || snapshot.Hash(b) != p.Hash {
		return errors.New("written manifest does not verify")
	}

	if _, err := git(c.Checkout, "add", "-A"); err != nil {
		return err
	}
	// Last line of defence: every added or changed path must be the viewer bundle or this snapshot.
	expected, err := expectedPaths(p)
	if err != nil {
		return err
	}
	staged, err := git(c.Checkout, "diff", "--cached", "--name-only", "--no-renames", "--diff-filter=d", "-z")
	if err != nil {
		return err
	}
	for _, f := range strings.Split(staged, "\x00") {
		if f != "" && !expected[f] {
			_, _ = git(c.Checkout, "reset", "--quiet")
			return fmt.Errorf("refusing to publish: %s is staged but was not in the review", f)
		}
	}
	if _, err := git(c.Checkout, "diff", "--cached", "--quiet"); err == nil {
		say("nothing changed (this snapshot and bundle are already published)")
	} else {
		args := []string{}
		if email, _ := git(c.Checkout, "config", "user.email"); email == "" {
			args = append(args, "-c", "user.name=codeshow", "-c", "user.email=codeshow@localhost")
		}
		msg := fmt.Sprintf("codeshow: publish snapshot %s (%s)", p.Hash[:12], p.Title)
		if _, err := git(c.Checkout, append(args, "commit", "--quiet", "-m", msg)...); err != nil {
			return err
		}
	}
	say("pushing %s to %s", c.Branch, c.Remote)
	// Push to the reviewed URL itself, not "origin": a pushurl or pushInsteadOf could redirect it.
	if _, err := git(c.Checkout, "push", "--quiet", c.Remote, "HEAD:refs/heads/"+c.Branch); err != nil {
		return err
	}
	head, _ := git(c.Checkout, "rev-parse", "HEAD")
	remote, err := git("", "ls-remote", "--heads", c.Remote, c.Branch)
	if err != nil || !strings.HasPrefix(remote, head) {
		return fmt.Errorf("push did not land: remote has %q, local %s", remote, head)
	}
	say("published %s at commit %s", p.Hash, head[:12])
	if p.Link != "" {
		say("link: %s", p.Link)
	}
	return nil
}

func copyFile(src fs.FS, path, target string) error {
	b, err := fs.ReadFile(src, path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.WriteFile(target, b, 0o644)
}

// checkoutProblems refuses an existing checkout that is not a dedicated, clean clone on the Pages
// branch: publishing from another branch would carry its files along, and cleaning it would
// destroy work.
func checkoutProblems(cfg config.Publish) []string {
	var out []string
	if cur, err := git(cfg.Checkout, "symbolic-ref", "--short", "HEAD"); err != nil || cur != cfg.Branch {
		out = append(out, fmt.Sprintf("the local checkout %s is on branch %q, not %q; use a dedicated clone for Pages (or delete it and let codeshow clone)", cfg.Checkout, cur, cfg.Branch))
	}
	if st, err := git(cfg.Checkout, "status", "--porcelain", "--ignored", "--untracked-files=all"); err != nil || st != "" {
		out = append(out, fmt.Sprintf("the local checkout %s has uncommitted or untracked files; clean it (git -C %s status) or delete it", cfg.Checkout, cfg.Checkout))
	}
	return out
}

// expectedPaths is every path a publish may add or change: the viewer bundle in view/, the root
// page (landing page files or the forwarder), .nojekyll and the reviewed snapshot.
func expectedPaths(p *Plan) (map[string]bool, error) {
	exp := map[string]bool{".nojekyll": true, "snapshots/" + p.Hash + "/manifest.json": true, ViewerPath + "/site.json": true}
	for _, f := range p.M.Files {
		exp["snapshots/"+p.Hash+"/blobs/"+f.SHA256] = true
	}
	vfiles, err := viewerFiles(p.Viewer)
	if err != nil {
		return nil, err
	}
	for _, f := range vfiles {
		exp[viewerTarget(f)] = true
	}
	if p.Site != nil {
		for _, f := range p.SiteList {
			exp[f] = true
		}
	} else {
		exp["index.html"] = true
	}
	return exp, nil
}
