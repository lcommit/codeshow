package plugin

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// scratchServer is a real `codeshow serve` on a free port with its own data dir and config.
type scratchServer struct {
	URL, Data, Key string
	cmd            *exec.Cmd
	log            *bytes.Buffer // in memory only
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func startServer(t *testing.T, bin, dir, throwawayToml string, env []string) *scratchServer {
	t.Helper()
	os.MkdirAll(dir, 0o700)
	cfg := filepath.Join(dir, "server.toml")
	os.WriteFile(cfg, []byte(throwawayToml), 0o600)
	port := freePort(t)
	s := &scratchServer{URL: fmt.Sprintf("http://127.0.0.1:%d", port), Data: filepath.Join(dir, "data"), log: &bytes.Buffer{}}
	s.cmd = exec.Command(bin, "serve", "--listen", fmt.Sprintf("127.0.0.1:%d", port), "--data", s.Data, "--config", cfg,
		"--public-url", s.URL+"/")
	s.cmd.Env = env
	s.cmd.Stdout, s.cmd.Stderr = s.log, s.log
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.cmd.Process.Kill(); s.cmd.Wait() })
	for i := 0; i < 100; i++ {
		if r, err := http.Get(s.URL + "/healthz"); err == nil {
			r.Body.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for i := 0; i < 50 && s.Key == ""; i++ {
		b, _ := os.ReadFile(filepath.Join(s.Data, "initial-key"))
		s.Key = strings.TrimSpace(string(b))
		time.Sleep(50 * time.Millisecond)
	}
	if s.Key == "" {
		t.Fatalf("server %s did not start or wrote no initial key:\n%s", s.URL, s.log)
	}
	r, err := http.Get(s.URL + "/site.json")
	if err != nil {
		t.Fatal(err)
	}
	var site map[string]any
	json.NewDecoder(r.Body).Decode(&site)
	r.Body.Close()
	if site["throwaway"] != "anonymous" {
		t.Fatalf("server %s: /site.json throwaway = %v, want \"anonymous\" (CONTRACT.md)", s.URL, site["throwaway"])
	}
	return s
}

// scanFor byte-searches every regular file under the roots for any of the needles.
func scanFor(roots []string, needles [][]byte, skip func(string) bool) []string {
	var hits []string
	for _, root := range roots {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !d.Type().IsRegular() || (skip != nil && skip(p)) {
				return nil
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return nil
			}
			for _, n := range needles {
				if len(n) > 0 && bytes.Contains(b, n) {
					hits = append(hits, fmt.Sprintf("%s contains %q", p, redact(n)))
				}
			}
			return nil
		})
	}
	return hits
}

// redact names a needle without any of its characters (a token value is never printed, not
// even partly): its length and a short hash.
func redact(n []byte) string {
	h := sha256.Sum256(n)
	return fmt.Sprintf("<%d-byte value, sha256 %x…>", len(n), h[:4])
}

// TestPluginThrowaway drives the plugin in a real headless Neovim against real codeshow servers:
// anonymous start (prompt answered by the test), keyed --throwaway, keep_snapshot, stop deletes,
// VimLeavePre deletes, server-side expiry, and the anonymous token never on disk, in argv, in
// :messages or in any log.
func TestPluginThrowaway(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	repo, _ := filepath.Abs("../..")
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(tmp, "bin", "codeshow")
	if b, err := exec.Command("go", "build", "-o", bin, "../../cmd/codeshow").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, b)
	}

	// Scratch everything: HOME, XDG dirs, TMPDIR. Nothing of the real user's is read or written.
	home := filepath.Join(tmp, "home")
	tmpdir := filepath.Join(tmp, "tmpdir")
	for _, d := range []string{home, tmpdir, filepath.Join(home, ".local/state/nvim")} {
		os.MkdirAll(d, 0o700)
	}
	var base []string
	for _, e := range os.Environ() {
		switch strings.SplitN(e, "=", 2)[0] {
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "TMPDIR",
			"CODESHOW_KEY", "CODESHOW_SERVER", "CODESHOW_CONFIG", "CODESHOW_DATA", "CODESHOW_LISTEN", "NVIM_APPNAME", "NVIM_LOG_FILE", "NVIM":
			continue
		}
		base = append(base, e)
	}
	base = append(base, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local/share"), "XDG_STATE_HOME="+filepath.Join(home, ".local/state"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "TMPDIR="+tmpdir+"/",
		"NVIM_LOG_FILE="+filepath.Join(home, ".local/state/nvim/log"),
		"CODESHOW_CAPTURE_FAKE=none", "CODESHOW_CLIPBOARD_READ=/bin/false", "CODESHOW_CLIPBOARD_CLEAR=/bin/false",
		"CODESHOW_BROWSER=/bin/false", "CODESHOW_SERVICE_CMD=/bin/false", "CODESHOW_PLUGIN_SITE="+filepath.Join(tmp, "nosite"))

	// A keeps the default concurrent_per_ip = 1, so a restart must delete the previous anonymous
	// session before creating the next one. The hourly creation limit is raised for the many starts.
	srvA := startServer(t, bin, filepath.Join(tmp, "srvA"), "[throwaway]\nanonymous = true\nsessions_per_ip_per_hour = 1000\n", base)
	srvB := startServer(t, bin, filepath.Join(tmp, "srvB"),
		"[throwaway]\nanonymous = true\nidle_timeout = \"2s\"\nsessions_per_ip_per_hour = 1000\nconcurrent_per_ip = 20\n", base)

	var tokens [][]byte
	var outputs []string
	runNvim := func(mode string) []string {
		out := filepath.Join(tmp, "out-"+mode+".json")
		cmd := exec.Command(nvim, "--headless", "--clean", "-l", "throwaway.lua", repo, out, bin, mode)
		cmd.Env = append(append([]string{}, base...), "CS_SERVER_A="+srvA.URL, "CS_SERVER_B="+srvB.URL,
			"CS_KEY_A="+srvA.Key, "CS_KEY_B="+srvB.Key)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var sessions []string
		var rest strings.Builder
		sc := bufio.NewScanner(bytes.NewReader(stdout.Bytes()))
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			line := sc.Text()
			switch {
			case strings.HasPrefix(line, "TOKEN:"):
				tokens = append(tokens, []byte(strings.TrimPrefix(line, "TOKEN:")))
			case strings.HasPrefix(line, "SESSION:"):
				sessions = append(sessions, strings.TrimPrefix(line, "SESSION:"))
			default:
				rest.WriteString(line + "\n")
			}
		}
		outputs = append(outputs, rest.String(), stderr.String())
		if err != nil {
			t.Fatalf("nvim %s: %v\nstdout:\n%s\nstderr:\n%s", mode, err, rest.String(), stderr.String())
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("nvim %s wrote no result: %v\n%s\n%s", mode, err, rest.String(), stderr.String())
		}
		if s := strings.TrimSpace(string(b)); s != "[]" && s != "{}" {
			var fails []string
			json.Unmarshal(b, &fails)
			t.Errorf("throwaway checks (%s) failed:\n%s", mode, strings.Join(fails, "\n"))
		}
		return sessions
	}

	runNvim("main")
	leave := runNvim("leave")
	if len(leave) != 1 {
		t.Fatalf("leave: want one session id, got %v", leave)
	}
	// VimLeavePre deleted the session: its link is gone.
	if r, err := http.Get(srvA.URL + "/live/" + leave[0] + "/live.json"); err != nil || r.StatusCode != 404 {
		code := 0
		if r != nil {
			code = r.StatusCode
		}
		t.Errorf("after quitting Neovim the throwaway session still answers: %d %v", code, err)
	}

	if len(tokens) < 4 {
		t.Fatalf("expected the driver to report at least 4 anonymous tokens, got %d", len(tokens))
	}
	needles := append([][]byte{[]byte("cs_tmp_")}, tokens...)
	// Never on disk: the scratch HOME (config, data, state incl. ShaDa and Neovim's log, cache,
	// the project) and TMPDIR (Neovim's temp dir, where key header files would go).
	if hits := scanFor([]string{home, tmpdir}, needles, nil); len(hits) > 0 {
		t.Errorf("an anonymous token reached the disk:\n%s", strings.Join(hits, "\n"))
	}
	// Never in Neovim's output (messages, errors).
	for _, o := range outputs {
		for _, n := range needles {
			if bytes.Contains([]byte(o), n) {
				t.Errorf("an anonymous token appeared in Neovim's output (%q)", redact(n))
			}
		}
	}
	// The servers keep tokens hashed and never log them; secrets and unchosen files never arrive.
	for _, s := range []*scratchServer{srvA, srvB} {
		for _, tok := range tokens {
			if bytes.Contains(s.log.Bytes(), tok) {
				t.Errorf("server %s logged an anonymous token", s.URL)
			}
		}
		if hits := scanFor([]string{s.Data}, append(tokens, []byte("ENV_SECRET_MARKER_7731"), []byte("PRIVATE_NOTES_MARKER_7731")),
			func(p string) bool { return filepath.Base(p) == "initial-key" }); len(hits) > 0 {
			t.Errorf("server data dir:\n%s", strings.Join(hits, "\n"))
		}
	}
}
