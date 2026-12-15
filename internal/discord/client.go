// Package discord is codeshow's Discord relay (docs/DISCORD-RELAY.md): the codeshow Activity
// (served under /discord/), its token exchange and instance API, the binding of a streamer's live
// session to the Activity instance they opened, the Discord half of `:Codeshow discord` sign-in,
// and ingest for Discord-linked tokens. It runs inside `codeshow serve` (Discord mode); the HTTP
// contract is written so a Cloudflare Worker can implement it later.
package discord

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/lcommit/codeshow/internal/store"
)

// Client talks to Discord's OAuth2 and REST API. The client secret and bot token are sent only to
// Discord (APIURL), never to a browser, an Activity client or a log.
type Client struct {
	AppID        string
	ClientSecret string
	BotToken     string
	APIURL       string // https://discord.com/api (tests: a fake)
	HTTP         *http.Client

	mu    sync.Mutex
	cache map[string]instanceEntry // instance id → users, for a few seconds
}

type instanceEntry struct {
	users map[string]bool
	ok    bool // false: Discord said the instance does not exist
	at    time.Time
}

// ErrDiscord is an unexpected answer from Discord (network, 5xx, malformed JSON).
var ErrDiscord = errors.New("Discord did not answer as expected")

// ErrBadCode is a code Discord refused (expired, used, foreign).
var ErrBadCode = errors.New("Discord refused the sign-in code")

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

// Exchange trades an authorization code for an access token. redirectURI and verifier are empty
// for an Activity's code (Activities send no redirect_uri); the CLI sign-in sends both (PKCE).
func (c *Client) Exchange(ctx context.Context, code, redirectURI, verifier string) (string, error) {
	if code == "" || len(code) > 512 {
		return "", ErrBadCode
	}
	form := url.Values{"client_id": {c.AppID}, "client_secret": {c.ClientSecret}, "grant_type": {"authorization_code"}, "code": {code}}
	if redirectURI != "" {
		form.Set("redirect_uri", redirectURI)
	}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.APIURL+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := c.http().Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrDiscord, err)
	}
	defer res.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
		TokenType   string `json:"token_type"`
		Scope       string `json:"scope"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode == 400 || res.StatusCode == 401 {
		return "", ErrBadCode
	}
	if res.StatusCode != 200 || json.Unmarshal(b, &out) != nil || out.AccessToken == "" {
		return "", fmt.Errorf("%w: token endpoint HTTP %d", ErrDiscord, res.StatusCode)
	}
	if out.Scope != "" && !hasScope(out.Scope, "identify") {
		return "", fmt.Errorf("%w: the identify scope was not granted", ErrBadCode)
	}
	return out.AccessToken, nil
}

func hasScope(list, want string) bool {
	for _, s := range strings.Fields(list) {
		if s == want {
			return true
		}
	}
	return false
}

// Me reads the user an access token belongs to (GET /users/@me). This is the only source of a
// Discord user id the relay trusts.
func (c *Client) Me(ctx context.Context, accessToken string) (store.DiscordUser, error) {
	var u struct {
		ID         string  `json:"id"`
		Username   string  `json:"username"`
		GlobalName *string `json:"global_name"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.APIURL+"/users/@me", nil)
	if err != nil {
		return store.DiscordUser{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	res, err := c.http().Do(req)
	if err != nil {
		return store.DiscordUser{}, fmt.Errorf("%w: %v", ErrDiscord, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode == 401 {
		return store.DiscordUser{}, ErrBadCode
	}
	if res.StatusCode != 200 || json.Unmarshal(b, &u) != nil || !store.ValidSnowflake(u.ID) {
		return store.DiscordUser{}, fmt.Errorf("%w: /users/@me HTTP %d", ErrDiscord, res.StatusCode)
	}
	name := u.Username
	if u.GlobalName != nil && *u.GlobalName != "" {
		name = *u.GlobalName
	}
	return store.DiscordUser{ID: u.ID, Name: name}, nil
}

// InInstance reports whether a Discord user is in an Activity instance of this application, by
// asking Discord (GET /applications/{app}/activity-instances/{instance}, bot token). Answers are
// cached for a few seconds. fresh skips the cache (binding).
func (c *Client) InInstance(ctx context.Context, instanceID, userID string, fresh bool) (bool, error) {
	c.mu.Lock()
	if c.cache == nil {
		c.cache = map[string]instanceEntry{}
	}
	e, hit := c.cache[instanceID]
	c.mu.Unlock()
	if hit && !fresh && time.Since(e.at) < 10*time.Second && (e.users[userID] || !e.ok) {
		return e.ok && e.users[userID], nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.APIURL+"/applications/"+url.PathEscape(c.AppID)+"/activity-instances/"+url.PathEscape(instanceID), nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "Bot "+c.BotToken)
	res, err := c.http().Do(req)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrDiscord, err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 256<<10))
	e = instanceEntry{users: map[string]bool{}, at: time.Now()}
	switch res.StatusCode {
	case 200:
		var out struct {
			ApplicationID string   `json:"application_id"`
			InstanceID    string   `json:"instance_id"`
			Users         []string `json:"users"`
		}
		if json.Unmarshal(b, &out) != nil || out.InstanceID != instanceID || (out.ApplicationID != "" && out.ApplicationID != c.AppID) {
			return false, fmt.Errorf("%w: activity-instances answer does not match the request", ErrDiscord)
		}
		e.ok = true
		for _, u := range out.Users {
			e.users[u] = true
		}
	case 404:
		e.ok = false
	default:
		return false, fmt.Errorf("%w: activity-instances HTTP %d", ErrDiscord, res.StatusCode)
	}
	c.mu.Lock()
	c.cache[instanceID] = e
	if len(c.cache) > 1000 {
		for k, v := range c.cache {
			if time.Since(v.at) > time.Minute {
				delete(c.cache, k)
			}
		}
	}
	c.mu.Unlock()
	return e.ok && e.users[userID], nil
}
