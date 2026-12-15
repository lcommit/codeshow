package userconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func scratch(t *testing.T) string {
	t.Helper()
	d, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", filepath.Join(d, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(d, "home", ".config"))
	t.Setenv("CODESHOW_USER_CONFIG", "")
	t.Setenv("CODESHOW_KEY", "")
	os.MkdirAll(filepath.Join(d, "home"), 0o755)
	return d
}

func TestRoundTripAndComments(t *testing.T) {
	scratch(t)
	c := &Config{Server: "https://cs.example", Projects: []Project{{Path: "/w/app", Only: []string{"src/", "./docs"}, Exclude: []string{"notes"}, AutoStart: true}}}
	if err := Save(c); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(Path())
	for _, want := range []string{"# codeshow settings", "Your key is NOT in this file", "auto_start = true", `only = ["docs", "src"]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("config file lacks %q:\n%s", want, b)
		}
	}
	if st, _ := os.Stat(Path()); st.Mode().Perm() != 0o600 {
		t.Errorf("config mode %v", st.Mode().Perm())
	}
	got, exists, err := Load()
	if err != nil || !exists {
		t.Fatal(err, exists)
	}
	if got.Server != c.Server || got.Theme != "dark" || !reflect.DeepEqual(got.Projects[0].Only, []string{"docs", "src"}) || !got.Projects[0].AutoStart {
		t.Fatalf("round trip: %+v", got)
	}
}

func TestLoadRejectsUnknownKeysAndMissingIsEmpty(t *testing.T) {
	d := scratch(t)
	c, exists, err := Load()
	if err != nil || exists || c.Server != "" {
		t.Fatalf("missing file: %v %v %+v", err, exists, c)
	}
	p := filepath.Join(d, "bad.toml")
	os.WriteFile(p, []byte("server = \"x\"\nsharre = true\n"), 0o600)
	if _, _, err := LoadFile(p); err == nil || !strings.Contains(err.Error(), "sharre") {
		t.Fatalf("typo accepted: %v", err)
	}
	os.WriteFile(p, []byte("[[project]]\npath = \"~/src/app\"\n"), 0o600)
	c, _, err = LoadFile(p)
	if err != nil || c.Projects[0].Path != filepath.Join(Home(), "src/app") {
		t.Fatalf("~ not expanded: %v %+v", err, c)
	}
}

func TestAllowedShareUnshare(t *testing.T) {
	p := &Project{Path: "/w/app"}
	if !p.Allowed("a/b.go") {
		t.Fatal("default must share")
	}
	p.Only = []string{"src"}
	if p.Allowed("docs/x.md") || !p.Allowed("src/a.go") || p.Allowed("srcx/a.go") {
		t.Fatal("only")
	}
	// :Codeshow share on a file outside `only` adds it to share.
	if !p.ShareRel("docs/x.md") || !p.Allowed("docs/x.md") || !reflect.DeepEqual(p.Share, []string{"docs/x.md"}) {
		t.Fatalf("share: %+v", p)
	}
	// unshare removes it again.
	if !p.UnshareRel("docs/x.md") || p.Allowed("docs/x.md") || len(p.Share) != 0 {
		t.Fatalf("unshare: %+v", p)
	}
	// unshare inside an `only` folder excludes; share again removes the exclusion.
	p.UnshareRel("src/secret_plan.md")
	if p.Allowed("src/secret_plan.md") || !reflect.DeepEqual(p.Exclude, []string{"src/secret_plan.md"}) {
		t.Fatalf("unshare in only: %+v", p)
	}
	p.ShareRel("src/secret_plan.md")
	if !p.Allowed("src/secret_plan.md") || len(p.Exclude) != 0 || len(p.Share) != 0 {
		t.Fatalf("reshare: %+v", p)
	}
	// A file inside an excluded folder can be shared on its own.
	p = &Project{Exclude: []string{"notes"}}
	p.ShareRel("notes/public.md")
	if !p.Allowed("notes/public.md") || p.Allowed("notes/private.md") {
		t.Fatalf("share inside excluded folder: %+v", p)
	}
	// A file can be unshared inside a shared folder.
	p = &Project{Only: []string{"src"}, Share: []string{"docs"}}
	p.UnshareRel("docs/draft.md")
	if p.Allowed("docs/draft.md") || !p.Allowed("docs/final.md") {
		t.Fatalf("unshare inside shared folder: %+v", p)
	}
	p = &Project{Exclude: []string{"notes"}}
	p.ShareRel("notes/public.md")
	// Unsharing a folder drops shares below it.
	p.UnshareRel("notes")
	if p.Allowed("notes/public.md") {
		t.Fatalf("unshare folder: %+v", p)
	}
}

func TestUnsafeRoots(t *testing.T) {
	d := scratch(t)
	home := Home()
	for _, bad := range []string{home, filepath.Dir(home), "/", d} {
		if UnsafeRoot(bad) == "" {
			t.Errorf("%s accepted", bad)
		}
	}
	proj := filepath.Join(home, "src", "app")
	os.MkdirAll(proj, 0o755)
	if why := UnsafeRoot(proj); why != "" {
		t.Errorf("project refused: %s", why)
	}
	// A symlink to the home folder is still the home folder.
	link := filepath.Join(home, "src", "sneaky")
	os.Symlink(home, link)
	if UnsafeRoot(link) == "" {
		t.Error("symlink to home accepted")
	}
}

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
}

func TestShareFileRules(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	scratch(t)
	proj := filepath.Join(Home(), "src", "app")
	os.MkdirAll(filepath.Join(proj, "docs"), 0o755)
	git(t, proj, "init", "-q")
	write := func(rel, s string) string {
		p := filepath.Join(proj, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(s), 0o644)
		return p
	}
	write(".gitignore", "build/\n")
	readme := write("README.md", "hi\n")
	notes := write("docs/notes.md", "n\n")
	env := write(".env", "TOKEN=x\n")
	pem := write("docs/id.txt", "-----BEGIN OPENSSH PRIVATE KEY-----\nxx\n")
	built := write("build/out.js", "x\n")

	c := &Config{Server: "https://x", Projects: []Project{{Path: proj, Only: []string{"README.md"}}}}
	Save(c)
	if r := ShareFile(notes, true); !r.OK || !r.Changed || r.Rel != "docs/notes.md" {
		t.Fatalf("share notes: %+v", r)
	}
	c, _, _ = Load()
	if !c.Projects[0].Allowed("docs/notes.md") {
		t.Fatalf("not saved: %+v", c.Projects[0])
	}
	if r := ShareFile(readme, true); !r.OK || r.Changed {
		t.Fatalf("already shared: %+v", r)
	}
	for path, want := range map[string]string{env: ".env", pem: "private key", built: "ignored by git"} {
		r := ShareFile(path, true)
		if r.OK || !strings.Contains(r.Reason, want) {
			t.Errorf("%s: want refusal mentioning %q, got %+v", path, want, r)
		}
	}
	if r := ShareFile(Home()+"/.zshrc", true); r.OK {
		t.Errorf("file outside any project shared: %+v", r)
	}
	if r := ShareFile(notes, false); !r.OK || !r.Changed {
		t.Fatalf("unshare: %+v", r)
	}
	c, _, _ = Load()
	if c.Projects[0].Allowed("docs/notes.md") {
		t.Fatal("unshare not saved")
	}
	// The key file itself is never shareable, wherever it is.
	WriteKey("cs_live_abcdefghijklmnopqrstuvwxyz")
	if why := Refusal(filepath.Dir(KeyFile()), "key"); why == "" {
		t.Error("key file shareable")
	}
}

func TestKeyFile(t *testing.T) {
	scratch(t)
	if err := WriteKey("cs_live_secret0000000000"); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(KeyFile())
	dir, _ := os.Stat(filepath.Dir(KeyFile()))
	if st.Mode().Perm() != 0o600 || dir.Mode().Perm() != 0o700 {
		t.Fatalf("modes: file %v dir %v", st.Mode().Perm(), dir.Mode().Perm())
	}
	if ReadKey() != "cs_live_secret0000000000" {
		t.Fatal("read back")
	}
	if KeyHint("cs_live_secret0000000000") != "cs_live_se…" {
		t.Fatal(KeyHint("cs_live_secret0000000000"))
	}
	// The key is never written into config.toml.
	Save(&Config{Server: "https://x"})
	b, _ := os.ReadFile(Path())
	if strings.Contains(string(b), "cs_live_secret") {
		t.Fatal("key in config file")
	}
}

func TestShareRefusedWithoutGitWhenIgnoreRulesExist(t *testing.T) {
	d := scratch(t)
	proj := filepath.Join(d, "home", "proj")
	os.MkdirAll(proj, 0o755)
	os.WriteFile(filepath.Join(proj, ".gitignore"), []byte("local.json\n"), 0o644)
	os.WriteFile(filepath.Join(proj, "local.json"), []byte("{}\n"), 0o644)
	c := &Config{Projects: []Project{{Path: proj, Only: []string{"src"}}}}
	if err := Save(c); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Join(d, "no-tools"))
	res := ShareFile(filepath.Join(proj, "local.json"), true)
	if res.OK || !strings.Contains(res.Reason, "git is not installed") {
		t.Fatalf("shared without checking .gitignore: %+v", res)
	}
}
