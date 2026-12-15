package plugin

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/userconfig"
)

// allowedCases are evaluated by Go (userconfig.Project.Allowed) and checked against the Lua
// copy (config.allowed), so the two can never drift apart.
func allowedCases() []map[string]any {
	projects := []userconfig.Project{
		{},
		{Only: []string{"src", "docs/a.md"}},
		{Exclude: []string{"notes", "tmp/x.txt"}},
		{Only: []string{"src"}, Share: []string{"docs/notes.md"}, Exclude: []string{"src/gen"}},
		{Exclude: []string{"notes"}, Share: []string{"notes/public"}},
		{Share: []string{"docs"}, Exclude: []string{"docs/draft.md"}},
	}
	rels := []string{"src/a.go", "src/gen/x.go", "srcx/a.go", "docs/a.md", "docs/ab.md", "docs/notes.md", "docs/draft.md",
		"notes/public/a.md", "notes/private.md", "tmp/x.txt", "tmp/y.txt", "README.md"}
	var out []map[string]any
	for _, p := range projects {
		p := p
		for _, r := range rels {
			out = append(out, map[string]any{"project": map[string]any{"only": p.Only, "exclude": p.Exclude, "share": p.Share}, "rel": r, "want": p.Allowed(r)})
		}
	}
	return out
}

func TestPluginOnboarding(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo, _ := filepath.Abs("../..")
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(tmp, "bin", "codeshow")
	if b, err := exec.Command("go", "build", "-o", bin, "../../cmd/codeshow").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, b)
	}
	cases := filepath.Join(tmp, "cases.json")
	cb, _ := json.Marshal(allowedCases())
	os.WriteFile(cases, cb, 0o644)
	home := filepath.Join(tmp, "home")
	os.MkdirAll(home, 0o755)
	out := filepath.Join(tmp, "out.json")
	cmd := exec.Command(nvim, "--headless", "--clean", "-l", "onboarding.lua", repo, tmp, out, bin, cases)
	var env []string
	for _, e := range os.Environ() {
		switch strings.SplitN(e, "=", 2)[0] {
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "CODESHOW_KEY", "CODESHOW_SERVER", "NVIM_APPNAME":
			continue
		}
		env = append(env, e)
	}
	cmd.Env = append(env, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local/share"), "XDG_STATE_HOME="+filepath.Join(home, ".local/state"),
		"CODESHOW_CAPTURE_FAKE=none", "CODESHOW_CLIPBOARD_READ=/bin/false", "CODESHOW_CLIPBOARD_CLEAR=/bin/false",
		"CODESHOW_BROWSER=/bin/false", "CODESHOW_SERVICE_CMD=/bin/false", "CODESHOW_PLUGIN_SITE="+filepath.Join(tmp, "nosite"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nvim: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if s := strings.TrimSpace(string(b)); s != "[]" && s != "{}" {
		var fails []string
		json.Unmarshal(b, &fails)
		t.Fatalf("plugin onboarding checks failed:\n%s", strings.Join(fails, "\n"))
	}
}
