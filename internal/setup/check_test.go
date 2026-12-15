package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/userconfig"
	tea "github.com/charmbracelet/bubbletea"
)

// fakeChars builds fake token characters at run time (no real-looking token in the repository).
func fakeChars(seed uint64, set string, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		seed = seed*6364136223846793005 + 1442695040888963407
		b.WriteByte(set[(seed>>33)%uint64(len(set))])
	}
	return b.String()
}

const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

// secretProject is a git project with tokens in a shared file, in an ignored file, in a
// never-shared .env, in a file left out by `only`, and placeholders. It returns the token values
// (to check they are never printed) and the root.
func secretProject(t *testing.T) (string, []string) {
	t.Helper()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	gh := "ghp_" + fakeChars(1, alnum, 36)
	oa := "sk-proj-" + fakeChars(2, alnum, 64)
	aws := "AKIA" + fakeChars(3, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", 16)
	files := map[string]string{
		"src/config.py":   "import os\n\nOPENAI_API_KEY = \"" + oa + "\"\nX = 1\n",
		"src/deploy.sh":   "#!/bin/sh\nexport GH=" + gh + "\n# AKIAXXXXXXXXXXXXXXXX placeholder\n",
		"src/main.go":     "package main\n// api_key = \"<your key>\", sk-...\n",
		"build/out.txt":   "ignored " + aws + "\n",
		".env":            "AWS=" + aws + "\n",
		"notes/todo.md":   "left out by only: " + aws + "\n",
		".gitignore":      "build/\n",
		"src/tracked.ini": "aws_key = " + aws + "\n",
	}
	for rel, body := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	if out, err := exec.Command("git", "init", "-q", root).CombinedOutput(); err != nil {
		t.Skip("git:", err, string(out))
	}
	return root, []string{gh, oa, aws, gh[4:], oa[8:], aws[4:]}
}

func TestCheckShareGroup(t *testing.T) {
	scratch(t)
	root, values := secretProject(t)
	cfg := &userconfig.Config{Projects: []userconfig.Project{{Path: root, Only: []string{"src", ".gitignore"}}}}
	res, err := CheckProject(cfg, root)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range res.Findings {
		for _, h := range f.Hits {
			got = append(got, f.Rel+":"+itoa(h.Line)+" "+h.Name)
		}
	}
	want := "src/config.py:3 OpenAI API key|src/deploy.sh:2 GitHub token|src/tracked.ini:1 AWS access key ID"
	if strings.Join(got, "|") != want {
		t.Fatalf("findings:\n got %s\nwant %s", strings.Join(got, "|"), want)
	}
	if res.Files != 5 { // .gitignore + 4 under src/
		t.Fatalf("files = %d", res.Files)
	}
	// Without `only`, notes/todo.md is shared and found too; build/ (ignored) and .env never.
	res2, _ := CheckProject(&userconfig.Config{}, root)
	all := ""
	for _, f := range res2.Findings {
		all += f.Rel + " "
	}
	if !strings.Contains(all, "notes/todo.md") || strings.Contains(all, "build/") || strings.Contains(all, ".env") {
		t.Fatalf("findings without only: %s", all)
	}
	for _, f := range res.Findings {
		for _, h := range f.Hits {
			for _, v := range values {
				if strings.Contains(h.Name, v) {
					t.Fatal("a value in a hit")
				}
			}
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func runeKey(k string) tea.KeyMsg { return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)} }

// The setup share step shows the warning (names and lines, never the values) and flags each file.
func TestTreeWarnsAboutSecrets(t *testing.T) {
	scratch(t)
	root, values := secretProject(t)
	entries, err := ListProject(root)
	if err != nil {
		t.Fatal(err)
	}
	p := &userconfig.Project{Path: root, Only: []string{}, Exclude: []string{"notes"}, Share: []string{}}
	tr := newTree(root, entries, p, newPalette("dark"))
	tr.height = 40
	for _, r := range tr.rows {
		r.open = true
	}
	tr.flatten()
	for _, r := range tr.rows {
		r.open = true
	}
	tr.flatten()
	v := tr.View()
	for _, want := range []string{"⚠ 3 ticked file(s) look like they contain secrets", "src/config.py:3  OpenAI API key",
		"src/deploy.sh:2  GitHub token", "src/tracked.ini:1  AWS access key ID", "looks like a secret: line 3: OpenAI API key"} {
		if !strings.Contains(v, want) {
			t.Errorf("tree view lacks %q:\n%s", want, v)
		}
	}
	for _, val := range values {
		if strings.Contains(v, val) {
			t.Fatal("a token value is on the setup screen")
		}
	}
	// Unticking a file takes it out of the warning.
	for i, r := range tr.rows {
		if r.rel == "src/config.py" {
			tr.cur = i
		}
	}
	tr.Update(runeKey(" "))
	if v := tr.View(); !strings.Contains(v, "⚠ 2 ticked file(s)") || strings.Contains(v, "src/config.py:3  OpenAI") {
		t.Fatalf("after unticking config.py:\n%s", v)
	}
}
