package main

// Throwaway sessions in `codeshow setup`: the "No key — throwaway sessions only" choice (only when
// /site.json says "throwaway": "anonymous"), the global "Keep a snapshot after the stream?"
// question, the per-project override on the share screen, and the summary. Same scratch world as
// setup_flow_test.go.

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lcommit/codeshow/internal/userconfig"
)

// fakeSite answers /site.json like a server with anonymous throwaway sessions enabled, and
// records every other request (setup must not make any when no key is chosen).
func fakeSite(t *testing.T, throwaway string) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var other []string
	ts := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" && r.URL.Path == "/site.json" {
			rw.Header().Set("Content-Type", "application/json")
			json.NewEncoder(rw).Encode(map[string]string{"home": "home", "report": "abuse", "terms": "terms",
				"mode": "single", "server": "http://" + r.Host, "version": "test", "throwaway": throwaway})
			return
		}
		mu.Lock()
		other = append(other, r.Method+" "+r.URL.Path)
		mu.Unlock()
		http.NotFound(rw, r)
	}))
	t.Cleanup(ts.Close)
	return ts.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), other...)
	}
}

// throughWelcomeAndNvim gets past the first two screens without changing the Neovim config.
func throughWelcomeAndNvim(tm *ptyTerm) {
	tm.expect("Screen-sharing caution")
	tm.expect("1. Continue")
	tm.send(keyEnter)
	tm.expect("Neovim does not load codeshow yet")
	tm.expect("2. Skip")
	tm.send("2")
}

func readCfg(t *testing.T, w *setupWorld) (string, *userconfig.Config) {
	t.Helper()
	p := filepath.Join(w.cfg, "codeshow", "config.toml")
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	c, _, err := userconfig.LoadFile(p)
	if err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
	return string(b), c
}

func TestSetupAnonymousNoKey(t *testing.T) {
	if _, err := exec.LookPath("nvim"); err != nil {
		t.Skip("nvim not installed")
	}
	w := newSetupWorld(t)
	site, others := fakeSite(t, "anonymous")
	tm := w.start(t, nil, "setup")
	throughWelcomeAndNvim(tm)

	tm.expect("Where is your server?")
	tm.expect("Use a server address") // the first choice (setup-ux: one choice for any address)
	tm.send(keyEnter)
	tm.expect("Server address")
	tm.send(site)
	tm.send(keyEnter)
	tm.expect("is a codeshow server")
	tm.expect("Stream with a key, or without one?")
	tm.expect("1. Use a key")
	tm.expect("2. No key — throwaway sessions only")
	tm.send("2")

	// The key screen and the snapshot question are skipped.
	tm.expect("No key: every session is a throwaway session")
	tm.expect("What to share")
	tm.expect("+ Add this project")
	if s := tm.screen(); strings.Contains(s, "Your access key") || strings.Contains(s, "Keep a snapshot after the stream?") {
		t.Fatal("the key screen or the snapshot question was shown after choosing no key")
	}
	tm.send("1")
	tm.expect("What to share in ")
	tm.send(keyEnter)
	tm.expect("Start sharing automatically when I go live?")
	tm.send(keyEnter)
	tm.expect("3. Continue")
	tm.send("3")

	tm.expect("You're set")
	tm.expect("No key — throwaway sessions only")
	tm.expect("no: always throwaway")
	tm.expect("the throwaway session is deleted")
	tm.expect("1. Finish") // no "Try it": it would use up an anonymous session
	if strings.Contains(tm.screen()[strings.LastIndex(tm.screen(), "You're set"):], "Try it") {
		t.Fatal("Try it offered without a key")
	}
	// esc goes back past the skipped screens to the share screen, and forward again.
	tm.send(keyEsc)
	tm.expect("What to share")
	tm.expect("3. Continue")
	tm.send("3")
	tm.expect("You're set")
	tm.expect("1. Finish")
	tm.send("1")
	if out, err := tm.wait(); err != nil {
		t.Fatalf("setup exited with %v:\n%s", err, out)
	}
	assertNoQueriesNoKey(t, tm.raw(), w.key)

	raw, c := readCfg(t, w)
	if c.Server != site || c.Keep() || !strings.Contains(raw, "\nkeep_snapshot = false\n") || len(c.Projects) != 1 {
		t.Fatalf("config.toml:\n%s", raw)
	}
	if _, err := os.Stat(filepath.Join(w.cfg, "codeshow", "key")); err == nil {
		t.Fatal("a key file was written")
	}
	if o := others(); len(o) != 0 {
		t.Fatalf("setup made requests besides /site.json: %v", o)
	}
}

func TestSetupKeepSnapshotAndProjectOverride(t *testing.T) {
	if _, err := exec.LookPath("nvim"); err != nil {
		t.Skip("nvim not installed")
	}
	w := newSetupWorld(t)
	dir := filepath.Join(w.cfg, "codeshow")
	os.MkdirAll(dir, 0o700)
	c := &userconfig.Config{Server: w.srvURL}
	c.AddProject(w.proj)
	if err := userconfig.SaveFile(filepath.Join(dir, "config.toml"), c); err != nil {
		t.Fatal(err)
	}
	if err := userconfig.WriteKeyFile(filepath.Join(dir, "key"), w.key); err != nil {
		t.Fatal(err)
	}

	tm := w.start(t, nil, "setup")
	throughWelcomeAndNvim(tm)
	tm.expect("Where is your server?")
	tm.expect("Keep " + w.srvURL)
	tm.send(keyEnter)
	tm.expect("is a codeshow server")
	tm.expect("Keep the current key")
	// A server without anonymous throwaway sessions: no "no key" choice.
	if strings.Contains(tm.screen(), "No key — throwaway sessions only") {
		t.Fatal(`"No key" offered by a server that does not allow anonymous sessions`)
	}
	tm.send("1")

	tm.expect("Keep a snapshot after the stream?")
	tm.expect("Now: keep a snapshot")
	tm.expect("2. No: always throwaway")
	tm.send("2")
	tm.expect("Keep a snapshot after the stream: no")
	tm.expect("What to share")
	tm.expect("3. Continue")
	if _, c := readCfg(t, w); c.Keep() {
		t.Fatal("keep_snapshot = false not saved right away")
	}

	// Per-project override: project → "Keep a snapshot after the stream?" → keep.
	tm.send("1")
	tm.expect("3. Keep a snapshot after the stream? (as the global setting: throwaway)")
	tm.send("3")
	tm.expect("1. Use the global setting (now: throwaway)")
	tm.expect("2. Keep a snapshot")
	tm.send("2")
	tm.expect("keeps a snapshot (this project's own setting)")
	tm.expect("· keeps a snapshot")
	tm.expect("3. Continue")
	tm.send("3")

	tm.expect("You're set")
	tm.expect("Snapshot")
	tm.expect("no: always throwaway (deleted when you stop)")
	tm.expect("· keeps a snapshot")
	tm.expect("or deleted if throwaway")
	tm.expect("2. Finish")
	tm.send("2")
	if out, err := tm.wait(); err != nil {
		t.Fatalf("setup exited with %v:\n%s", err, out)
	}
	assertNoQueriesNoKey(t, tm.raw(), w.key)

	raw, got := readCfg(t, w)
	p := got.Project(w.proj)
	if got.Keep() || p == nil || p.KeepSnapshot == nil || !*p.KeepSnapshot || !got.KeepFor(p) ||
		!strings.Contains(raw, "\nkeep_snapshot = false\n") || strings.Contains(raw, w.key) {
		t.Fatalf("config.toml:\n%s", raw)
	}

	// Running setup again shows the current values; the override can go back to the global one.
	tm = w.start(t, nil, "share")
	tm.expect("· keeps a snapshot")
	tm.send("1")
	tm.expect("(this project: keep a snapshot)")
	tm.send("3")
	tm.expect("Now: keeps a snapshot (this project's own setting)")
	tm.send("1")
	tm.expect("throwaway (the global setting)")
	tm.expect("Continue")
	tm.send(keyCtrlC)
	tm.wait()
	raw, got = readCfg(t, w)
	if p := got.Project(w.proj); p == nil || p.KeepSnapshot != nil || got.KeepFor(p) || strings.Count(raw, "keep_snapshot =") != 1 {
		t.Fatalf("config.toml after going back to the global setting:\n%s", raw)
	}

	tm = w.start(t, nil, "setup")
	throughWelcomeAndNvim(tm)
	tm.expect("Keep " + w.srvURL)
	tm.send(keyEnter)
	tm.expect("Keep the current key")
	tm.send("1")
	tm.expect("Now: throwaway")
	tm.expect("› 2. No: always throwaway") // the cursor is on the current value
	tm.send(keyCtrlC)
	tm.wait()
}
