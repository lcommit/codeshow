package userconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Regression (D155): a project reached through a symlink (/tmp vs /private/tmp on macOS) is the
// same project: `codeshow config share` keeps its `only` limits and never adds a second
// [[project]], whichever spelling config.toml and the command use.
func TestShareThroughSymlinkKeepsProject(t *testing.T) {
	d := scratch(t)
	real := filepath.Join(d, "real", "app")
	os.MkdirAll(filepath.Join(real, "src"), 0o755)
	os.MkdirAll(filepath.Join(real, "docs"), 0o755)
	os.WriteFile(filepath.Join(real, "src", "main.go"), []byte("package main\n"), 0o644)
	os.WriteFile(filepath.Join(real, "docs", "a.md"), []byte("# a\n"), 0o644)
	os.WriteFile(filepath.Join(real, "notes.md"), []byte("notes\n"), 0o644)
	if out, err := exec.Command("git", "init", "-q", real).CombinedOutput(); err != nil {
		t.Skip("git:", err, string(out))
	}
	link := filepath.Join(d, "link")
	if err := os.Symlink(filepath.Join(d, "real"), link); err != nil {
		t.Skip("symlinks:", err)
	}
	viaLink := filepath.Join(link, "app")
	for _, c := range []struct{ saved, used string }{{viaLink, real}, {real, viaLink}} {
		if err := Save(&Config{Server: "https://cs.example", Projects: []Project{{Path: c.saved, Only: []string{"src"}, Exclude: []string{}, Share: []string{}}}}); err != nil {
			t.Fatal(err)
		}
		res := ShareFile(filepath.Join(c.used, "docs", "a.md"), true)
		if !res.OK || !res.Changed || res.Rel != "docs/a.md" {
			t.Fatalf("saved %s, shared via %s: %+v", c.saved, c.used, res)
		}
		got, _, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Projects) != 1 {
			t.Fatalf("saved %s, shared via %s: %d projects (a duplicate [[project]]): %+v", c.saved, c.used, len(got.Projects), got.Projects)
		}
		p := got.Projects[0]
		if len(p.Only) != 1 || p.Only[0] != "src" {
			t.Fatalf("saved %s, shared via %s: only limits dropped: %+v", c.saved, c.used, p)
		}
		if !p.Allowed("docs/a.md") || p.Allowed("notes.md") || !p.Allowed("src/main.go") {
			t.Fatalf("rules after share: %+v", p)
		}
		// The share group as the plugin computes it, from either spelling.
		for _, dir := range []string{real, viaLink} {
			ch := got.ChosenIn(dir)
			if !ch("src/main.go") || !ch("docs/a.md") || ch("notes.md") {
				t.Fatalf("ChosenIn(%s) ignores the project's choices", dir)
			}
		}
		if got.Project(filepath.Join(c.used, "src", "new.go")) == nil {
			t.Fatalf("Project() misses a new file through %s", c.used)
		}
	}
}
