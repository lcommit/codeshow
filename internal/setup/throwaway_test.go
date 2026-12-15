package setup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/userconfig"
	tea "github.com/charmbracelet/bubbletea"
)

func TestProbeThrowaway(t *testing.T) {
	for body, want := range map[string]string{
		`{"mode":"single","version":"1","throwaway":"anonymous"}`:             "anonymous",
		`{"mode":"hosted","version":"1","throwaway":"keyed","cli_login":"x"}`: "keyed",
		`{"mode":"single","version":"1"}`:                                     "",
		`{"mode":"single","version":"1","throwaway":"anonymous","limits":{}}`: "anonymous", // non-string fields are fine
	} {
		ts := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { rw.Write([]byte(body)) }))
		info, err := Probe(context.Background(), ts.URL)
		ts.Close()
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if info.Throwaway != want || info.Anonymous() != (want == "anonymous") {
			t.Fatalf("%s: throwaway %q", body, info.Throwaway)
		}
	}
	var nilInfo *ServerInfo
	if nilInfo.Anonymous() {
		t.Fatal("nil info is not anonymous")
	}
}

// scratch points the user config at a temporary folder.
func scratch(t *testing.T) {
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(d, "config"))
	t.Setenv("CODESHOW_USER_CONFIG", filepath.Join(d, "config", "codeshow", "config.toml"))
	t.Setenv("CODESHOW_KEY", "")
}

func press(w *wizard, keys ...string) {
	for _, k := range keys {
		var m tea.KeyMsg
		switch k {
		case "enter":
			m = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			m = tea.KeyMsg{Type: tea.KeyEsc}
		default:
			m = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(k)}
		}
		w.Update(m)
	}
}

func TestWizardNoKeySkipsKeyAndSnapshotScreens(t *testing.T) {
	scratch(t)
	cfg := &userconfig.Config{}
	w := newWizard(Options{Start: "setup", Cwd: t.TempDir()}, cfg, "dark")
	w.idx = 2 // server
	w.Update(probeMsg{info: &ServerInfo{URL: "https://cs.example", Mode: "hosted", Version: "1", Throwaway: "anonymous"}})
	if !w.anonAsk || !strings.Contains(w.View(), noKeyLabel) {
		t.Fatalf("no-key choice not offered:\n%s", w.View())
	}
	press(w, "2")
	if w.cur() != scShare || !w.noKey || cfg.Keep() {
		t.Fatalf("screen %v noKey %v keep %v", w.cur(), w.noKey, cfg.Keep())
	}
	if v := w.View(); strings.Contains(v, "Key ›") || strings.Contains(v, "Snapshots") {
		t.Fatalf("skipped screens still in the steps line:\n%s", v)
	}
	press(w, "esc")
	if w.cur() != scServer {
		t.Fatalf("back from share went to %v, not the server step", w.cur())
	}
	c, _, err := userconfig.Load()
	if err != nil || c.Server != "https://cs.example" || c.Keep() {
		t.Fatalf("saved config: %+v %v", c, err)
	}

	// A server without anonymous sessions: straight on to the key screen, no question.
	cfg2 := &userconfig.Config{}
	w2 := newWizard(Options{Start: "setup", Cwd: t.TempDir()}, cfg2, "dark")
	w2.idx = 2
	w2.Update(probeMsg{info: &ServerInfo{URL: "https://cs.example", Mode: "hosted", Version: "1", Throwaway: "keyed"}})
	if w2.anonAsk || w2.cur() != scKey {
		t.Fatalf("keyed server: anonAsk %v screen %v", w2.anonAsk, w2.cur())
	}
}

func TestWizardKeepQuestionAndProjectOverride(t *testing.T) {
	scratch(t)
	proj := t.TempDir()
	cfg := &userconfig.Config{Server: "https://cs.example"}
	cfg.AddProject(proj)
	w := newWizard(Options{Start: "setup", Cwd: t.TempDir()}, cfg, "dark")
	w.idx = 4 // the snapshot question
	w.enter()
	if w.cur() != scKeep || w.menu.cur != 0 || !strings.Contains(w.View(), "Now: keep a snapshot") {
		t.Fatalf("keep screen:\n%s", w.View())
	}
	press(w, "2")
	if cfg.Keep() || w.cur() != scShare {
		t.Fatal("keep_snapshot = false not applied")
	}
	press(w, "1", "3") // the project → its keep_snapshot
	if w.sharePhase != "keep" || w.menu.cur != 0 {
		t.Fatalf("phase %q cur %d", w.sharePhase, w.menu.cur)
	}
	press(w, "3") // throwaway (same as global, but an explicit override)
	if p := &cfg.Projects[0]; p.KeepSnapshot == nil || *p.KeepSnapshot {
		t.Fatal("override not set")
	}
	press(w, "1", "3", "1") // back to the global setting
	if cfg.Projects[0].KeepSnapshot != nil {
		t.Fatal("override not cleared")
	}
	press(w, "1", "3", "2")
	c, _, _ := userconfig.Load()
	if c.Keep() || !c.KeepFor(&c.Projects[0]) {
		t.Fatalf("saved: %+v", c)
	}
	w.idx = len(w.screens) - 1
	s := w.summaryText()
	if !strings.Contains(s, "no: always throwaway") || !strings.Contains(s, "keeps a snapshot") {
		t.Fatalf("summary:\n%s", s)
	}
	// Re-entering the question shows the saved value.
	w.idx = 4
	w.enter()
	if w.menu.cur != 1 || !strings.Contains(w.View(), "Now: throwaway") {
		t.Fatalf("keep screen after saving:\n%s", w.View())
	}
}
