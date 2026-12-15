package plugin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestPluginLiveDrops runs live.lua: what the plugin hands `codeshow agent` (a fake one) when a
// buffer stops being shared.
func TestPluginLiveDrops(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo, _ := filepath.Abs("../..")
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	out := filepath.Join(tmp, "out.json")
	cmd := exec.Command(nvim, "--headless", "--clean", "-l", "live.lua", repo, tmp, out)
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
}
