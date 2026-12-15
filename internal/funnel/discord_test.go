package funnel

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/discord"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
)

// fakeTailscale writes a tailscale stand-in that reports a tailnet name and no serve config.
func fakeTailscale(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "tailscale")
	script := "#!/bin/sh\ncase \"$1 $2\" in\n\"status --json\") echo '{\"Self\":{\"DNSName\":\"mac.tail1.ts.net.\"}}';;\n\"serve status\") echo '{}';;\n*) exit 1;;\nesac\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func discordPlan(t *testing.T, publicOnly bool, leakAPI bool) *Plan {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &config.Config{PublicURL: "https://mac.tail1.ts.net/", PublicListen: "127.0.0.1:0",
		Funnel:  config.Funnel{Tailscale: fakeTailscale(t), HTTPSPort: 443},
		Discord: config.Discord{Enabled: true, ApplicationID: "100000000000000001", ClientSecret: "s", BotToken: "b", PublicOnly: &publicOnly}}
	srv := server.New(server.Options{Store: st, PublicURL: c.PublicURL, Discord: c.EffectiveDiscord(), Throwaway: c.EffectiveThrowaway()})
	discord.New(discord.Options{Server: srv, Config: c.EffectiveDiscord(), PublicURL: c.PublicURL})
	h := srv.Handler(true)
	if leakAPI {
		h = srv.Handler(false) // a misconfigured target: the local listener
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	c.Funnel.Target = ts.URL
	p, err := NewPlan(context.Background(), c, st)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDiscordReview(t *testing.T) {
	p := discordPlan(t, true, false)
	s := p.Summary
	if len(s.Problems) != 0 {
		t.Fatalf("problems: %v", s.Problems)
	}
	if !strings.Contains(s.Title, "Discord mode") || !strings.Contains(s.Warning, "Nothing else does") {
		t.Fatalf("title/warning: %q / %q", s.Title, s.Warning)
	}
	facts := map[string]string{}
	for _, f := range s.Facts {
		facts[f[0]] = f[1]
	}
	if !strings.Contains(facts["URL mapping"], "mac.tail1.ts.net/discord") || facts["OAuth2 redirect"] != "https://mac.tail1.ts.net/discord/callback   (Developer Portal → OAuth2 → Redirects)" {
		t.Fatalf("facts: %v", facts)
	}
	if !strings.Contains(facts["Discord lifetime"], "24h") {
		t.Fatalf("lifetime: %q", facts["Discord lifetime"])
	}
	var routes []string
	for _, l := range s.Lists {
		if l.Title == "Routes reachable from the internet" {
			routes = l.Items
		}
	}
	if len(routes) == 0 || strings.Contains(strings.Join(routes, "\n"), "/live/…, /snapshots/…, /site.json") {
		t.Fatalf("routes: %v", routes)
	}
	if len(s.Checklist) != 4 {
		t.Fatalf("checklist: %v", s.Checklist)
	}

	// public_only = false: the viewer routes are listed too.
	p2 := discordPlan(t, false, false)
	if len(p2.Summary.Problems) != 0 || !strings.Contains(strings.Join(p2.Summary.Lists[len(p2.Summary.Lists)-1].Items, "\n"), "/site.json") {
		t.Fatalf("public_only=false: %v %v", p2.Summary.Problems, p2.Summary.Lists)
	}
	if p.Summary.ID() == p2.Summary.ID() {
		t.Fatal("the two reviews have the same id")
	}
}

func TestDiscordReviewRefusesLeakyTarget(t *testing.T) {
	p := discordPlan(t, true, true)
	if len(p.Summary.Problems) == 0 {
		t.Fatal("a target that serves the ingest API passed the review")
	}
	joined := strings.Join(p.Summary.Problems, "\n")
	for _, want := range []string{"/api/v1/whoami", "/site.json"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("problems miss %s: %v", want, p.Summary.Problems)
		}
	}
}
