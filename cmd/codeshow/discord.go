package main

// `codeshow discord login|logout|status`: the streamer's Discord sign-in for the codeshow
// Activity. `:Codeshow discord` runs `codeshow discord login --json` when it has no token. The
// browser goes to the relay's /discord/signin, then Discord, then back to a loopback listener with
// a one-time code; the CLI trades code + PKCE verifier for a Discord-linked push token and saves
// it to ~/.config/codeshow/discord-token (0600). The token is never printed, never in a URL,
// never in argv.

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/cliauth"
	"github.com/lcommit/codeshow/internal/userconfig"
)

func readDiscordToken() string {
	if t := strings.TrimSpace(os.Getenv("CODESHOW_DISCORD_TOKEN")); t != "" {
		return t
	}
	b, err := os.ReadFile(userconfig.DiscordTokenFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// discordRelay is the relay base URL (with a trailing slash): --server, else config.toml's
// discord_server, else the build default, else config.toml's server.
func discordRelay(flagServer string) (string, error) {
	s := flagServer
	if s == "" {
		c, _, err := userconfig.Load()
		if err != nil {
			return "", err
		}
		s = c.Discord()
		if s == "" {
			s = c.Server
		}
	}
	if s == "" {
		return "", errors.New("no codeshow relay for Discord: pass --server https://… (or set discord_server in ~/.config/codeshow/config.toml)")
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", fmt.Errorf("server %q is not an http(s) URL", s)
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", fmt.Errorf("server %q must use https (http only for localhost)", s)
	}
	return strings.TrimSuffix(s, "/") + "/", nil
}

func isLoopbackHost(h string) bool {
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// relayInfo asks the relay whether it runs Discord mode (GET discord/api/config).
func relayInfo(ctx context.Context, relay string) (string, error) {
	cl := &http.Client{Timeout: 10 * time.Second}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, relay+"discord/api/config", nil)
	res, err := cl.Do(req)
	if err != nil {
		return "", fmt.Errorf("cannot reach %s: %w", relay, err)
	}
	defer res.Body.Close()
	var out struct {
		ApplicationID string `json:"application_id"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 16<<10))
	if res.StatusCode != 200 || json.Unmarshal(b, &out) != nil || out.ApplicationID == "" {
		return "", fmt.Errorf("%s does not offer the codeshow Discord Activity (HTTP %d)", relay, res.StatusCode)
	}
	return out.ApplicationID, nil
}

func cmdDiscord(args []string) error {
	fset := flag.NewFlagSet("discord", flag.ExitOnError)
	server := fset.String("server", "", "the codeshow relay (default: discord_server in config.toml, else the built-in default, else server)")
	asJSON := fset.Bool("json", false, "print JSON (for the Neovim plugin)")
	name := fset.String("name", "", "computer name shown on the sign-in (default: hostname)")
	_ = fset.Bool("from-nvim", false, "started by :Codeshow discord")
	pos := parseArgs(fset, args)
	sub := "status"
	if len(pos) > 0 {
		sub = pos[0]
	}
	out := func(v map[string]any, human string) error {
		if *asJSON {
			return json.NewEncoder(os.Stdout).Encode(v)
		}
		fmt.Println(human)
		return nil
	}
	fail := func(err error) error {
		if *asJSON {
			_ = json.NewEncoder(os.Stdout).Encode(map[string]any{"ok": false, "error": err.Error()})
			os.Exit(1)
		}
		return err
	}
	relay, err := discordRelay(*server)
	if err != nil {
		return fail(err)
	}
	ctx := context.Background()
	switch sub {
	case "login", "signin":
		if _, err := relayInfo(ctx, relay); err != nil {
			return fail(err)
		}
		res, err := cliauth.Login(ctx, cliauth.Options{
			Server: relay, Name: *name, AuthorizePath: "discord/signin", TokenPath: "discord/token",
			Ready: func(u string) {
				fmt.Fprintf(os.Stderr, "Opening your browser to sign in with Discord.\nIf it does not open, visit: %s\n", u)
			},
		})
		if err != nil {
			return fail(err)
		}
		if !strings.HasPrefix(res.Key, "cs_dsc_") {
			return fail(errors.New("the relay answered something that is not a Discord sign-in token"))
		}
		if err := userconfig.WriteKeyFile(userconfig.DiscordTokenFile(), res.Key); err != nil {
			return fail(err)
		}
		return out(map[string]any{"ok": true, "server": relay, "prefix": res.Prefix, "user": res.User, "user_id": res.UserID, "expires": res.Expires,
			"token_file": userconfig.DiscordTokenFile()},
			fmt.Sprintf("Signed in with Discord as %s (token %s…, saved to %s, expires %s).\nIn Neovim: :Codeshow discord", res.User, res.Prefix, tildePath(userconfig.DiscordTokenFile()), res.Expires))
	case "logout", "signout":
		tok := readDiscordToken()
		revoked := false
		if tok != "" {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, relay+"discord/signout", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			if res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req); err == nil {
				var r struct {
					Revoked bool `json:"revoked"`
				}
				_ = json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&r)
				res.Body.Close()
				revoked = r.Revoked
			}
		}
		if err := os.Remove(userconfig.DiscordTokenFile()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fail(err)
		}
		return out(map[string]any{"ok": true, "revoked": revoked}, map[bool]string{true: "Signed out: the token was revoked on the relay and deleted here.",
			false: "Signed out here (the token file is deleted; the relay could not be told, the token expires on its own)."}[revoked])
	case "status":
		tok := readDiscordToken()
		if tok == "" {
			return out(map[string]any{"ok": true, "signed_in": false, "server": relay}, "Not signed in with Discord. Run: codeshow discord login (or :Codeshow discord)")
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, relay+"discord/api/v1/whoami", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
		if err != nil {
			return fail(fmt.Errorf("cannot reach %s: %w", relay, err))
		}
		defer res.Body.Close()
		var w struct {
			User struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"user"`
			Token struct {
				Prefix  string `json:"prefix"`
				Expires string `json:"expires"`
			} `json:"token"`
			Error string `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&w)
		if res.StatusCode != 200 {
			return out(map[string]any{"ok": true, "signed_in": false, "server": relay, "error": w.Error}, "The saved Discord token was refused: "+w.Error+"\nRun: codeshow discord login")
		}
		return out(map[string]any{"ok": true, "signed_in": true, "server": relay, "user": w.User.Name, "user_id": w.User.ID, "prefix": w.Token.Prefix, "expires": w.Token.Expires},
			fmt.Sprintf("Signed in with Discord as %s on %s (token %s…, expires %s).", w.User.Name, relay, w.Token.Prefix, w.Token.Expires))
	}
	return fail(fmt.Errorf("usage: codeshow discord login|logout|status [--server URL] [--json]"))
}

func tildePath(p string) string {
	if h := userconfig.Home(); h != "" && strings.HasPrefix(p, h+"/") {
		return "~/" + strings.TrimPrefix(p, h+"/")
	}
	return p
}
