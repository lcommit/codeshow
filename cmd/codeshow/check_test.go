package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func fakeTok(seed uint64, set string, n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		seed = seed*6364136223846793005 + 1442695040888963407
		b.WriteByte(set[(seed>>33)%uint64(len(set))])
	}
	return b.String()
}

// `codeshow check`: path:line and the kind of token, never the value; exit 1 on hits, 0 without;
// the project's `only` choices from config.toml are honoured; --json carries no value either.
func TestCheckCommand(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	d, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(d, "codeshow")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}
	home := filepath.Join(d, "home")
	proj := filepath.Join(home, "src", "app")
	tokA := "sk-ant-api03-" + fakeTok(5, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-", 93)
	tokB := "glpat-" + fakeTok(6, "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", 20)
	for rel, body := range map[string]string{
		"app/settings.py": "DEBUG = True\nANTHROPIC_API_KEY = '" + tokA + "'\n",
		"ci/.gitlab.yml":  "variables:\n  TOKEN: " + tokB + "\n",
		"docs/README.md":  "Set OPENAI_API_KEY=sk-... in your shell.\n",
		"private/x.txt":   "not chosen: " + tokB + "\n",
	} {
		p := filepath.Join(proj, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(body), 0o644)
	}
	exec.Command("git", "init", "-q", proj).Run()
	cfgDir := filepath.Join(home, ".config", "codeshow")
	os.MkdirAll(cfgDir, 0o700)
	os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte("server = \"https://cs.example\"\n[[project]]\npath = \""+proj+"\"\nonly = []\nexclude = [\"private\"]\nshare = []\n"), 0o600)
	env := append(os.Environ(), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "CODESHOW_USER_CONFIG=")
	run := func(dir string, args ...string) (string, int) {
		cmd := exec.Command(bin, append([]string{"check"}, args...)...)
		cmd.Dir, cmd.Env = dir, env
		out, err := cmd.CombinedOutput()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return string(out), code
	}
	noValue := func(out string) {
		for _, v := range []string{tokA, tokB, tokA[13:40], tokB[6:]} {
			if strings.Contains(out, v) {
				t.Fatal("a token value is in the output")
			}
		}
	}
	out, code := run(filepath.Join(proj, "app")) // inside the project: checks the whole project
	noValue(out)
	if code != 1 || !strings.Contains(out, "app/settings.py:2  Anthropic API key\n") || !strings.Contains(out, "ci/.gitlab.yml:2  GitLab token\n") ||
		strings.Contains(out, "private/x.txt") || strings.Contains(out, "README") || !strings.Contains(out, "2 of the 3 files") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	out, code = run(d, proj, "--json")
	noValue(out)
	var res struct {
		Files    int
		Findings []struct {
			Path string
			Hits []struct {
				Line       int
				Rule, Name string
			}
		}
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || code != 1 || len(res.Findings) != 2 || res.Findings[0].Hits[0].Rule != "anthropic" {
		t.Fatalf("json (exit %d, %v): %s", code, err, out)
	}
	os.Remove(filepath.Join(proj, "app", "settings.py"))
	os.Remove(filepath.Join(proj, "ci", ".gitlab.yml"))
	out, code = run(d, proj)
	if code != 0 || !strings.Contains(out, "No tokens found in the 1 files") {
		t.Fatalf("clean project: exit %d\n%s", code, out)
	}
	if _, code := run(d, home); code == 0 {
		t.Fatal("checking the home folder should be refused")
	}
}
