// Package funnel turns tailscale funnel on (after the review) or off for codeshow's read-only
// listener (--public-listen): the viewer, live.json/events and snapshots, never the ingest API.
package funnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/review"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// FunnelPorts are the only ports tailscale funnel accepts.
var FunnelPorts = []int{443, 8443, 10000}

// Plan describes what turning funnel on will do.
type Plan struct {
	Cfg      config.Funnel
	DNSName  string
	URL      string // public base URL
	Command  []string
	Undo     []string
	Summary  *review.Summary
	Sessions []string
}

func run(ctx context.Context, argv []string) (string, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return out.String(), fmt.Errorf("%s: %v: %s", strings.Join(argv, " "), err, strings.TrimSpace(errb.String()))
	}
	return out.String(), nil
}

// probe GETs url and returns the status code (0 if unreachable).
func probe(url string) int {
	cl := &http.Client{Timeout: 3 * time.Second}
	res, err := cl.Get(url)
	if err != nil {
		return 0
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

// NewPlan inspects tailscale and the read-only listener and builds the review.
func NewPlan(ctx context.Context, c *config.Config, st *store.Store) (*Plan, error) {
	f := c.Funnel
	if c.PublicListen == "" || f.Target == "" {
		return nil, errors.New("no read-only listener: set public_listen = \"127.0.0.1:7774\" in the config (and restart codeshow serve); funnel exposes only that listener, never the ingest API")
	}
	p := &Plan{Cfg: f}
	var problems []string
	okPort := false
	for _, fp := range FunnelPorts {
		if f.HTTPSPort == fp {
			okPort = true
		}
	}
	if !okPort {
		problems = append(problems, fmt.Sprintf("funnel https_port must be 443, 8443 or 10000 (is %d)", f.HTTPSPort))
	}
	ts := f.Tailscale
	statusJSON, err := run(ctx, []string{ts, "status", "--json"})
	if err != nil {
		problems = append(problems, "tailscale status failed: "+err.Error())
	} else {
		var s struct {
			Self struct{ DNSName string }
		}
		_ = json.Unmarshal([]byte(statusJSON), &s)
		p.DNSName = strings.TrimSuffix(s.Self.DNSName, ".")
	}
	if p.DNSName == "" {
		problems = append(problems, "could not find this machine's tailnet name")
	}
	p.URL = fmt.Sprintf("https://%s/", p.DNSName)
	if f.HTTPSPort != 443 {
		p.URL = fmt.Sprintf("https://%s:%d/", p.DNSName, f.HTTPSPort)
	}
	// Refuse to clobber an existing serve/funnel config on that port.
	if serveJSON, err := run(ctx, []string{ts, "serve", "status", "--json"}); err == nil {
		var sc struct {
			TCP map[string]json.RawMessage
		}
		_ = json.Unmarshal([]byte(serveJSON), &sc)
		if _, used := sc.TCP[strconv.Itoa(f.HTTPSPort)]; used {
			problems = append(problems, fmt.Sprintf("port %d already has a tailscale serve/funnel config; pick another funnel https_port or remove it first (tailscale serve status)", f.HTTPSPort))
		}
	}
	// The listener must be up and must NOT expose the ingest API.
	target := strings.TrimSuffix(f.Target, "/")
	if code := probe(target + "/healthz"); code != 200 {
		problems = append(problems, fmt.Sprintf("the read-only listener %s is not answering (is codeshow serve running with public_listen?)", target))
	} else if code := probe(target + "/api/v1/whoami"); code != 404 {
		problems = append(problems, fmt.Sprintf("%s answers the ingest API (HTTP %d); funnel must point at the read-only listener", target, code))
	}
	disc := c.Discord.Enabled
	discOnly := disc && c.Discord.DiscordPublicOnly()
	if disc {
		problems = append(problems, discordPreflight(c, target, p.URL, discOnly)...)
	}
	p.Command = []string{ts, "funnel", "--bg", fmt.Sprintf("--https=%d", f.HTTPSPort), target}
	p.Undo = []string{ts, "funnel", fmt.Sprintf("--https=%d", f.HTTPSPort), "off"}

	sessions, _ := st.ListSessions(ctx, 0)
	for _, s := range sessions {
		if s.Ended == nil {
			p.Sessions = append(p.Sessions, fmt.Sprintf("%s  %s#live=%s", snapshot.CleanText(s.Title), p.URL, s.ID))
		}
	}
	p.Summary = &review.Summary{
		Title:   "Turn on tailscale funnel for the live viewer",
		Warning: "Anyone on the internet with a link can then watch your live sessions and read frozen snapshots.",
		Facts: [][2]string{
			{"Public URL", p.URL},
			{"Exposes", target + " (read-only: viewer, live.json, snapshots; NOT the ingest API)"},
			{"Command", strings.Join(p.Command, " ")},
			{"Undo", strings.Join(p.Undo, " ") + "   (or: codeshow live off)"},
			{"Live now", fmt.Sprintf("%d session(s)", len(p.Sessions))},
		},
		Lists: []review.List{{Title: "Live sessions that become reachable", Items: p.Sessions, Empty: "(none live right now; future sessions will be reachable too)"}},
		Checklist: []string{
			"Anyone with a session link can watch it while funnel is on.",
			"The excluded-files rules (.env, keys, credentials, gitignored files) are what I expect.",
			"I will turn funnel off after the stream (codeshow live off).",
		},
		Problems: problems,
		Confirm:  "Run tailscale funnel now?",
		Action:   "Turn on",
	}
	if disc {
		d := c.EffectiveDiscord()
		t := c.EffectiveThrowaway()
		sm := p.Summary
		host := strings.TrimSuffix(strings.TrimPrefix(p.URL, "https://"), "/")
		routes := []string{
			"/discord/ (index.html, *.js, *.css)   the Activity's files",
			"/discord/api/config, /discord/api/token   Activity sign-in (code → token exchange, server side)",
			"/discord/api/instance|refresh|bind|unbind|report   the Activity's API (Activity token required)",
			"/discord/live/…, /discord/snapshots/…   read API, only for sessions bound to the caller's Activity instance",
			"/discord/signin, /discord/callback, /discord/token, /discord/signout   :Codeshow discord sign-in",
			"/discord/api/v1/…   ingest, ONLY for Discord-linked tokens (cs_dsc_…), only throwaway Discord sessions",
			"/healthz",
		}
		if discOnly {
			sm.Title = "Turn on tailscale funnel for Discord mode"
			sm.Warning = "The codeshow Discord Activity, its sign-in, and ingest for Discord-signed-in streamers become reachable from the internet. Nothing else does."
			sm.Facts[1] = [2]string{"Exposes", target + " (Discord routes only; no keyed ingest, no admin, no general viewer)"}
			sm.Lists = nil
			sm.Checklist = nil
		} else {
			sm.Title = "Turn on tailscale funnel for the live viewer and Discord mode"
			sm.Warning = "Anyone on the internet with a link can watch your live sessions and read frozen snapshots; the Discord Activity, its sign-in and Discord ingest become reachable too."
			sm.Facts[1] = [2]string{"Exposes", target + " (read-only viewer + Discord routes; NOT the keyed ingest API)"}
			routes = append(routes, "/, /live/…, /snapshots/…, /site.json   the read-only viewer (every live session, by its link)")
		}
		sm.Facts = append(sm.Facts,
			[2]string{"Discord app", d.ApplicationID},
			[2]string{"URL mapping", "/  →  " + host + "/discord   (Developer Portal → Activities → URL Mappings)"},
			[2]string{"OAuth2 redirect", c.PublicURL + "discord/callback   (Developer Portal → OAuth2 → Redirects)"},
			[2]string{"Discord limits", fmt.Sprintf("%d live / %d per hour per Discord user; %d per hour per address; %d sessions, %s server-wide (shared with anonymous)",
				d.ConcurrentPerUser, d.SessionsPerUserPerHour, d.SessionsPerIPPerHour, t.MaxSessions, humanBytes(t.MaxTotalBytes))},
			[2]string{"Discord lifetime", fmt.Sprintf("deleted on stop, after %s idle, or %s after start (nothing kept)", t.IdleTimeout.Duration, d.SessionTTL.Duration)},
		)
		sm.Lists = append(sm.Lists, review.List{Title: "Routes reachable from the internet", Items: routes})
		sm.Checklist = append(sm.Checklist,
			"Anyone with a Discord account can sign in with :Codeshow discord and push throwaway code sessions to this computer, within the limits shown.",
			"Discord sessions are deleted when the streamer stops, goes idle, or after the session lifetime; nothing is kept.",
			"The Developer Portal has exactly the URL mapping and OAuth2 redirect shown (docs/DISCORD.md), and the client secret and bot token files are 0600.",
			"Reports arrive in `codeshow admin reports`; I can end a session with `codeshow admin discord end` and turn everything off with `codeshow live off`.",
		)
	}
	return p, nil
}

func humanBytes(n int64) string {
	if n <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%d MiB", n>>20)
}

// discordPreflight checks the read-only listener in Discord mode: the relay answers, its app id
// is the configured one, keyed ingest and admin paths are refused, and (public_only) the general
// viewer is not served. It also checks that public_url is the funnel URL (the sign-in redirect
// registered in the Developer Portal is built from it).
func discordPreflight(c *config.Config, target, funnelURL string, discOnly bool) []string {
	var problems []string
	if c.PublicURL != funnelURL {
		problems = append(problems, fmt.Sprintf("public_url is %q but the funnel URL is %q: set public_url = %q (the Discord sign-in redirect is built from it)", c.PublicURL, funnelURL, funnelURL))
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	res, err := cl.Get(target + "/discord/api/config")
	if err != nil {
		return append(problems, "the read-only listener does not answer /discord/api/config (is codeshow serve running with [discord] enabled?)")
	}
	var cfg struct {
		ApplicationID string `json:"application_id"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 16<<10)).Decode(&cfg)
	res.Body.Close()
	if res.StatusCode != 200 || cfg.ApplicationID != c.Discord.ApplicationID {
		problems = append(problems, fmt.Sprintf("%s/discord/api/config does not name application %s (HTTP %d); restart codeshow serve after changing [discord]", target, c.Discord.ApplicationID, res.StatusCode))
	}
	refused := []string{"/api/v1/whoami", "/api/v1/sessions", "/api/v1/throwaway", "/cli/token", "/admin", "/dashboard", "/abuse"}
	if discOnly {
		refused = append(refused, "/site.json", "/live/aaaaaaaaaaaaaaaaaaaaaaaaaa/live.json", "/index.html")
	}
	for _, p := range refused {
		if code := probe(target + p); code != 404 {
			problems = append(problems, fmt.Sprintf("%s%s answers HTTP %d; it must not be public (404)", target, p, code))
		}
	}
	return problems
}

// Execute runs the funnel command. It refuses without an approval for this plan.
func Execute(ctx context.Context, p *Plan, a review.Approval, log io.Writer) error {
	if !a.Approves(p.Summary.ID()) || len(p.Summary.Problems) > 0 {
		return errors.New("refusing to enable funnel without an approved review")
	}
	out, err := run(ctx, p.Command)
	fmt.Fprint(log, out)
	if err != nil {
		return err
	}
	fmt.Fprintf(log, "funnel on: %s\nundo: %s\n", p.URL, strings.Join(p.Undo, " "))
	return nil
}

// Off turns funnel off for the configured port (no review needed to make things private).
func Off(ctx context.Context, f config.Funnel, log io.Writer) error {
	argv := []string{f.Tailscale, "funnel", fmt.Sprintf("--https=%d", f.HTTPSPort), "off"}
	out, err := run(ctx, argv)
	fmt.Fprint(log, out)
	if err == nil {
		fmt.Fprintf(log, "funnel off (%s)\n", strings.Join(argv, " "))
	}
	return err
}
