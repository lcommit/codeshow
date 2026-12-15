package main

// `codeshow setup` / `codeshow login` driven through a pseudo-terminal against a real
// single-user server in this process, with a scratch HOME/XDG world, a scratch NVIM_APPNAME and
// stub clipboard tools (the real clipboard is never touched).

import (
	"bytes"
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creack/pty"

	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
	"github.com/lcommit/codeshow/internal/userconfig"
)

type setupWorld struct {
	home, cfg, proj, site, srvURL, key, clipLog string
	st                                          *store.Store
}

func newSetupWorld(t *testing.T) *setupWorld {
	t.Helper()
	d, _ := filepath.EvalSymlinks(t.TempDir())
	w := &setupWorld{home: filepath.Join(d, "home")}
	w.cfg = filepath.Join(w.home, ".config")
	w.proj = filepath.Join(w.home, "src", "demo")
	for f, c := range map[string]string{
		"README.md": "# demo\n", "main.go": "package main\n", "docs/guide.md": "guide\n",
		".env": "TOKEN=hunter2\n", ".gitignore": "build/\n", "build/out.js": "x\n",
	} {
		p := filepath.Join(w.proj, f)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(c), 0o644)
	}
	if out, err := exec.Command("git", "-C", w.proj, "init", "-q").CombinedOutput(); err != nil {
		t.Fatal(string(out))
	}
	// A packaged plugin (the repo itself) under a scratch prefix, as Homebrew would install it.
	w.site = filepath.Join(d, "prefix", "share", "nvim", "site")
	repo, _ := filepath.Abs("../..")
	os.MkdirAll(filepath.Join(w.site, "pack", "codeshow", "start"), 0o755)
	os.Symlink(repo, filepath.Join(w.site, "pack", "codeshow", "start", "codeshow"))

	st, err := store.Open(filepath.Join(d, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	st.EnsureAdmin(ctx)
	w.key, _, _ = st.CreateKey(ctx, 1, "setup-test", []string{store.ScopePushLive}, nil)
	w.st = st
	srv := server.New(server.Options{Store: st, Mode: "single", Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))})
	ts := httptest.NewServer(srv.Handler(false))
	t.Cleanup(ts.Close)
	w.srvURL = ts.URL

	// Clipboard stubs: "read" prints the key, "clear" records that it ran.
	bin := filepath.Join(d, "bin")
	os.MkdirAll(bin, 0o755)
	w.clipLog = filepath.Join(d, "clip.log")
	os.WriteFile(filepath.Join(bin, "clipread"), []byte("#!/bin/sh\ncat "+filepath.Join(d, "clip")+"\n"), 0o755)
	os.WriteFile(filepath.Join(bin, "clipclear"), []byte("#!/bin/sh\necho cleared >> "+w.clipLog+"\n: > "+filepath.Join(d, "clip")+"\n"), 0o755)
	os.WriteFile(filepath.Join(d, "clip"), []byte(w.key+"\n"), 0o600)
	return w
}

func (w *setupWorld) env() []string {
	var env []string
	for _, e := range os.Environ() {
		k := strings.SplitN(e, "=", 2)[0]
		switch k {
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "NVIM_APPNAME",
			"CODESHOW_KEY", "CODESHOW_THEME", "COLORFGBG", "CODESHOW_USER_CONFIG", "CODESHOW_SERVER":
			continue
		}
		env = append(env, e)
	}
	bin := filepath.Join(filepath.Dir(w.clipLog), "bin")
	return append(env, "HOME="+w.home, "XDG_CONFIG_HOME="+w.cfg,
		"XDG_DATA_HOME="+filepath.Join(w.home, ".local", "share"), "XDG_STATE_HOME="+filepath.Join(w.home, ".local", "state"),
		"XDG_CACHE_HOME="+filepath.Join(w.home, ".cache"), "NVIM_APPNAME=cs-setup-test",
		"CODESHOW_PLUGIN_SITE="+w.site, "CODESHOW_CAPTURE_FAKE=none",
		"CODESHOW_CLIPBOARD_READ="+filepath.Join(bin, "clipread"), "CODESHOW_CLIPBOARD_CLEAR="+filepath.Join(bin, "clipclear"),
		"CODESHOW_SERVICE_CMD=/bin/false", "CODESHOW_BROWSER=/bin/false", "TERM=xterm-256color")
}

func (w *setupWorld) start(t *testing.T, extraEnv []string, args ...string) *ptyTerm {
	t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Env = append(w.env(), extraEnv...)
	cmd.Dir = w.proj
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 50, Cols: 120})
	if err != nil {
		t.Fatal(err)
	}
	tm := &ptyTerm{t: t, cmd: cmd, f: f, done: make(chan error, 1)}
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := f.Read(b)
			tm.mu.Lock()
			tm.buf.Write(b[:n])
			tm.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	go func() { tm.done <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill(); f.Close() })
	return tm
}

func (tm *ptyTerm) raw() []byte {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return append([]byte(nil), tm.buf.Bytes()...)
}

// terminalQueries are sequences that ask the terminal something (its answer arrives as input).
var terminalQueries = map[string]string{
	"OSC 11 background": "\x1b]11;?", "OSC 10 foreground": "\x1b]10;?", "OSC 4 palette": "\x1b]4;",
	"DA1": "\x1b[c", "DA1 (0)": "\x1b[0c", "DA2": "\x1b[>c", "DSR cursor": "\x1b[6n", "kitty keyboard": "\x1b[?u",
	"XTVERSION": "\x1b[>q", "DECRQM": "$p",
}

func assertNoQueriesNoKey(t *testing.T, raw []byte, key string) {
	t.Helper()
	for name, q := range terminalQueries {
		if bytes.Contains(raw, []byte(q)) {
			t.Errorf("the TUI sent a terminal query (%s)", name)
		}
	}
	if bytes.Contains(raw, []byte(key)) {
		t.Error("the key appeared in the terminal output")
	}
	// No fragment of it either (prefix + 4 more characters is more than the hint shows).
	if bytes.Contains(raw, []byte(key[:12])) {
		t.Errorf("more of the key than its prefix appeared: %q", key[:12])
	}
}

const (
	keyDown  = "\x1b[B"
	keyEsc   = "\x1b"
	pasteBeg = "\x1b[200~"
	pasteEnd = "\x1b[201~"
)

func TestSetupFullFlowSingleUser(t *testing.T) {
	if _, err := exec.LookPath("nvim"); err != nil {
		t.Skip("nvim not installed")
	}
	w := newSetupWorld(t)
	tm := w.start(t, nil, "setup")
	tm.expect("codeshow setup")
	tm.expect("Screen-sharing caution")
	tm.expect("1. Continue")
	tm.send(keyEnter)

	tm.expect("Neovim does not load codeshow yet")
	tm.expect("1. Add the line")
	tm.send("1")
	tm.expect("Neovim loads codeshow")
	tm.send(keyEnter)

	tm.expect("Where is your server?")
	tm.expect("Use a server address") // the first choice (setup-ux: one choice for any address)
	tm.send(keyEnter)
	tm.expect("Server address")
	tm.send(w.srvURL)
	tm.send(keyEnter)
	tm.expect("is a codeshow server")
	tm.expect("Paste the key")
	tm.send("1") // paste: no echo at all
	tm.expect("Paste your key and press Enter")
	tm.send(pasteBeg + w.key + pasteEnd)
	tm.send(keyEnter)
	tm.expect("saved in")
	// Review fix: the pasted key was still in the clipboard; setup clears it.
	if b, _ := os.ReadFile(w.clipLog); !strings.Contains(string(b), "cleared") {
		t.Fatal("pasted key left in the clipboard")
	}
	os.Remove(w.clipLog)
	tm.send(keyEnter)

	tm.expect("Keep a snapshot after the stream?")
	tm.expect("Now: keep a snapshot")
	tm.send(keyEnter) // default: yes

	tm.expect("What to share")
	tm.expect("+ Add this project")
	tm.send("1")
	tm.expect("What to share in ")
	tm.expect("[-]") // .env greyed, not selectable
	tm.send(keyEnter)
	tm.expect("Start sharing automatically when I go live?")
	tm.send(keyEnter) // default: No
	tm.expect("Continue")
	tm.send("2") // 1 = the project, 2 = + Add another…, 3 = Continue
	tm.expect("Project folder")
	tm.send(w.home)
	tm.expect("home folder") // refused on screen, with the reason
	tm.send(keyEsc)
	tm.expect("3. Continue")
	tm.send("3")

	tm.expect("You're set")
	tm.expect("1. Try it")
	tm.send("1")
	tm.expect("pushed one file")
	tm.send(keyEnter)
	out, err := tm.wait()
	if err != nil {
		t.Fatalf("setup exited with %v:\n%s", err, out)
	}

	assertNoQueriesNoKey(t, tm.raw(), w.key)
	// Config: server and project, never the key.
	cfgFile := filepath.Join(w.cfg, "codeshow", "config.toml")
	b, err := os.ReadFile(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `server = "`+w.srvURL+`"`) || !strings.Contains(string(b), `path = "`+w.proj+`"`) || strings.Contains(string(b), w.key) ||
		!strings.Contains(string(b), "\nkeep_snapshot = true\n") {
		t.Fatalf("config.toml:\n%s", b)
	}
	kb, _ := os.ReadFile(filepath.Join(w.cfg, "codeshow", "key"))
	st, _ := os.Stat(filepath.Join(w.cfg, "codeshow", "key"))
	if strings.TrimSpace(string(kb)) != w.key || st.Mode().Perm() != 0o600 {
		t.Fatalf("key file: mode %v", st.Mode().Perm())
	}
	// init.lua of the scratch NVIM_APPNAME got the one line; the default config is untouched.
	ib, _ := os.ReadFile(filepath.Join(w.cfg, "cs-setup-test", "init.lua"))
	if strings.Count(string(ib), "codeshow setup") != 1 {
		t.Fatalf("init.lua:\n%s", ib)
	}
	if _, err := os.Stat(filepath.Join(w.cfg, "nvim")); err == nil {
		t.Fatal("touched the default nvim config")
	}
	// The test session was deleted again.
	list, _ := w.st.ListSessions(context.Background(), 1)
	if len(list) != 0 {
		t.Fatalf("test session left behind: %d", len(list))
	}

	// `codeshow config --json` (what the plugin reads) has no key either.
	cmd := exec.Command(binPath, "config", "--json")
	cmd.Env = w.env()
	jb, err := cmd.Output()
	if err != nil || strings.Contains(string(jb), w.key) || !strings.Contains(string(jb), `"has_key":true`) {
		t.Fatalf("config --json: %v %s", err, jb)
	}
}

func TestLoginClipboardAndCaptureGate(t *testing.T) {
	w := newSetupWorld(t)
	c := &userconfig.Config{Server: w.srvURL}
	os.MkdirAll(filepath.Join(w.cfg, "codeshow"), 0o700)
	userconfig.SaveFile(filepath.Join(w.cfg, "codeshow", "config.toml"), c)
	tm := w.start(t, []string{"CODESHOW_CAPTURE_FAKE=!OBS is running"}, "login")
	tm.expect("YOUR SCREEN MAY BE ON AIR")
	tm.expect("OBS is running")
	tm.expect("1. I've stopped sharing: check again")
	tm.send("2") // continue anyway
	tm.expect("Read it from the clipboard")
	tm.send("2")
	tm.expect("the clipboard was cleared")
	tm.send(keyEnter)
	tm.expect("You're set")
	tm.send("1") // Finish
	if out, err := tm.wait(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	assertNoQueriesNoKey(t, tm.raw(), w.key)
	if b, _ := os.ReadFile(w.clipLog); !strings.Contains(string(b), "cleared") {
		t.Fatal("clipboard not cleared")
	}
	if kb, _ := os.ReadFile(filepath.Join(w.cfg, "codeshow", "key")); strings.TrimSpace(string(kb)) != w.key {
		t.Fatal("key not saved")
	}
}

func TestLoginRejectsWrongKeyWithoutEcho(t *testing.T) {
	w := newSetupWorld(t)
	os.MkdirAll(filepath.Join(w.cfg, "codeshow"), 0o700)
	userconfig.SaveFile(filepath.Join(w.cfg, "codeshow", "config.toml"), &userconfig.Config{Server: w.srvURL})
	bad := "cs_live_" + strings.Repeat("q", 52)
	tm := w.start(t, nil, "login")
	tm.expect("Paste the key")
	tm.send("1")
	tm.expect("Paste your key")
	tm.send(pasteBeg + bad + pasteEnd + keyEnter)
	tm.expect("the server refused this key")
	tm.send(keyCtrlC)
	tm.wait()
	assertNoQueriesNoKey(t, tm.raw(), bad)
	if _, err := os.Stat(filepath.Join(w.cfg, "codeshow", "key")); err == nil {
		t.Fatal("a refused key was saved")
	}
}
