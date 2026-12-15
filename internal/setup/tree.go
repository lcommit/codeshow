package setup

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/lcommit/codeshow/internal/exclude"
	"github.com/lcommit/codeshow/internal/secrets"
	"github.com/lcommit/codeshow/internal/userconfig"
	tea "github.com/charmbracelet/bubbletea"
)

// Entry is one file of a project and why it can never be shared ("" = it can be), plus what in
// it looks like a secret (line and kind of token, never the value).
type Entry struct {
	Rel    string
	Reason string
	Hits   []secrets.Hit
}

// walkSkip mirrors the plugin's walk_skip (folders skipped outside git).
var walkSkip = map[string]bool{"node_modules": true, "target": true, "dist": true, "build": true, "out": true,
	".venv": true, "venv": true, "__pycache__": true, ".cache": true, ".next": true, ".idea": true, ".vscode-test": true, "vendor": true}

// ListProject lists what the plugin would consider: git-tracked plus untracked-not-ignored
// files (or a walk outside git), each with the built-in reason it is never shared. Content
// checks (private keys, binaries) happen when sharing; here only names, sizes and symlinks, and
// the token search (internal/secrets) on text files that could be shared.
func ListProject(root string) ([]Entry, error) {
	var paths []string
	if userconfig.GitRoot(root) != "" {
		out, err := exec.Command("git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard").Output()
		if err != nil {
			return nil, errors.New("this is a git repository but `git ls-files` failed, so .gitignore cannot be honoured")
		}
		seen := map[string]bool{}
		for _, p := range bytes.Split(out, []byte{0}) {
			if s := string(p); s != "" && !seen[s] {
				seen[s] = true
				paths = append(paths, s)
			}
		}
	} else {
		err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != root && (walkSkip[strings.ToLower(d.Name())] || isExcludedDir(d.Name())) {
					return filepath.SkipDir
				}
				return nil
			}
			rel, _ := filepath.Rel(root, p)
			paths = append(paths, filepath.ToSlash(rel))
			if len(paths) > 50000 {
				return filepath.SkipAll
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(paths)
	rules := exclude.Default()
	kf, _ := filepath.EvalSymlinks(userconfig.KeyFile())
	out := make([]Entry, 0, len(paths))
	for _, rel := range paths {
		e := Entry{Rel: rel}
		abs := filepath.Join(root, filepath.FromSlash(rel))
		if why := rules.Path(rel); why != "" {
			e.Reason = string(why)
		} else if st, err := os.Lstat(abs); err != nil {
			continue // listed by git but deleted
		} else if st.Mode()&os.ModeSymlink != 0 {
			e.Reason = "symlink"
		} else if !st.Mode().IsRegular() {
			continue
		} else if st.Size() > exclude.MaxFileSize {
			e.Reason = fmt.Sprintf("larger than %d MB", exclude.MaxFileSize>>20)
		} else if r, _ := filepath.EvalSymlinks(abs); kf != "" && r == kf {
			e.Reason = "your codeshow key file"
		} else if b, err := os.ReadFile(abs); err == nil && rules.Content(b) == "" {
			e.Hits = secrets.Scan(b)
		}
		out = append(out, e)
	}
	return out, nil
}

func isExcludedDir(name string) bool {
	for _, d := range exclude.DirNames {
		if strings.EqualFold(d, name) {
			return true
		}
	}
	return false
}

// ---- the tree ----------------------------------------------------------------------------------

type node struct {
	name     string
	rel      string
	dir      bool
	reason   string        // file: built-in reason; dir: set when every file inside is excluded
	hits     []secrets.Hit // file: what looks like a secret in it (never the value)
	sel      bool          // files only
	open     bool
	parent   *node
	children []*node
}

// tree is the "what would be shared" picker.
type tree struct {
	root     *node
	project  string
	only     bool // "share only what is ticked" (new files elsewhere are not shared)
	cur      int
	top      int
	height   int
	note     string
	rows     []*node
	pal      palette
	finished bool
	saved    bool
}

func newTree(project string, entries []Entry, p *userconfig.Project, pal palette) *tree {
	root := &node{dir: true, open: true}
	for _, e := range entries {
		parts := strings.Split(e.Rel, "/")
		n := root
		for i, part := range parts {
			last := i == len(parts)-1
			var child *node
			for _, c := range n.children {
				if c.name == part && c.dir == !last {
					child = c
					break
				}
			}
			if child == nil {
				child = &node{name: part, rel: strings.Join(parts[:i+1], "/"), dir: !last, parent: n}
				n.children = append(n.children, child)
			}
			n = child
		}
		n.reason = e.Reason
		n.hits = e.Hits
		n.sel = e.Reason == "" && p.Allowed(e.Rel)
	}
	var fix func(n *node) bool // returns true if every file below is excluded
	fix = func(n *node) bool {
		if !n.dir {
			return n.reason != ""
		}
		sort.Slice(n.children, func(i, j int) bool {
			if n.children[i].dir != n.children[j].dir {
				return n.children[i].dir
			}
			return n.children[i].name < n.children[j].name
		})
		all := len(n.children) > 0
		for _, c := range n.children {
			if !fix(c) {
				all = false
			}
		}
		if all && n != root {
			n.reason = "nothing inside can be shared"
		}
		return all
	}
	fix(root)
	t := &tree{root: root, project: project, only: len(p.Only) > 0, height: 16, pal: pal}
	t.flatten()
	return t
}

func (t *tree) flatten() {
	t.rows = t.rows[:0]
	var walk func(n *node)
	walk = func(n *node) {
		for _, c := range n.children {
			t.rows = append(t.rows, c)
			if c.dir && c.open {
				walk(c)
			}
		}
	}
	walk(t.root)
	if t.cur >= len(t.rows) {
		t.cur = len(t.rows) - 1
	}
	if t.cur < 0 {
		t.cur = 0
	}
}

// counts returns shareable files selected / total shareable.
func counts(n *node) (sel, total int) {
	if !n.dir {
		if n.reason == "" {
			total = 1
			if n.sel {
				sel = 1
			}
		}
		return
	}
	for _, c := range n.children {
		s, t := counts(c)
		sel += s
		total += t
	}
	return
}

// secretFiles returns the ticked files that look like they contain secrets, in tree order.
func secretFiles(n *node) []*node {
	var out []*node
	if !n.dir {
		if n.reason == "" && n.sel && len(n.hits) > 0 {
			out = append(out, n)
		}
		return out
	}
	for _, c := range n.children {
		out = append(out, secretFiles(c)...)
	}
	return out
}

// hitText is "line 12: OpenAI API key" (the first hit; "+2 more" when there are more).
func hitText(hits []secrets.Hit) string {
	s := fmt.Sprintf("line %d: %s", hits[0].Line, hits[0].Name)
	if len(hits) > 1 {
		s += fmt.Sprintf(" (+%d more)", len(hits)-1)
	}
	return s
}

func setAll(n *node, v bool) {
	if !n.dir {
		if n.reason == "" {
			n.sel = v
		}
		return
	}
	for _, c := range n.children {
		setAll(c, v)
	}
}

func (t *tree) Update(msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyMsg)
	if !ok {
		return nil
	}
	t.note = ""
	var n *node
	if t.cur < len(t.rows) {
		n = t.rows[t.cur]
	}
	switch k.String() {
	case "up", "k":
		if t.cur > 0 {
			t.cur--
		}
	case "down", "j":
		if t.cur < len(t.rows)-1 {
			t.cur++
		}
	case "pgdown", "ctrl+d":
		t.cur = min(len(t.rows)-1, t.cur+t.height/2)
	case "pgup", "ctrl+u":
		t.cur = max(0, t.cur-t.height/2)
	case "right", "l":
		if n != nil && n.dir {
			n.open = true
			t.flatten()
		}
	case "left", "h":
		if n != nil && n.dir && n.open {
			n.open = false
			t.flatten()
		} else if n != nil && n.parent != nil && n.parent != t.root {
			for i, r := range t.rows {
				if r == n.parent {
					t.cur = i
				}
			}
		}
	case " ", "x":
		if n == nil {
			break
		}
		if n.reason != "" {
			t.note = n.rel + " is never shared: " + n.reason
			break
		}
		s, tot := counts(n)
		setAll(n, s < tot)
	case "a":
		setAll(t.root, true)
	case "n":
		setAll(t.root, false)
	case "o":
		t.only = !t.only
	case "enter", "s":
		t.finished, t.saved = true, true
	case "esc", "q":
		t.finished = true
	}
	if t.cur < t.top {
		t.top = t.cur
	}
	if t.cur >= t.top+t.height {
		t.top = t.cur - t.height + 1
	}
	return nil
}

func (t *tree) View() string {
	var b strings.Builder
	sel, total := counts(t.root)
	mode := "Share everything except what you untick (new files are shared)"
	if t.only {
		mode = "Share ONLY what is ticked (new files elsewhere are not shared)"
	}
	fmt.Fprintf(&b, "%s\n%s  %s\n", t.pal.title.Render("What to share in "+Short(t.project)),
		t.pal.ok.Render(fmt.Sprintf("%d of %d files shared", sel, total)), t.pal.mut.Render("· mode: "+mode))
	if sf := secretFiles(t.root); len(sf) > 0 {
		// The same warning :Codeshow start shows before going live: names and lines, never values.
		b.WriteString(t.pal.warn.Render(fmt.Sprintf("⚠ %d ticked file(s) look like they contain secrets; untick them here, "+
			"or codeshow asks before they go live:", len(sf))) + "\n")
		for i, n := range sf {
			if i == 3 {
				b.WriteString(t.pal.warn.Render(fmt.Sprintf("    … and %d more", len(sf)-3)) + "\n")
				break
			}
			b.WriteString(t.pal.warn.Render(fmt.Sprintf("    %s:%d  %s", n.rel, n.hits[0].Line, n.hits[0].Name)) + "\n")
		}
	}
	b.WriteString("\n")
	end := min(len(t.rows), t.top+t.height)
	for i := t.top; i < end; i++ {
		n := t.rows[i]
		depth := strings.Count(n.rel, "/")
		box := "[x]"
		if n.reason != "" {
			box = "[-]"
		} else if n.dir {
			s, tot := counts(n)
			switch {
			case s == 0:
				box = "[ ]"
			case s < tot:
				box = "[~]"
			}
		} else if !n.sel {
			box = "[ ]"
		}
		name := n.name
		if n.dir {
			arrow := "▸ "
			if n.open {
				arrow = "▾ "
			}
			name = arrow + name + "/"
		} else {
			name = "  " + name
		}
		line := strings.Repeat("  ", depth) + box + " " + name
		if n.reason != "" {
			line += "  (" + n.reason + ")"
		} else if !n.dir && len(n.hits) > 0 {
			line += "  ⚠ looks like a secret: " + hitText(n.hits)
		}
		switch {
		case i == t.cur:
			line = t.pal.sel.Render(line)
		case n.reason != "":
			line = t.pal.mut.Render(line)
		case !n.dir && len(n.hits) > 0 && n.sel:
			line = t.pal.warn.Render(line)
		}
		b.WriteString(line + "\n")
	}
	if len(t.rows) == 0 {
		b.WriteString(t.pal.mut.Render("(no files)") + "\n")
	}
	if len(t.rows) > t.height {
		b.WriteString(t.pal.mut.Render(fmt.Sprintf("  … %d–%d of %d", t.top+1, end, len(t.rows))) + "\n")
	}
	if t.note != "" {
		b.WriteString("\n" + t.pal.warn.Render(t.note) + "\n")
	}
	b.WriteString("\n" + t.pal.mut.Render("space tick/untick · → open · ← close · a all · n none · o only-mode · enter save · esc cancel"))
	return b.String()
}

// apply writes the selection into the project's settings.
func (t *tree) apply(p *userconfig.Project) {
	var unsel, sel []string
	var cover func(n *node)
	cover = func(n *node) {
		for _, c := range n.children {
			s, tot := counts(c)
			if tot == 0 {
				continue
			}
			switch {
			case s == tot:
				sel = append(sel, c.rel)
			case s == 0:
				unsel = append(unsel, c.rel)
			default:
				cover(c)
			}
		}
	}
	cover(t.root)
	p.Share = []string{}
	if t.only {
		p.Only, p.Exclude = sel, []string{}
		if len(sel) == 0 {
			// "only nothing" would mean "everything" ([] = no restriction): exclude everything.
			p.Only, p.Exclude = []string{}, unsel
		}
	} else {
		p.Only, p.Exclude = []string{}, unsel
	}
}
