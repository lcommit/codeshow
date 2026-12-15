package discord

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/ratelimit"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
)

// Prefix is where the relay lives on both listeners.
const Prefix = "/discord/"

// ActivityCSP is the Content-Security-Policy of the Activity's files. Inside Discord, 'self' is
// https://<app_id>.discordsays.com, so every fetch stays on Discord's proxy (Discord applies its
// own, similar policy on top).
const ActivityCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; " +
	"img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'"

// Options configure the relay.
type Options struct {
	Server    *server.Server
	Config    config.Discord // effective (config.EffectiveDiscord)
	PublicURL string         // the server's public_url (the CLI sign-in's redirect is <public_url>discord/callback)
	Activity  fs.FS          // the Activity bundle (viewer/dist/discord); nil = none
	Logger    *slog.Logger
	ClientIPs *ratelimit.ClientIP
	Client    *Client // nil = a real Discord client from Config
}

// Relay is the /discord/ handler and the server's DiscordHooks.
type Relay struct {
	o      Options
	st     *store.Store
	dc     *Client
	mux    *http.ServeMux
	ingest http.Handler
	read   http.Handler

	changeMu sync.Mutex
	changed  chan struct{} // closed and replaced on every change that may alter an instance's state

	userRL     *ratelimit.Limiter // Activity API requests per Discord user
	exchangeRL *ratelimit.Limiter // Activity token exchanges, whole server (each one calls Discord)
	signinRL   *ratelimit.Limiter // CLI sign-ins per client address
	reportRL   *ratelimit.Limiter // reports per Discord user
}

type ctxKey struct{}

// New builds the relay and attaches it to the server (Server.SetDiscord).
func New(o Options) *Relay {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	c := o.Config
	if o.Client == nil {
		o.Client = &Client{AppID: c.ApplicationID, ClientSecret: c.ClientSecret, BotToken: c.BotToken, APIURL: c.APIURL}
	}
	if !strings.HasSuffix(o.PublicURL, "/") {
		o.PublicURL += "/"
	}
	r := &Relay{o: o, st: o.Server.Store(), dc: o.Client, changed: make(chan struct{})}
	r.userRL = ratelimit.New(c.ActivityRate, int(c.ActivityRate*10))
	r.exchangeRL = ratelimit.New(10, 100)
	r.signinRL = ratelimit.New(float64(c.SignInsPerIPPerHour)/3600, max(c.SignInsPerIPPerHour, 1))
	r.reportRL = ratelimit.New(10.0/3600, 10)
	r.ingest = http.StripPrefix("/discord", o.Server.DiscordIngest())
	r.read = http.StripPrefix("/discord", o.Server.RelayRead(func(req *http.Request, sid string) bool {
		t, _ := req.Context().Value(ctxKey{}).(*store.ActivityToken)
		return t != nil && r.st.Bound(req.Context(), t.InstanceID, sid)
	}))
	m := http.NewServeMux()
	m.HandleFunc("GET /discord/api/config", r.config)
	m.HandleFunc("POST /discord/api/token", r.token)
	m.HandleFunc("POST /discord/api/refresh", r.activity(r.refresh))
	m.HandleFunc("GET /discord/api/instance", r.activity(r.instance))
	m.HandleFunc("POST /discord/api/bind", r.activity(r.bind))
	m.HandleFunc("POST /discord/api/unbind", r.activity(r.unbind))
	m.HandleFunc("POST /discord/api/report", r.activity(r.report))
	m.Handle("/discord/api/v1/", r.ingest)
	m.HandleFunc("/discord/api/", func(w http.ResponseWriter, _ *http.Request) { jsonError(w, 404, "no such API endpoint") })
	m.HandleFunc("GET /discord/live/", r.activity(func(w http.ResponseWriter, req *http.Request, _ *store.ActivityToken) { r.read.ServeHTTP(w, req) }))
	m.HandleFunc("GET /discord/snapshots/", r.activity(func(w http.ResponseWriter, req *http.Request, _ *store.ActivityToken) { r.read.ServeHTTP(w, req) }))
	m.HandleFunc("GET /discord/signin", r.signin)
	m.HandleFunc("GET /discord/callback", r.callback)
	m.HandleFunc("POST /discord/token", r.cliToken)
	m.HandleFunc("POST /discord/signout", r.signout)
	m.HandleFunc("/discord/", r.static)
	r.mux = m
	o.Server.SetDiscord(r, r)
	return r
}

func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) { r.mux.ServeHTTP(w, req) }

// SessionCreated and SessionGone (server.DiscordHooks) wake waiting Activity clients.
func (r *Relay) SessionCreated(int64, string) { r.broadcast() }
func (r *Relay) SessionGone(string)           { r.broadcast() }

func (r *Relay) broadcast() {
	r.changeMu.Lock()
	close(r.changed)
	r.changed = make(chan struct{})
	r.changeMu.Unlock()
}

func (r *Relay) changes() <-chan struct{} {
	r.changeMu.Lock()
	defer r.changeMu.Unlock()
	return r.changed
}

// ---- helpers ---------------------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func readJSON(req *http.Request, max int64, v any) error {
	dec := json.NewDecoder(io.LimitReader(req.Body, max))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func tooMany(w http.ResponseWriter, retry time.Duration, msg string) {
	secs := max(int(retry.Seconds()+0.999), 1)
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	jsonError(w, 429, msg)
}

func random(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

var instanceRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func bearer(req *http.Request) string {
	t, _ := strings.CutPrefix(req.Header.Get("Authorization"), "Bearer ")
	return strings.TrimSpace(t)
}

// activity requires a valid Activity token and applies the per-user rate limit.
func (r *Relay) activity(next func(http.ResponseWriter, *http.Request, *store.ActivityToken)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		t, err := r.st.AuthenticateActivity(req.Context(), bearer(req))
		if err != nil {
			if !errors.Is(err, store.ErrUnauthorized) {
				r.o.Logger.Error("activity auth", "err", err)
				jsonError(w, 500, "internal error")
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="codeshow-activity", error="invalid_token"`)
			jsonError(w, 401, "sign in again (the Activity's token is missing or expired)")
			return
		}
		if ok, retry := r.userRL.Allow("u:" + t.DiscordID); !ok {
			tooMany(w, retry, "too many requests; slow down")
			return
		}
		next(w, req.WithContext(context.WithValue(req.Context(), ctxKey{}, t)), t)
	}
}

// ---- the Activity's API --------------------------------------------------------------------------------

func (r *Relay) config(w http.ResponseWriter, _ *http.Request) {
	// viewer: where comment links made in the Activity point (the server's public viewer; D214).
	writeJSON(w, 200, map[string]any{"application_id": r.o.Config.ApplicationID, "scope": []string{"identify"}, "viewer": r.o.PublicURL})
}

type userJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// token is POST /discord/api/token {code, instance_id}: the server exchanges the code the
// Activity got from authorize (client secret, server side only), reads the user from Discord,
// checks with Discord that this user is in that Activity instance, and answers the Discord access
// token (for the SDK's authenticate) plus a short-lived Activity token bound to (user, instance).
func (r *Relay) token(w http.ResponseWriter, req *http.Request) {
	if ok, retry := r.exchangeRL.Allow("all"); !ok {
		tooMany(w, retry, "too many sign-ins right now; try again in a moment")
		return
	}
	var in struct {
		Code       string `json:"code"`
		InstanceID string `json:"instance_id"`
	}
	if err := readJSON(req, 8<<10, &in); err != nil || in.Code == "" || !instanceRe.MatchString(in.InstanceID) {
		jsonError(w, 400, "bad request")
		return
	}
	ctx := req.Context()
	access, err := r.dc.Exchange(ctx, in.Code, "", "")
	if err != nil {
		r.discordFailed(w, "activity token exchange", err)
		return
	}
	u, err := r.dc.Me(ctx, access)
	if err != nil {
		r.discordFailed(w, "activity /users/@me", err)
		return
	}
	if !r.member(w, ctx, in.InstanceID, u.ID, false) {
		return
	}
	tok, at, err := r.st.CreateActivityToken(ctx, u, in.InstanceID, r.o.Config.ActivityTokenTTL.Duration)
	if err != nil {
		r.o.Logger.Error("activity token", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	writeJSON(w, 200, map[string]any{
		"access_token": access, "token": tok, "expires_in": int64(time.Until(at.Expires).Seconds()),
		"user": userJSON{u.ID, at.Name},
	})
}

// member checks with Discord that user is in instance; it answers the error itself.
func (r *Relay) member(w http.ResponseWriter, ctx context.Context, instance, user string, fresh bool) bool {
	in, err := r.dc.InInstance(ctx, instance, user, fresh)
	if err != nil {
		r.discordFailed(w, "activity-instances", err)
		return false
	}
	if !in {
		jsonError(w, 403, "Discord says you are not in this Activity")
		return false
	}
	return true
}

func (r *Relay) discordFailed(w http.ResponseWriter, what string, err error) {
	if errors.Is(err, ErrBadCode) {
		jsonError(w, 401, "Discord refused the sign-in; try opening the Activity again")
		return
	}
	r.o.Logger.Warn("discord api", "call", what, "err", err)
	w.Header().Set("Retry-After", "5")
	jsonError(w, 502, "could not reach Discord; try again in a moment")
}

// refresh trades a valid Activity token for a new one (membership is checked again).
func (r *Relay) refresh(w http.ResponseWriter, req *http.Request, t *store.ActivityToken) {
	ctx := req.Context()
	if !r.member(w, ctx, t.InstanceID, t.DiscordID, false) {
		return
	}
	tok, at, err := r.st.CreateActivityToken(ctx, store.DiscordUser{ID: t.DiscordID, Name: t.Name}, t.InstanceID, r.o.Config.ActivityTokenTTL.Duration)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	// The old token stays valid until it expires (at most ActivityTokenTTL): requests already in
	// flight with it (a held long-poll) must not fail and set off another refresh.
	writeJSON(w, 200, map[string]any{"token": tok, "expires_in": int64(time.Until(at.Expires).Seconds())})
}

type sessionJSON struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Started string   `json:"started"`
	User    userJSON `json:"user"`
	Mine    bool     `json:"mine"`
}

type instanceState struct {
	ETag     string        `json:"etag"`
	Instance string        `json:"instance"`
	You      youJSON       `json:"you"`
	Sessions []sessionJSON `json:"sessions"`
}

type youJSON struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Streamer bool     `json:"streamer"` // signed in with :Codeshow discord on this server
	Live     []string `json:"live"`     // your live Discord sessions
	Bound    []string `json:"bound"`    // those of them shown in this instance
}

func (r *Relay) state(ctx context.Context, t *store.ActivityToken) (*instanceState, error) {
	st := &instanceState{Instance: t.InstanceID, You: youJSON{ID: t.DiscordID, Name: t.Name, Live: []string{}, Bound: []string{}}, Sessions: []sessionJSON{}}
	bound, err := r.st.InstanceSessions(ctx, t.InstanceID)
	if err != nil {
		return nil, err
	}
	boundIDs := map[string]bool{}
	for _, b := range bound {
		boundIDs[b.Session.ID] = true
		st.Sessions = append(st.Sessions, sessionJSON{ID: b.Session.ID, Title: b.Session.Title, Started: b.Session.Started.UTC().Format(time.RFC3339),
			User: userJSON{b.DiscordID, b.User}, Mine: b.DiscordID == t.DiscordID})
	}
	if a, err := r.st.DiscordAccount(ctx, t.DiscordID); err == nil {
		st.You.Streamer = true
		live, err := r.st.LiveDiscordSessions(ctx, a.ID)
		if err != nil {
			return nil, err
		}
		for _, ss := range live {
			st.You.Live = append(st.You.Live, ss.ID)
			if boundIDs[ss.ID] {
				st.You.Bound = append(st.You.Bound, ss.ID)
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	b, _ := json.Marshal(st)
	sum := sha256.Sum256(b)
	st.ETag = hex.EncodeToString(sum[:8])
	return st, nil
}

// instance is GET /discord/api/instance[?after=<etag>&wait=<s>]: who is streaming here, and
// (for a streamer) their own live sessions. Long-polls like live.json.
func (r *Relay) instance(w http.ResponseWriter, req *http.Request, t *store.ActivityToken) {
	ctx := req.Context()
	after := req.URL.Query().Get("after")
	wait, _ := strconv.Atoi(req.URL.Query().Get("wait"))
	wait = min(max(wait, 0), 25)
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	for {
		ch := r.changes()
		st, err := r.state(ctx, t)
		if err != nil {
			r.o.Logger.Error("instance state", "err", err)
			jsonError(w, 500, "internal error")
			return
		}
		if wait == 0 || after == "" || st.ETag != after {
			writeJSON(w, 200, st)
			return
		}
		select {
		case <-ch:
		case <-deadline.C:
			writeJSON(w, 200, st)
			return
		case <-ctx.Done():
			return
		}
	}
}

// bind is POST /discord/api/bind {session?}: the caller shows their own live Discord session(s)
// in the Activity instance their token is bound to. The Discord user is the one the server read
// from Discord at sign-in, and Discord is asked again (fresh) that they are in this instance; no
// id sent by the client is trusted for either.
func (r *Relay) bind(w http.ResponseWriter, req *http.Request, t *store.ActivityToken) {
	var in struct {
		Session string `json:"session"`
	}
	if err := readJSON(req, 4<<10, &in); err != nil && !errors.Is(err, io.EOF) {
		jsonError(w, 400, "bad request")
		return
	}
	ctx := req.Context()
	a, err := r.st.DiscordAccount(ctx, t.DiscordID)
	if errors.Is(err, store.ErrNotFound) {
		jsonError(w, 409, "you have no live session: start one in Neovim with :Codeshow discord")
		return
	}
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	if a.Suspended {
		jsonError(w, 403, "this Discord account is suspended on this server")
		return
	}
	live, err := r.st.LiveDiscordSessions(ctx, a.ID)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	var pick []string
	for _, ss := range live {
		if in.Session == "" || in.Session == ss.ID {
			pick = append(pick, ss.ID)
		}
	}
	if len(pick) == 0 {
		jsonError(w, 409, "you have no live session: start one in Neovim with :Codeshow discord")
		return
	}
	if !r.member(w, ctx, t.InstanceID, t.DiscordID, true) {
		return
	}
	for _, id := range pick {
		if err := r.st.Bind(ctx, t.InstanceID, id); err != nil {
			jsonError(w, 500, "internal error")
			return
		}
	}
	r.o.Logger.Info("discord session bound", "sessions", len(pick))
	r.broadcast()
	st, err := r.state(ctx, t)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	writeJSON(w, 200, st)
}

// unbind is POST /discord/api/unbind {session}: a streamer stops showing their own session here.
func (r *Relay) unbind(w http.ResponseWriter, req *http.Request, t *store.ActivityToken) {
	var in struct {
		Session string `json:"session"`
	}
	if err := readJSON(req, 4<<10, &in); err != nil || in.Session == "" {
		jsonError(w, 400, "bad request")
		return
	}
	ctx := req.Context()
	ss, err := r.st.GetSession(ctx, in.Session)
	if err != nil || !ss.Discord || r.st.DiscordIDOf(ctx, ss.AccountID) != t.DiscordID {
		jsonError(w, 404, "no such session")
		return
	}
	if err := r.st.Unbind(ctx, t.InstanceID, ss.ID); err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	r.broadcast()
	st, err := r.state(ctx, t)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	writeJSON(w, 200, st)
}

// report is POST /discord/api/report {session, reason, details}: an abuse report about a session
// shown in the caller's instance (read with `codeshow admin reports`).
func (r *Relay) report(w http.ResponseWriter, req *http.Request, t *store.ActivityToken) {
	var in struct {
		Session string `json:"session"`
		Reason  string `json:"reason"`
		Details string `json:"details"`
	}
	if err := readJSON(req, 16<<10, &in); err != nil || in.Session == "" {
		jsonError(w, 400, "bad request")
		return
	}
	if ok, retry := r.reportRL.Allow("r:" + t.DiscordID); !ok {
		tooMany(w, retry, "too many reports from you; try again later")
		return
	}
	ctx := req.Context()
	if !r.st.Bound(ctx, t.InstanceID, in.Session) {
		jsonError(w, 404, "no such session")
		return
	}
	reasons := map[string]bool{"secrets": true, "malware": true, "illegal": true, "harassment": true, "copyright": true, "other": true}
	if !reasons[in.Reason] {
		in.Reason = "other"
	}
	id, err := r.st.AddReport(ctx, store.Report{
		Target: "#live=" + in.Session, Reason: in.Reason, Details: clean(in.Details, 4000),
		Contact: "discord user " + t.DiscordID + " (via the Activity)",
	})
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	r.o.Logger.Info("discord report", "report", id, "session", in.Session)
	writeJSON(w, 200, map[string]any{"ok": true})
}

func clean(s string, n int) string {
	var b strings.Builder
	for _, c := range s {
		if (c < 0x20 && c != '\n') || unicode.Is(unicode.Bidi_Control, c) {
			continue
		}
		b.WriteRune(c)
		if b.Len() >= n {
			break
		}
	}
	return strings.TrimSpace(b.String())
}

// ---- the Activity's files ----------------------------------------------------------------------------

var hashedAsset = regexp.MustCompile(`^/(chunks/)?[A-Za-z0-9_.]+-[A-Za-z0-9]{8,}\.(js|css)$`)

func (r *Relay) static(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		http.Error(w, "method not allowed", 405)
		return
	}
	if r.o.Activity == nil {
		http.NotFound(w, req)
		return
	}
	p := path.Clean("/" + strings.TrimPrefix(req.URL.Path, "/discord"))
	if p == "/" {
		p = "/index.html"
	}
	name := strings.TrimPrefix(p, "/")
	fi, err := fs.Stat(r.o.Activity, name)
	if err != nil || fi.IsDir() {
		http.NotFound(w, req)
		return
	}
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Content-Security-Policy", ActivityCSP)
	switch {
	case p == "/index.html":
		h.Set("Cache-Control", "no-cache")
	case hashedAsset.MatchString(p):
		h.Set("Cache-Control", "public, max-age=31536000, immutable")
	default:
		h.Set("Cache-Control", "public, max-age=3600")
	}
	b, err := fs.ReadFile(r.o.Activity, name)
	if err != nil {
		http.NotFound(w, req)
		return
	}
	types := map[string]string{".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8",
		".svg": "image/svg+xml", ".txt": "text/plain; charset=utf-8", ".json": "application/json"}
	if ct, ok := types[path.Ext(name)]; ok {
		h.Set("Content-Type", ct)
	}
	http.ServeContent(w, req, "", fi.ModTime(), strings.NewReader(string(b)))
}

// ---- `:Codeshow discord` sign-in (the CLI's loopback flow, Discord half) ------------------------------

var (
	cliStateRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	cliChallengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	cliVerifierRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
)

type cliRequest struct {
	State     string `json:"state"`
	Challenge string `json:"challenge"`
	Name      string `json:"name"`
	Port      int    `json:"port"`
}

func cleanName(s string) string {
	s = clean(strings.ReplaceAll(s, "\n", " "), 60)
	if s == "" {
		return "this computer"
	}
	return s
}

func parseCLIRequest(get func(string) string) (*cliRequest, error) {
	q := &cliRequest{State: get("state"), Challenge: get("challenge"), Name: cleanName(get("name"))}
	if !cliStateRe.MatchString(q.State) {
		return nil, errors.New("bad state")
	}
	if !cliChallengeRe.MatchString(q.Challenge) {
		return nil, errors.New("bad challenge")
	}
	p, err := strconv.Atoi(get("port"))
	if err != nil || p < 1024 || p > 65535 {
		return nil, errors.New("bad port")
	}
	q.Port = p
	return q, nil
}

func (q *cliRequest) loopback(params url.Values) string {
	return fmt.Sprintf("http://127.0.0.1:%d/callback?%s", q.Port, params.Encode())
}

func (r *Relay) cookieName() string {
	if strings.HasPrefix(r.o.PublicURL, "https://") {
		return "__Secure-cs_discord_flow"
	}
	return "cs_discord_flow"
}

func (r *Relay) redirectURI() string { return r.o.PublicURL + "discord/callback" }

func (r *Relay) clientIP(req *http.Request) string {
	if r.o.ClientIPs == nil {
		return req.RemoteAddr
	}
	return r.o.ClientIPs.Of(req)
}

// signin is GET /discord/signin?state&port&challenge&name (opened by `codeshow discord login`):
// it remembers the CLI's request, binds it to this browser with a cookie, and sends the browser
// to Discord's authorize page (scope identify, PKCE).
func (r *Relay) signin(w http.ResponseWriter, req *http.Request) {
	if ok, _ := r.signinRL.Allow("ip:" + r.clientIP(req)); !ok {
		page(w, 429, "Too many sign-ins", "Too many sign-in attempts from your address. Try again later.")
		return
	}
	q, err := parseCLIRequest(req.URL.Query().Get)
	if err != nil {
		page(w, 400, "Incomplete sign-in link", "This link from codeshow is incomplete ("+err.Error()+"). Run :Codeshow discord again.")
		return
	}
	state, browser, verifier := random(32), random(32), random(48)
	reqJSON, _ := json.Marshal(q)
	if err := r.st.CreateDiscordFlow(req.Context(), state, browser, reqJSON, verifier, 10*time.Minute); err != nil {
		r.o.Logger.Error("discord flow", "err", err)
		page(w, 500, "Something went wrong", "Try again.")
		return
	}
	http.SetCookie(w, &http.Cookie{Name: r.cookieName(), Value: browser, Path: "/discord/", MaxAge: 600, HttpOnly: true,
		Secure: strings.HasPrefix(r.o.PublicURL, "https://"), SameSite: http.SameSiteLaxMode})
	sum := sha256.Sum256([]byte(verifier))
	v := url.Values{
		"response_type": {"code"}, "client_id": {r.o.Config.ApplicationID}, "scope": {"identify"}, "state": {state},
		"redirect_uri": {r.redirectURI()}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, req, r.o.Config.AuthorizeURL+"?"+v.Encode(), http.StatusFound)
}

// callback is GET /discord/callback?code&state: Discord sends the browser back here. The flow is
// taken once (whatever the outcome) and must belong to this browser. The code is exchanged with
// the client secret and the PKCE verifier, the user is read from Discord, the Discord token is
// dropped, and the browser goes on to the CLI's loopback address with a one-time codeshow code
// (useless without the CLI's verifier). No token is ever in a URL or a page.
func (r *Relay) callback(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	qv := req.URL.Query()
	c, _ := req.Cookie(r.cookieName())
	browser := ""
	if c != nil {
		browser = c.Value
	}
	http.SetCookie(w, &http.Cookie{Name: r.cookieName(), Value: "", Path: "/discord/", MaxAge: -1, HttpOnly: true,
		Secure: strings.HasPrefix(r.o.PublicURL, "https://"), SameSite: http.SameSiteLaxMode})
	ctx := req.Context()
	flow, err := r.st.ConsumeDiscordFlow(ctx, qv.Get("state"), browser)
	if err != nil {
		page(w, 400, "This sign-in does not match", "It expired, was already used, or was started in another browser. Run :Codeshow discord again.")
		return
	}
	var q cliRequest
	if json.Unmarshal(flow.Request, &q) != nil || q.Port == 0 {
		page(w, 400, "This sign-in does not match", "Run :Codeshow discord again.")
		return
	}
	if e := qv.Get("error"); e != "" || qv.Get("code") == "" {
		http.Redirect(w, req, q.loopback(url.Values{"state": {q.State}, "error": {"access_denied"}}), http.StatusFound)
		return
	}
	access, err := r.dc.Exchange(ctx, qv.Get("code"), r.redirectURI(), flow.Verifier)
	if err != nil {
		r.o.Logger.Warn("discord sign-in exchange", "err", err)
		page(w, 502, "Discord sign-in failed", "Discord did not accept the sign-in. Run :Codeshow discord again.")
		return
	}
	u, err := r.dc.Me(ctx, access)
	if err != nil {
		r.o.Logger.Warn("discord sign-in /users/@me", "err", err)
		page(w, 502, "Discord sign-in failed", "Could not read your Discord account. Run :Codeshow discord again.")
		return
	}
	a, err := r.st.UpsertDiscordAccount(ctx, u)
	if err != nil {
		r.o.Logger.Error("discord account", "err", err)
		page(w, 500, "Something went wrong", "Run :Codeshow discord again.")
		return
	}
	if a.Suspended {
		page(w, 403, "Not allowed", "This Discord account is suspended on this codeshow server.")
		return
	}
	code, err := r.st.CreateDiscordGrant(ctx, a.ID, q.Challenge, "codeshow on "+q.Name, 5*time.Minute)
	if err != nil {
		page(w, 500, "Something went wrong", "Run :Codeshow discord again.")
		return
	}
	r.o.Logger.Info("discord sign-in approved", "account", a.ID)
	http.Redirect(w, req, q.loopback(url.Values{"state": {q.State}, "code": {code}}), http.StatusFound)
}

// cliToken is POST /discord/token {code, verifier}: the CLI trades the one-time code and its
// PKCE verifier for a Discord-linked push token (shown once; stored hashed).
func (r *Relay) cliToken(w http.ResponseWriter, req *http.Request) {
	if ok, _ := r.signinRL.Allow("ip:" + r.clientIP(req)); !ok {
		w.Header().Set("Retry-After", "600")
		jsonError(w, 429, "too many attempts; try again later")
		return
	}
	var in struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 4<<10)).Decode(&in); err != nil {
		jsonError(w, 400, "bad request")
		return
	}
	if !cliVerifierRe.MatchString(in.Verifier) {
		in.Verifier = "" // still burn the code
	}
	sum := sha256.Sum256([]byte(in.Verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	token, t, err := r.st.ExchangeDiscordGrant(req.Context(), in.Code, func(challenge string) bool {
		return in.Verifier != "" && subtle.ConstantTimeCompare([]byte(challenge), []byte(want)) == 1
	}, r.o.Config.TokenTTL.Duration)
	if errors.Is(err, store.ErrBadGrant) {
		r.o.Logger.Warn("discord token refused")
		jsonError(w, 400, err.Error())
		return
	}
	if err != nil {
		r.o.Logger.Error("discord token", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	r.o.Logger.Info("discord token created", "account", t.AccountID, "token", t.Prefix)
	writeJSON(w, 200, map[string]any{
		"token": token, "prefix": t.Prefix, "name": t.Name, "expires": t.Expires.UTC().Format(time.RFC3339),
		"user": userJSON{t.DiscordID, t.User},
	})
}

// signout is POST /discord/signout with the Discord-linked token: it is revoked, and the
// Discord-linked account is forgotten when nothing else needs it.
func (r *Relay) signout(w http.ResponseWriter, req *http.Request) {
	tok := bearer(req)
	if !strings.HasPrefix(tok, store.DiscordPrefix) {
		jsonError(w, 401, "missing Discord sign-in token")
		return
	}
	if err := r.st.RevokeDiscordToken(req.Context(), tok); err != nil {
		if errors.Is(err, store.ErrUnauthorized) {
			writeJSON(w, 200, map[string]any{"revoked": false})
			return
		}
		jsonError(w, 500, "internal error")
		return
	}
	writeJSON(w, 200, map[string]any{"revoked": true})
}

func page(w http.ResponseWriter, status int, title, msg string) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>codeshow</title><style>body{font:16px/1.5 system-ui,sans-serif;max-width:40em;margin:4em auto;padding:0 1em}</style><h1>%s</h1><p>%s</p>`,
		html.EscapeString(title), html.EscapeString(msg))
}
