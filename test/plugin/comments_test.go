package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/comments"
)

// TestPluginComments runs comments.lua: :Codeshow open <comment link> in a headless Neovim with
// the real codeshow program (D213). The comments land on the right lines of the matching buffers;
// a changed local file is warned about and its lines mapped; a missing one is reported; the link
// reaches the program on stdin (never argv) and nothing calls curl.
func TestPluginComments(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	repo, _ := filepath.Abs("../..")
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(tmp, "bin", "codeshow-real")
	if b, err := exec.Command("go", "build", "-o", bin, "../../cmd/codeshow").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, b)
	}
	// Wrappers that record how they were called.
	wrap := filepath.Join(tmp, "bin", "codeshow")
	os.WriteFile(wrap, []byte("#!/bin/sh\necho \"$@\" >> "+filepath.Join(tmp, "argv.log")+"\nexec "+bin+" \"$@\"\n"), 0o755)
	curl := filepath.Join(tmp, "bin", "curl")
	os.WriteFile(curl, []byte("#!/bin/sh\necho \"$@\" >> "+filepath.Join(tmp, "curl.log")+"\nexit 7\n"), 0o755)

	proj := filepath.Join(tmp, "proj")
	write := func(p, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(proj, p)), 0o755)
		os.WriteFile(filepath.Join(proj, p), []byte(s), 0o644)
	}
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	main := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hi\")\n\tfor i := 0; i < 3; i++ {\n\t\tfmt.Println(i)\n\t}\n}\n"
	write("main.go", main)
	// The streamer's copy of util.go gained two lines at the top since the viewer commented.
	util := "package main\n\nfunc add(a, b int) int {\n\treturn a + b\n}\n"
	write("util.go", "package main\n\n// helpers\n// more helpers\nfunc add(a, b int) int {\n\treturn a + b\n}\n")
	os.MkdirAll(filepath.Join(proj, ".git"), 0o755)

	set := &comments.Set{Source: comments.Source{Kind: comments.KindSnapshot, ID: strings.Repeat("ab", 32)}, Title: "demo", Author: "alice",
		Files: []comments.File{
			{Path: "main.go", SHA256: sum(main), Comments: []comments.Comment{
				{Line: 7, End: 9, Time: 1765810800, Text: "This loop prints 0..2.\nIntended?", Excerpt: "for i := 0; i < 3; i++ {\n  fmt.Println(i)\n}"},
				{Line: 1, End: 1, Time: 1765810860, Text: "package docs?", Excerpt: "package main"},
			}},
			{Path: "util.go", SHA256: sum(util), Comments: []comments.Comment{
				{Line: 3, End: 5, Time: 1765810900, Text: "Could be generic.", Excerpt: "func add(a, b int) int {\n  return a + b\n}"},
			}},
			{Path: "gone.go", SHA256: sum("x"), Comments: []comments.Comment{{Line: 1, End: 1, Time: 1765810900, Text: "?"}}},
		}}
	payload, err := comments.Encode(set)
	if err != nil {
		t.Fatal(err)
	}
	link := "https://code.example/session/#c=" + payload
	out := filepath.Join(tmp, "out.json")
	cmd := exec.Command(nvim, "--headless", "--clean", "-l", "comments.lua", repo, proj, out, link, wrap, curl)
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+filepath.Join(tmp, "xdg"), "XDG_STATE_HOME="+filepath.Join(tmp, "state"),
		"XDG_DATA_HOME="+filepath.Join(tmp, "data"), "CODESHOW_KEY=", "CODESHOW_CONFIG="+filepath.Join(tmp, "none.toml"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nvim: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.TrimSpace(string(b)); s != "[]" && s != "{}" {
		t.Fatalf("plugin checks failed: %s", s)
	}
	argv, _ := os.ReadFile(filepath.Join(tmp, "argv.log"))
	if !strings.Contains(string(argv), "comments --json --dir") || strings.Contains(string(argv), payload[:20]) {
		t.Fatalf("the program's argv: %q (the link must go on stdin)", argv)
	}
	if c, _ := os.ReadFile(filepath.Join(tmp, "curl.log")); len(c) > 0 {
		t.Fatalf("curl was called: %s", c)
	}
}
