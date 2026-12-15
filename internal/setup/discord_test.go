package setup

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/userconfig"
)

func TestProbeDiscord(t *testing.T) {
	relay := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/discord/api/config" {
			http.NotFound(rw, r)
			return
		}
		rw.Write([]byte(`{"application_id":"123","scope":["identify"]}`))
	}))
	defer relay.Close()
	if app, err := ProbeDiscord(context.Background(), relay.URL); err != nil || app != "123" {
		t.Fatalf("relay: %q %v", app, err)
	}
	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	if _, err := ProbeDiscord(context.Background(), plain.URL); err == nil || !strings.Contains(err.Error(), "does not run the codeshow Discord Activity") {
		t.Fatalf("not a relay: %v", err)
	}
}

func TestWizardDiscordChoice(t *testing.T) {
	scratch(t)
	cfg := &userconfig.Config{}
	w := newWizard(Options{Start: "setup", Cwd: t.TempDir()}, cfg, "dark")
	w.idx = 2 // server
	w.enter()
	if !strings.Contains(w.View(), "Discord") {
		t.Fatalf("no Discord choice:\n%s", w.View())
	}
	w.Update(discordProbeMsg{url: "https://relay.example"})
	if !w.discord || w.cur() != scShare {
		t.Fatalf("discord %v screen %v", w.discord, w.cur())
	}
	if v := w.View(); strings.Contains(v, "Key ›") || strings.Contains(v, "Snapshots") {
		t.Fatalf("key/snapshot screens are not skipped:\n%s", v)
	}
	c, _, err := userconfig.Load()
	if err != nil || c.DiscordServer != "https://relay.example" || c.Server != "" {
		t.Fatalf("saved config: %+v %v", c, err)
	}
	w.idx = len(w.screens) - 1
	s := w.summaryText()
	for _, want := range []string{"Discord relay", "https://relay.example", ":Codeshow discord", "always throwaway", "discord-token"} {
		if !strings.Contains(s, want) {
			t.Fatalf("summary misses %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, ":Codeshow start") {
		t.Fatalf("a Discord-only summary mentions :Codeshow start:\n%s", s)
	}
	// A failed probe stays on the server screen with the error.
	w2 := newWizard(Options{Start: "setup", Cwd: t.TempDir()}, &userconfig.Config{}, "dark")
	w2.idx = 2
	w2.enter()
	w2.Update(discordProbeMsg{url: "https://x.example", err: errTest("does not run the codeshow Discord Activity")})
	if w2.discord || w2.cur() != scServer || !strings.Contains(w2.errLine, "Discord Activity") {
		t.Fatalf("failed probe: discord %v screen %v err %q", w2.discord, w2.cur(), w2.errLine)
	}
}

type errTest string

func (e errTest) Error() string { return string(e) }
