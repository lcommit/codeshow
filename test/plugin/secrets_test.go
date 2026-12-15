package plugin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// secretsWorld is a scratch HOME/XDG/TMPDIR world with a built codeshow binary.
func secretsWorld(t *testing.T) (repo, tmp, bin string, base []string) {
	t.Helper()
	for _, p := range []string{"nvim", "git", "curl"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " not installed")
		}
	}
	repo, _ = filepath.Abs("../..")
	tmp, _ = filepath.EvalSymlinks(t.TempDir())
	bin = filepath.Join(tmp, "bin", "codeshow")
	if b, err := exec.Command("go", "build", "-o", bin, "../../cmd/codeshow").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, b)
	}
	home := filepath.Join(tmp, "home")
	for _, d := range []string{home, filepath.Join(tmp, "tmpdir"), filepath.Join(home, ".local/state/nvim")} {
		os.MkdirAll(d, 0o700)
	}
	for _, e := range os.Environ() {
		switch strings.SplitN(e, "=", 2)[0] {
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "TMPDIR",
			"CODESHOW_KEY", "CODESHOW_SERVER", "CODESHOW_CONFIG", "CODESHOW_DATA", "CODESHOW_LISTEN", "CODESHOW_USER_CONFIG",
			"NVIM_APPNAME", "NVIM_LOG_FILE", "NVIM":
			continue
		}
		base = append(base, e)
	}
	base = append(base, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local/share"), "XDG_STATE_HOME="+filepath.Join(home, ".local/state"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "TMPDIR="+filepath.Join(tmp, "tmpdir")+"/",
		"NVIM_LOG_FILE="+filepath.Join(home, ".local/state/nvim/log"),
		"CODESHOW_CAPTURE_FAKE=none", "CODESHOW_CLIPBOARD_READ=/bin/false", "CODESHOW_CLIPBOARD_CLEAR=/bin/false",
		"CODESHOW_BROWSER=/bin/false", "CODESHOW_SERVICE_CMD=/bin/false", "CODESHOW_PLUGIN_SITE="+filepath.Join(tmp, "nosite"))
	return
}

type secretsRun struct {
	tokens, allowed [][]byte
	lines           []string // other stdout lines
}

func runSecretsLua(t *testing.T, nvim, repo, tmp, bin, mode string, env []string) *secretsRun {
	t.Helper()
	out := filepath.Join(tmp, "out-"+mode+".json")
	cmd := exec.Command(nvim, "--headless", "--clean", "-l", "secrets.lua", repo, out, bin, mode)
	cmd.Env = env
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	r := &secretsRun{}
	sc := bufio.NewScanner(bytes.NewReader(stdout.Bytes()))
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "TOKEN:"):
			r.tokens = append(r.tokens, []byte(strings.TrimPrefix(line, "TOKEN:")))
		case strings.HasPrefix(line, "ALLOWED:"):
			r.allowed = append(r.allowed, []byte(strings.TrimPrefix(line, "ALLOWED:")))
		default:
			r.lines = append(r.lines, line)
		}
	}
	rest := strings.Join(r.lines, "\n")
	for _, tk := range append(append([][]byte{}, r.tokens...), r.allowed...) {
		if bytes.Contains([]byte(rest), tk) || bytes.Contains(stderr.Bytes(), tk) {
			t.Errorf("%s: a token value is in Neovim's output", mode)
		}
	}
	if err != nil {
		t.Fatalf("nvim %s: %v\nstdout:\n%s\nstderr:\n%s", mode, err, rest, stderr.String())
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("nvim %s wrote no result: %v\n%s\n%s", mode, err, rest, stderr.String())
	}
	if s := strings.TrimSpace(string(b)); s != "[]" && s != "{}" {
		var fails []string
		json.Unmarshal(b, &fails)
		t.Errorf("secret checks (%s) failed:\n%s\n\nstderr:\n%s", mode, strings.Join(fails, "\n"), stderr.String())
	}
	return r
}

// TestPluginSecretCheck drives the plugin in a real headless Neovim against a real codeshow
// server: the go-live question and its choices, holds while live, :Codeshow allow, no UI,
// secret_check hold/off, :Codeshow share — then searches the server's data and log for every
// token that must not have reached it (and finds the allowed ones, so the search works).
func TestPluginSecretCheck(t *testing.T) {
	nvim, _ := exec.LookPath("nvim")
	repo, tmp, bin, base := secretsWorld(t)
	srv := startServer(t, bin, filepath.Join(tmp, "srv"), "[throwaway]\nanonymous = true\nsessions_per_ip_per_hour = 1000\n", base)
	env := append(append([]string{}, base...), "CS_SERVER="+srv.URL, "CS_KEY="+srv.Key)
	r := runSecretsLua(t, nvim, repo, tmp, bin, "main", env)
	for _, l := range r.lines {
		if strings.HasPrefix(l, "PASSES:") {
			t.Logf("lua checks passed: %s", strings.TrimPrefix(l, "PASSES:"))
		}
	}
	if len(r.tokens) < 8 || len(r.allowed) < 3 {
		t.Fatalf("expected tokens from the run, got %d/%d", len(r.tokens), len(r.allowed))
	}
	held := scanFor([]string{srv.Data}, r.tokens, nil)
	if len(held) > 0 {
		t.Errorf("held-back tokens reached the server:\n%s", strings.Join(held, "\n"))
	}
	if bytes.Contains(srv.log.Bytes(), []byte("TOKEN")) {
		t.Log("(server log mentions TOKEN: a variable name, fine)")
	}
	for _, tk := range append(append([][]byte{}, r.tokens...), r.allowed...) {
		if bytes.Contains(srv.log.Bytes(), tk) {
			t.Errorf("a token is in the server log")
		}
	}
	if got := scanFor([]string{srv.Data}, r.allowed, nil); len(got) == 0 {
		t.Errorf("the allowed tokens are not on the server either: the data search finds nothing")
	}
	home := filepath.Join(tmp, "home")
	if leaks := scanFor([]string{filepath.Join(home, ".local"), filepath.Join(home, ".cache"), filepath.Join(tmp, "tmpdir")}, r.tokens, nil); len(leaks) > 0 {
		t.Errorf("tokens in Neovim's state/cache/tmp:\n%s", strings.Join(leaks, "\n"))
	}
}

// TestPluginSecretCheckBigProject: 2000 files + 5 × 900 KB, 40 with tokens, no UI: scanned and
// held without stalling the editor (a 2 ms timer measures the longest gap).
func TestPluginSecretCheckBigProject(t *testing.T) {
	if testing.Short() {
		t.Skip("big project")
	}
	nvim, _ := exec.LookPath("nvim")
	repo, tmp, bin, base := secretsWorld(t)
	srv := startServer(t, bin, filepath.Join(tmp, "srv"), "[throwaway]\nanonymous = true\n", base)
	env := append(append([]string{}, base...), "CS_SERVER="+srv.URL, "CS_KEY="+srv.Key)
	r := runSecretsLua(t, nvim, repo, tmp, bin, "big", env)
	for _, l := range r.lines {
		if strings.HasPrefix(l, "BIG:") {
			t.Log(l)
		}
	}
	if leaks := scanFor([]string{srv.Data}, r.tokens, nil); len(leaks) > 0 {
		t.Errorf("held-back tokens reached the server:\n%s", strings.Join(leaks, "\n"))
	}
}

// TestSecretPromptFrame writes the question, as the plugin draws it, to docs/screens for the
// landing page (only with CODESHOW_WRITE_SCREENS=1; the run itself is real).
func TestSecretPromptFrame(t *testing.T) {
	if os.Getenv("CODESHOW_WRITE_SCREENS") != "1" {
		t.Skip("set CODESHOW_WRITE_SCREENS=1 to regenerate docs/screens/secret-prompt.txt")
	}
	nvim, _ := exec.LookPath("nvim")
	repo, tmp, bin, base := secretsWorld(t)
	srv := startServer(t, bin, filepath.Join(tmp, "srv"), "[throwaway]\nanonymous = true\n", base)
	env := append(append([]string{}, base...), "CS_SERVER="+srv.URL, "CS_KEY="+srv.Key)
	runSecretsLua(t, nvim, repo, tmp, bin, "frame", env)
	b, err := os.ReadFile(filepath.Join(tmp, "out-frame.json.frame"))
	if err != nil || !bytes.HasPrefix(b, []byte("ARE YOU SURE YOU WANT TO GO LIVE?\n")) {
		t.Fatalf("no frame: %v %q", err, b)
	}
	if err := os.WriteFile(filepath.Join(repo, "docs", "screens", "secret-prompt.txt"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}
