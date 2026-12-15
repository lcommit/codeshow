package plugin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/discord/discordtest"
)

const (
	fakeApp    = "100000000000000001"
	fakeSecret = "fake-client-secret-DISCORD-7731"
	fakeBot    = "fake-bot-token-DISCORD-7731"
	streamerID = "300000000000000001"
	viewerID   = "300000000000000002"
)

// startDiscordServer runs a real `codeshow serve` in Discord mode against the fake Discord.
func startDiscordServer(t *testing.T, bin, dir, fakeURL string, env []string) *scratchServer {
	t.Helper()
	os.MkdirAll(dir, 0o700)
	cfg := filepath.Join(dir, "server.toml")
	toml := fmt.Sprintf("[discord]\nenabled = true\napplication_id = %q\nauthorize_url = %q\napi_url = %q\n", fakeApp, fakeURL+"/oauth2/authorize", fakeURL+"/api")
	os.WriteFile(cfg, []byte(toml), 0o600)
	port := freePort(t)
	s := &scratchServer{URL: fmt.Sprintf("http://127.0.0.1:%d", port), Data: filepath.Join(dir, "data"), log: &bytes.Buffer{}}
	s.cmd = exec.Command(bin, "serve", "--listen", fmt.Sprintf("127.0.0.1:%d", port), "--data", s.Data, "--config", cfg, "--public-url", s.URL+"/")
	s.cmd.Env = append(append([]string{}, env...), "CODESHOW_DISCORD_CLIENT_SECRET="+fakeSecret, "CODESHOW_DISCORD_BOT_TOKEN="+fakeBot)
	s.cmd.Stdout, s.cmd.Stderr = s.log, s.log
	if err := s.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.cmd.Process.Kill(); s.cmd.Wait() })
	for i := 0; i < 100; i++ {
		if r, err := http.Get(s.URL + "/discord/api/config"); err == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				return s
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("Discord-mode server did not start:\n%s", s.log)
	return nil
}

// TestPluginDiscord drives `:Codeshow discord` in a real headless Neovim against a real codeshow
// server in Discord mode and a fake Discord: sign-in through the codeshow program (a scripted
// "browser" follows the redirects), start, edit, an Activity viewer sees it, stop deletes
// everything (data dir walk), sign-out revokes; the token is never on screen, in argv, or on disk
// outside its 0600 file.
func TestPluginDiscord(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	for _, p := range []string{"git", "curl"} {
		if _, err := exec.LookPath(p); err != nil {
			t.Skip(p + " not installed")
		}
	}
	repo, _ := filepath.Abs("../..")
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(tmp, "bin", "codeshow")
	if b, err := exec.Command("go", "build", "-o", bin, "../../cmd/codeshow").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, b)
	}
	fake := discordtest.New(fakeApp, fakeSecret, fakeBot)
	fake.AddUser(discordtest.User{ID: streamerID, Username: "streamer", Global: "Stream Er"})
	fake.AddUser(discordtest.User{ID: viewerID, Username: "viewer"})
	fake.SignInAs(streamerID, false)
	fakeTS := httptest.NewServer(fake)
	defer fakeTS.Close()

	home := filepath.Join(tmp, "home")
	tmpdir := filepath.Join(tmp, "tmpdir")
	for _, d := range []string{home, tmpdir, filepath.Join(home, ".local/state/nvim")} {
		os.MkdirAll(d, 0o700)
	}
	// The "browser": follows every redirect (relay → Discord → relay → the CLI's loopback) with
	// cookies, like a real one would after the user clicks Authorize.
	browser := filepath.Join(tmp, "browser.sh")
	os.WriteFile(browser, []byte("#!/bin/sh\nexec curl -sSL -b '' -o /dev/null --max-time 20 \"$1\"\n"), 0o755)
	var base []string
	for _, e := range os.Environ() {
		switch strings.SplitN(e, "=", 2)[0] {
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "TMPDIR",
			"CODESHOW_KEY", "CODESHOW_SERVER", "CODESHOW_CONFIG", "CODESHOW_DATA", "CODESHOW_LISTEN", "CODESHOW_DISCORD_TOKEN",
			"NVIM_APPNAME", "NVIM_LOG_FILE", "NVIM":
			continue
		}
		base = append(base, e)
	}
	base = append(base, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local/share"), "XDG_STATE_HOME="+filepath.Join(home, ".local/state"),
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "TMPDIR="+tmpdir+"/",
		"NVIM_LOG_FILE="+filepath.Join(home, ".local/state/nvim/log"),
		"CODESHOW_CAPTURE_FAKE=none", "CODESHOW_CLIPBOARD_READ=/bin/false", "CODESHOW_CLIPBOARD_CLEAR=/bin/false",
		"CODESHOW_BROWSER="+browser, "CODESHOW_SERVICE_CMD=/bin/false", "CODESHOW_PLUGIN_SITE="+filepath.Join(tmp, "nosite"))
	srv := startDiscordServer(t, bin, filepath.Join(tmp, "srv"), fakeTS.URL, base)

	var outputs []string
	var sessions []string
	runNvim := func(mode string) {
		out := filepath.Join(tmp, "out-"+mode+".json")
		cmd := exec.Command(nvim, "--headless", "--clean", "-l", "discord.lua", repo, out, bin, mode)
		cmd.Env = append(append([]string{}, base...), "CS_RELAY="+srv.URL, "CS_FAKE="+fakeTS.URL,
			"CS_STREAMER="+streamerID, "CS_VIEWER="+viewerID)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var rest strings.Builder
		sc := bufio.NewScanner(bytes.NewReader(stdout.Bytes()))
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			if line := sc.Text(); strings.HasPrefix(line, "SESSION:") {
				sessions = append(sessions, strings.TrimPrefix(line, "SESSION:"))
			} else {
				rest.WriteString(line + "\n")
			}
		}
		outputs = append(outputs, rest.String(), stderr.String())
		if err != nil {
			t.Fatalf("nvim %s: %v\nstdout:\n%s\nstderr:\n%s\nserver log:\n%s", mode, err, rest.String(), stderr.String(), srv.log)
		}
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("nvim %s wrote no result: %v\n%s\n%s", mode, err, rest.String(), stderr.String())
		}
		if s := strings.TrimSpace(string(b)); s != "[]" && s != "{}" {
			var fails []string
			json.Unmarshal(b, &fails)
			t.Errorf("Discord checks (%s) failed:\n%s\nserver log:\n%s", mode, strings.Join(fails, "\n"), srv.log)
		}
	}

	runNvim("main")
	if t.Failed() {
		return
	}
	tokenFile := filepath.Join(home, ".config/codeshow/discord-token")
	fi, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("no token file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v, want 0600", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(tokenFile)
	token := bytes.TrimSpace(raw)
	if !bytes.HasPrefix(token, []byte("cs_dsc_")) || len(token) < 30 {
		t.Fatalf("token file holds %q…", redact(token))
	}
	if len(sessions) != 1 {
		t.Fatalf("want one session id from the driver, got %v", sessions)
	}
	t.Logf("Discord session %s: signed in, started, followed by an Activity viewer, stopped (fake Discord calls: token %d, me %d, instance %d)",
		sessions[0], fake.CallCount("token"), fake.CallCount("me"), fake.CallCount("instance"))

	// Stop deleted everything: the session is gone and no byte of the shared code is left.
	if r, err := http.Get(srv.URL + "/live/" + sessions[0] + "/live.json"); err != nil || r.StatusCode != 404 {
		t.Errorf("public read of the Discord session after stop: %v %v", r, err)
	}
	if hits := scanFor([]string{srv.Data}, [][]byte{[]byte("DISCORD_SHARED_MARKER"), []byte("DISCORD_EDIT_MARKER"), []byte("ENV_SECRET_MARKER_7731"), token},
		nil); len(hits) > 0 {
		t.Errorf("server data dir after stop:\n%s", strings.Join(hits, "\n"))
	}

	// Never on disk outside the 0600 file; never in Neovim's output; never in the server's log.
	needles := [][]byte{token, token[7:]}
	if hits := scanFor([]string{home, tmpdir}, needles, func(p string) bool { return p == tokenFile }); len(hits) > 0 {
		t.Errorf("the Discord token reached the disk outside its file:\n%s", strings.Join(hits, "\n"))
	}
	for _, o := range outputs {
		for _, n := range needles {
			if bytes.Contains([]byte(o), n) {
				t.Errorf("the Discord token appeared in Neovim's output")
			}
		}
	}
	for _, n := range append(needles, []byte(fakeSecret), []byte(fakeBot)) {
		if bytes.Contains(srv.log.Bytes(), n) {
			t.Errorf("the server logged a secret (%q)", redact(n))
		}
	}

	// Sign out: the file is deleted and the relay revoked the token.
	runNvim("signout")
	if _, err := os.Stat(tokenFile); !os.IsNotExist(err) {
		t.Errorf("token file after signout: %v", err)
	}
	req, _ := http.NewRequest("GET", srv.URL+"/discord/api/v1/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+string(token))
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 401 {
		t.Errorf("token after signout: %v %v", r, err)
	}
}
