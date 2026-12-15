package exclude

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func TestPath(t *testing.T) {
	r := Default()
	excluded := []string{".env", ".env.local", "app/.ENV.production", "certs/server.pem", "tls.key", "id_rsa",
		"home/.ssh/config", "id_ed25519.pub", "secrets.yaml", "config/Secrets.json", "credentials.json",
		".git/config", "sub/.git/HEAD", "x.p12", "infra/prod.tfstate", ".npmrc", ".netrc"}
	for _, p := range excluded {
		if r.Path(p) == "" {
			t.Errorf("%s should be excluded", p)
		}
	}
	allowed := []string{"main.go", "README.md", "env.go", "src/keyboard.ts", "docs/secret-sauce.md",
		"environment.md", "pkg/keys.go", "monkey.txt", "lua/codeshow/init.lua", ".gitignore", ".github/workflows/ci.yml"}
	for _, p := range allowed {
		if reason := r.Path(p); reason != "" {
			t.Errorf("%s should be allowed, got %q", p, reason)
		}
	}
	r.Extra = []string{"*.sqlite", "private/*"}
	if r.Path("db.sqlite") == "" || r.Path("private/notes.md") == "" || r.Path("public/notes.md") != "" {
		t.Error("extra patterns")
	}
}

func TestContent(t *testing.T) {
	r := Default()
	if r.Content([]byte("package main\n")) != "" {
		t.Error("text rejected")
	}
	if r.Content([]byte("a\x00b")) == "" {
		t.Error("binary accepted")
	}
	if r.Content(make([]byte, MaxFileSize+1)) == "" {
		t.Error("large accepted")
	}
	if r.Content([]byte("x\n-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n")) == "" {
		t.Error("private key accepted")
	}
}

// The Neovim plugin carries the same lists; make sure they did not drift apart.
func TestRulesMatchLua(t *testing.T) {
	b, err := os.ReadFile("../../lua/codeshow/exclude.lua")
	if err != nil {
		t.Skip("plugin not present:", err)
	}
	src := string(b)
	block := func(name string) []string {
		re := regexp.MustCompile(`(?s)M\.` + name + `\s*=\s*\{(.*?)\n\}`)
		m := re.FindStringSubmatch(src)
		if m == nil {
			t.Fatalf("M.%s not found in exclude.lua", name)
		}
		var out []string
		for _, q := range regexp.MustCompile(`"([^"]*)"`).FindAllStringSubmatch(m[1], -1) {
			out = append(out, q[1])
		}
		return out
	}
	if got, want := strings.Join(block("patterns"), ","), strings.Join(Patterns, ","); got != want {
		t.Errorf("patterns differ\nlua: %s\ngo:  %s", got, want)
	}
	if got, want := strings.Join(block("dirs"), ","), strings.Join(DirNames, ","); got != want {
		t.Errorf("dirs differ\nlua: %s\ngo:  %s", got, want)
	}
}

// Review fixes: name patterns cover folders, and any "BEGIN … PRIVATE KEY" header is caught.
var reviewPaths = map[string]bool{ // path -> excluded
	"secrets/db.yaml": true, "config/Credentials/prod.json": true, ".env/settings.py": true,
	"deploy/id_rsa_keys/a.txt": true, "src/secretary/main.go": false, "pkg/creds.go": false,
	"environment/main.go": false,
}

var reviewContents = map[string]bool{ // content -> excluded
	"-----BEGIN SSH2 ENCRYPTED PRIVATE KEY-----\nabc\n": true,
	"x\n-----BEGIN OPENSSH PRIVATE KEY-----\n":          true,
	"PuTTY-User-Key-File-3: ssh-ed25519\n":              true,
	"-----BEGIN PUBLIC KEY-----\nabc\n":                 false,
	"// talks about a private key\n":                    false,
}

func TestFolderPatternsAndKeyHeaders(t *testing.T) {
	r := Default()
	for p, want := range reviewPaths {
		if got := r.Path(p) != ""; got != want {
			t.Errorf("Path(%q) excluded=%v, want %v", p, got, want)
		}
	}
	for c, want := range reviewContents {
		if got := r.Content([]byte(c)) != ""; got != want {
			t.Errorf("Content(%q) excluded=%v, want %v", c, got, want)
		}
	}
}

// The Lua rules give the same answers (run through a real headless Neovim when available).
func TestLuaRulesAgree(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	root, _ := filepath.Abs("../..")
	type tc struct {
		Kind, In string
		Want     bool
	}
	var cases []tc
	for p, w := range reviewPaths {
		cases = append(cases, tc{"path", p, w})
	}
	for c, w := range reviewContents {
		cases = append(cases, tc{"content", c, w})
	}
	in, _ := json.Marshal(cases)
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "cases.json"), in, 0o600)
	script := `vim.opt.rtp:prepend(` + strconv.Quote(root) + `)
local ex = require("codeshow.exclude")
local cases = vim.json.decode(table.concat(vim.fn.readfile(` + strconv.Quote(filepath.Join(dir, "cases.json")) + `, "b"), "\n"))
local bad = {}
for _, c in ipairs(cases) do
  local got = (c.Kind == "path" and ex.path(c.In) or ex.content(c.In)) ~= nil
  if got ~= c.Want then table.insert(bad, c.Kind .. " " .. c.In) end
end
vim.fn.writefile({ vim.json.encode(bad) }, ` + strconv.Quote(filepath.Join(dir, "out.json")) + `)
vim.cmd("qa!")`
	os.WriteFile(filepath.Join(dir, "t.lua"), []byte(script), 0o600)
	cmd := exec.Command(nvim, "--headless", "--clean", "-l", filepath.Join(dir, "t.lua"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nvim: %v %s", err, out)
	}
	out, err := os.ReadFile(filepath.Join(dir, "out.json"))
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.TrimSpace(string(out)); s != "[]" && s != "{}" {
		t.Errorf("Lua rules disagree with Go on: %s", s)
	}
}

// SiteContent (landing-page files for publish, D143): binary is fine, size and private keys are not.
func TestSiteContent(t *testing.T) {
	r := Default()
	font := []byte("wOF2\x00\x01\x00\x00font")
	if got := r.Content(font); got != "binary" {
		t.Fatalf("Content(font) = %q, want binary", got)
	}
	if got := r.SiteContent(font); got != "" {
		t.Fatalf("SiteContent(font) = %q, want allowed", got)
	}
	if got := r.SiteContent([]byte("\x89PNG\x00\x00-----BEGIN RSA PRIVATE KEY-----\n")); got != "contains a private key" {
		t.Fatalf("SiteContent(key in binary) = %q", got)
	}
	if got := r.SiteContent(make([]byte, MaxFileSize+1)); !strings.HasPrefix(string(got), "larger than") {
		t.Fatalf("SiteContent(big) = %q", got)
	}
}
