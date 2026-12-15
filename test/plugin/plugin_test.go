// Package plugin runs the Neovim plugin's regression checks (review.lua) in a real headless
// Neovim with a stubbed HTTP layer. Skipped when nvim or git is not installed.
package plugin

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestPluginReview(t *testing.T) {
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
	cmd := exec.Command(nvim, "--headless", "--clean", "-l", "review.lua", repo, tmp, out)
	cmd.Env = append(os.Environ(), "XDG_CONFIG_HOME="+filepath.Join(tmp, "xdg"), "XDG_STATE_HOME="+filepath.Join(tmp, "state"), "CODESHOW_KEY=")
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
