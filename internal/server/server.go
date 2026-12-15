// Package server is the codeshow HTTP server: the ingest API the Neovim plugin pushes to
// (/api/v1/…, key auth) and the public, read-only viewer API (/live/…, /snapshots/…) plus the
// static viewer bundle.
package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/exclude"
	"github.com/lcommit/codeshow/internal/ratelimit"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// Version is set at build time (-ldflags "-X …/server.Version=…").
var Version = "dev"

// Options configure a Server.
type Options struct {
	Store     *store.Store
	Viewer    fs.FS  // the static viewer bundle (index.html at the root); nil = none
	PublicURL string // base URL for links (e.g. https://host:8451/); "" = derive from the request
	Rules     *exclude.Rules
	MaxFiles  int   // per manifest
	MaxBytes  int64 // total bytes per manifest
	Logger    *slog.Logger
	Mode      string // "single-user" or "hosted"
	// Limits are the effective quotas and rate limits (config.EffectiveLimits); zero values mean
	// unlimited / off.
	Limits config.Limits
	// Throwaway are the effective throwaway-session settings (config.EffectiveThrowaway).
	Throwaway config.Throwaway
	// Web is the hosted-mode web UI (sign-in, dashboard, admin, abuse); nil in single-user mode.
	// It is mounted for the paths listed in WebPaths.
	Web      http.Handler
	WebPaths []string
	// Site is served as /site.json for the viewer page (home, report and terms links).
	Site map[string]string
	// Discord settings (config.EffectiveDiscord); Discord mode is on when Discord.Enabled and a
	// relay handler is attached with SetDiscord.
	Discord config.Discord
}

// Server is the HTTP handler set.
type Server struct {
	o   Options
	hub *hub

	keyRL  *ratelimit.Limiter
	ipRL   *ratelimit.Limiter
	ips    *ratelimit.ClientIP
	tmpRL  *ratelimit.Limiter // per anonymous throwaway token
	liveRL *ratelimit.Limiter // live-layer messages per session (D193)

	anonMu sync.Mutex // serialises anonymous and Discord session creation (limit checks)

	// Discord mode: the relay (mounted at /discord/), and its hooks for session changes.
	relay      http.Handler
	relayHooks DiscordHooks

	mcMu  sync.Mutex
	mc    map[string]*snapshot.Manifest // parsed manifest cache (immutable by hash)
	mcKey []string
}

// New builds a server.
func New(o Options) *Server {
	if o.Rules == nil {
		o.Rules = exclude.Default()
	}
	if o.MaxFiles == 0 {
		o.MaxFiles = 20000
	}
	if o.MaxBytes == 0 {
		o.MaxBytes = 200 << 20
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Mode == "" {
		o.Mode = "single-user"
	}
	s := &Server{o: o, hub: newHub(o.Store), mc: map[string]*snapshot.Manifest{}}
	s.keyRL = ratelimit.New(o.Limits.KeyRate, int(o.Limits.KeyRate*10))
	s.ipRL = ratelimit.New(o.Limits.IPRate, int(o.Limits.IPRate*20))
	s.tmpRL = ratelimit.New(o.Throwaway.PushRate, int(o.Throwaway.PushRate*10))
	s.liveRL = ratelimit.New(LiveRate, LiveBurst)
	ips, err := ratelimit.NewClientIP(o.Limits.TrustedProxies)
	if err != nil {
		o.Logger.Warn("trusted_proxies ignored", "err", err)
		ips, _ = ratelimit.NewClientIP(nil)
	}
	s.ips = ips
	return s
}

// SetWeb attaches the hosted-mode web UI (call before Handler).
func (s *Server) SetWeb(h http.Handler, paths []string, site map[string]string) {
	s.o.Web, s.o.WebPaths, s.o.Site = h, paths, site
}

// ClientIPs is the client-address resolver (trusted proxies applied).
func (s *Server) ClientIPs() *ratelimit.ClientIP { return s.ips }

// ClientIP is the request's client address (X-Forwarded-For only from trusted proxies).
func (s *Server) ClientIP(r *http.Request) string { return s.ips.Of(r) }

// Hub notifications for the web UI (which changes sessions outside the ingest API).

// SessionChanged re-reads a session and wakes its viewers (after end/takedown/restore/delete).
func (s *Server) SessionChanged(ctx context.Context, id string) {
	if ss, err := s.o.Store.GetSession(ctx, id); err == nil {
		s.hub.publish(ss)
	} else {
		s.hub.gone(id)
	}
}

// Handler returns the full handler (ingest + public). With publicOnly, the ingest API is not
// routed at all: that handler is what may be exposed to the internet (tailscale funnel).
//
// In Discord mode the relay is mounted at /discord/ on both listeners, and (by default,
// [discord] public_only) the public listener serves NOTHING else but /healthz: the route
// allowlist is "/discord/ prefix + /healthz" (D127).
func (s *Server) Handler(publicOnly bool) http.Handler {
	mux := http.NewServeMux()
	if s.relay != nil {
		mux.Handle("/discord/", s.relay)
		mux.Handle("/discord", http.RedirectHandler("discord/", http.StatusMovedPermanently))
		if publicOnly && s.o.Discord.DiscordPublicOnly() {
			mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
			return s.logRequests(mux)
		}
	}
	push, read, tmp := store.ScopePushLive, store.ScopeReadPrivate, store.ScopeThrowaway
	if !publicOnly {
		mux.HandleFunc("GET /api/v1/whoami", s.auth(s.whoami, push, read))
		mux.HandleFunc("GET /api/v1/usage", s.auth(s.usage, push, read))
		mux.HandleFunc("POST /api/v1/sessions", s.auth(s.createSession, push))
		mux.HandleFunc("GET /api/v1/sessions", s.auth(s.listSessions, push, read))
		mux.HandleFunc("POST /api/v1/throwaway", s.createThrowaway)
		// A cs_tmp_ token (scope "throwaway") may use only these, and only on its own session.
		mux.HandleFunc("POST /api/v1/blobs/missing", s.auth(s.missingBlobs, push, tmp))
		mux.HandleFunc("POST /api/v1/blobs", s.auth(s.putBlobs, push, tmp))
		mux.HandleFunc("PUT /api/v1/sessions/{id}/manifest", s.auth(s.putManifest, push, tmp))
		mux.HandleFunc("PATCH /api/v1/sessions/{id}/manifest", s.auth(s.patchManifest, push, tmp))
		mux.HandleFunc("PUT /api/v1/sessions/{id}/cursor", s.auth(s.putCursor, push, tmp))
		mux.HandleFunc("POST /api/v1/sessions/{id}/editor", s.auth(s.editorPresence, push, tmp))
		mux.HandleFunc("POST /api/v1/sessions/{id}/end", s.auth(s.endSession, push, tmp))
		mux.HandleFunc("GET /api/v1/sessions/{id}/ws", s.authLive(s.editorWS, push, tmp))
		mux.HandleFunc("POST /api/v1/sessions/{id}/live", s.authLive(s.editorLive, push, tmp))
		mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.auth(s.deleteSession, push, tmp))
		mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { jsonError(w, 404, "no such API endpoint") })
		if s.o.Web != nil {
			for _, p := range s.o.WebPaths {
				mux.Handle(p, s.o.Web)
			}
		}
	} else {
		mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /site.json", s.siteJSON)
	mux.HandleFunc("GET /live/{id}/live.json", s.liveJSON)
	mux.HandleFunc("GET /live/{id}/events", s.liveEvents)
	mux.HandleFunc("GET /live/{id}/ws", s.liveWS)
	mux.HandleFunc("GET /live/{id}/buffers.json", s.buffersJSON)
	mux.HandleFunc("GET /snapshots/{hash}/manifest.json", s.snapshotManifest)
	mux.HandleFunc("GET /snapshots/{hash}/blobs/{sha}", s.snapshotBlob)
	mux.HandleFunc("/snapshots/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	mux.Handle("/", s.viewer())
	return s.logRequests(s.limitIPs(mux))
}

// limitIPs applies the per-client-IP rate limit to the API and the dynamic viewer reads
// (static viewer files and the web UI have their own limits or none).
func (s *Server) limitIPs(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/live/") || strings.HasPrefix(p, "/snapshots/") {
			if ok, retry := s.ipRL.Allow("ip:" + s.ClientIP(r)); !ok {
				tooMany(w, retry, "too many requests from your address")
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func tooMany(w http.ResponseWriter, retry time.Duration, msg string) {
	secs := int(retry.Seconds() + 0.999)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	jsonError(w, 429, fmt.Sprintf("%s; retry in %d s", msg, secs))
}

func (s *Server) siteJSON(w http.ResponseWriter, r *http.Request) {
	out := map[string]string{"mode": s.o.Mode, "version": Version, "server": "codeshow", "throwaway": "keyed"}
	if s.o.Throwaway.Anonymous {
		out["throwaway"] = "anonymous"
	}
	if s.relay != nil {
		out["discord"] = "on" // `:Codeshow discord` can sign in here (its relay is <server>/discord/)
	}
	for k, v := range s.o.Site {
		out[k] = v
	}
	w.Header().Set("Cache-Control", "no-cache")
	writeJSON(w, 200, out)
}

// Background runs periodic maintenance until ctx is done: ends sessions idle for longer than
// idle (0 = never; throwaway sessions have their own reaper, which deletes them) and trims the
// live-state cache.
func (s *Server) Background(ctx context.Context, idle time.Duration) {
	go s.Reaper(ctx)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	fast := time.NewTicker(2 * time.Second)
	defer fast.Stop()
	epoch := s.o.Store.Epoch(ctx)
	lastGC := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-fast.C:
			s.CheckEditors(ctx, time.Now())
			// The admin CLI (another process) changed moderation/ownership state: drop the
			// live-state cache so waiting viewers re-read from the database.
			if e := s.o.Store.Epoch(ctx); e != epoch {
				epoch = e
				s.hub.reset()
				if s.relayHooks != nil {
					s.relayHooks.SessionGone("") // Activity clients re-read their instance
				}
			}
			continue
		case <-t.C:
			s.hub.sweep(10 * time.Minute)
			if time.Since(lastGC) >= 10*time.Minute {
				lastGC = time.Now()
				if st, err := s.o.Store.GC(ctx, time.Hour); err != nil {
					s.o.Logger.Error("gc", "err", err)
				} else if st.Files > 0 || st.Ownerships > 0 {
					s.o.Logger.Info("gc", "ownerships", st.Ownerships, "files", st.Files, "bytes", st.Bytes, "expired", st.Expired)
				}
			}
			if idle > 0 {
				ids, err := s.o.Store.EndIdle(ctx, idle)
				if err != nil {
					s.o.Logger.Error("ending idle sessions", "err", err)
				}
				for _, id := range ids {
					if ss, err := s.o.Store.GetSession(ctx, id); err == nil {
						s.hub.publish(ss)
						s.o.Logger.Info("ended idle session", "session", id, "final", ss.Final)
					}
				}
			}
		}
	}
}

// ---- helpers -----------------------------------------------------------------------------------

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(c int) { w.status = c; w.ResponseWriter.WriteHeader(c) }
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// logRequests logs method, path (never the query string or headers: no key ever reaches a log),
// status and duration. Static viewer files are not logged.
func (s *Server) logRequests(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		h.ServeHTTP(sw, r)
		p := r.URL.Path
		if strings.HasPrefix(p, "/api/") || strings.HasPrefix(p, "/live/") || sw.status >= 400 {
			s.o.Logger.Info("http", "method", r.Method, "path", p, "status", sw.status, "ms", time.Since(start).Milliseconds())
		}
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func jsonError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func readJSON(r *http.Request, max int64, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, max))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// auth requires a valid key ("Authorization: Bearer <key>") carrying at least one of scopes,
// and applies the per-key rate limit.
func (s *Server) auth(next func(http.ResponseWriter, *http.Request, *store.Key), scopes ...string) http.HandlerFunc {
	return s.authRL(next, true, scopes...)
}

// authLive is auth for the live layer's endpoints: they have their own per-session limit
// (liveRL, D193), so they do not spend the key's (or throwaway token's) request budget; the
// HTTP fallback's batches would otherwise starve the streamer's saves.
func (s *Server) authLive(next func(http.ResponseWriter, *http.Request, *store.Key), scopes ...string) http.HandlerFunc {
	return s.authRL(next, false, scopes...)
}

func (s *Server) authRL(next func(http.ResponseWriter, *http.Request, *store.Key), limit bool, scopes ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h := r.Header.Get("Authorization")
		token, ok := strings.CutPrefix(h, "Bearer ")
		if !ok || token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="codeshow"`)
			jsonError(w, 401, "missing key (Authorization: Bearer cs_live_…)")
			return
		}
		token = strings.TrimSpace(token)
		if strings.HasPrefix(token, store.TempPrefix) {
			s.authTemp(w, r, token, next, limit, scopes)
			return
		}
		k, err := s.o.Store.Authenticate(r.Context(), token)
		if err != nil {
			if !errors.Is(err, store.ErrUnauthorized) {
				s.o.Logger.Error("auth", "err", err)
				jsonError(w, 500, "internal error")
				return
			}
			msg := "key is invalid, revoked or expired"
			switch {
			case errors.Is(err, store.ErrKeyRevoked):
				msg = "key has been revoked"
			case errors.Is(err, store.ErrKeyExpired):
				msg = "key has expired"
			case errors.Is(err, store.ErrAccountSuspended):
				msg = "account is suspended"
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="codeshow", error="invalid_token"`)
			jsonError(w, 401, msg)
			return
		}
		allowed := false
		for _, sc := range scopes {
			allowed = allowed || k.HasScope(sc)
		}
		if !allowed {
			jsonError(w, 403, "key lacks the "+strings.Join(scopes, " or ")+" scope")
			return
		}
		if limit {
			if ok, retry := s.keyRL.Allow(fmt.Sprintf("key:%d", k.ID)); !ok {
				tooMany(w, retry, "rate limit for this key")
				return
			}
		}
		next(w, r, k)
	}
}

// sessionGone reports whether k is a throwaway token whose session was deleted meanwhile (a
// push racing a stop or the reaper: the anonymous account vanished under it).
func (s *Server) sessionGone(ctx context.Context, k *store.Key) bool {
	if k.SessionID == "" {
		return false
	}
	_, err := s.o.Store.GetSession(ctx, k.SessionID)
	return errors.Is(err, store.ErrNotFound)
}

// authTemp authenticates an anonymous throwaway token: it may only use the endpoints that
// allow the throwaway scope, only on its own session (ownSession), at the anonymous push rate.
func (s *Server) authTemp(w http.ResponseWriter, r *http.Request, token string, next func(http.ResponseWriter, *http.Request, *store.Key), limit bool, scopes []string) {
	k, err := s.o.Store.AuthenticateTemp(r.Context(), token)
	if err != nil {
		if errors.Is(err, store.ErrThrowawayEnded) || errors.Is(err, store.ErrUnauthorized) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="codeshow", error="invalid_token"`)
			jsonError(w, 401, "this throwaway session has ended")
			return
		}
		s.o.Logger.Error("auth", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	allowed := false
	for _, sc := range scopes {
		allowed = allowed || sc == store.ScopeThrowaway
	}
	if !allowed {
		jsonError(w, 403, "a throwaway token can only push to its own session")
		return
	}
	if limit {
		if ok, retry := s.tmpRL.Allow("tmp:" + k.SessionID); !ok {
			tooMany(w, retry, "rate limit for this throwaway session")
			return
		}
	}
	next(w, r, k)
}

// accountLimits are the effective limits for one account (server limits + overrides).
type accountLimits struct {
	Storage      int64 `json:"storage"`       // 0 = unlimited
	LiveSessions int   `json:"live_sessions"` // 0 = unlimited
	MaxFiles     int   `json:"max_files"`
	MaxBytes     int64 `json:"max_bytes"`
	MaxFileSize  int64 `json:"max_file_size"`
	anonymous    bool
}

func (s *Server) limitsFor(ctx context.Context, accountID int64) accountLimits {
	l := accountLimits{Storage: s.o.Limits.StoragePerAccount, LiveSessions: s.o.Limits.LiveSessions,
		MaxFiles: s.o.MaxFiles, MaxBytes: s.o.MaxBytes, MaxFileSize: s.o.Rules.MaxFileSize}
	if a, err := s.o.Store.GetAccount(ctx, accountID); err == nil && (a.Role == store.RoleAnon || a.Role == store.RoleDiscord) {
		// An anonymous or Discord throwaway session: the tight anonymous caps. Its storage allows for
		// a few superseded versions of saved files (the reaper drops those after a while).
		t := s.o.Throwaway
		l = accountLimits{Storage: 4 * t.MaxBytes, MaxFiles: t.MaxFiles, MaxBytes: t.MaxBytes, MaxFileSize: t.MaxFileSize, anonymous: true}
		if l.MaxFiles == 0 {
			l.MaxFiles = s.o.MaxFiles
		}
		if l.MaxBytes == 0 {
			l.MaxBytes = s.o.MaxBytes
		}
		if l.MaxFileSize == 0 || l.MaxFileSize > s.o.Rules.MaxFileSize {
			l.MaxFileSize = s.o.Rules.MaxFileSize
		}
	} else if err == nil {
		q := a.Quota
		if q.Storage != 0 {
			l.Storage = max(q.Storage, 0)
		}
		if q.LiveSessions != 0 {
			l.LiveSessions = max(q.LiveSessions, 0)
		}
		if q.MaxFiles > 0 {
			l.MaxFiles = q.MaxFiles
		}
		if q.MaxBytes > 0 {
			l.MaxBytes = q.MaxBytes
		}
	}
	return l
}

func (s *Server) baseURL(r *http.Request) string {
	if s.o.PublicURL != "" {
		return strings.TrimSuffix(s.o.PublicURL, "/") + "/"
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	return scheme + "://" + r.Host + "/"
}

// LiveLink and FrozenLink are the viewer URLs (the fragment never reaches a server).
func LiveLink(base, session string) string { return base + "#live=" + session }
func FrozenLink(base, hash string) string  { return base + "#s=" + hash }

// ownSession loads a session that belongs to the key's account (404 otherwise, so other
// accounts' session ids are not even confirmed to exist). A throwaway token owns exactly one.
func (s *Server) ownSession(w http.ResponseWriter, r *http.Request, k *store.Key) *store.Session {
	if k.SessionID != "" && r.PathValue("id") != k.SessionID {
		jsonError(w, 404, "no such session")
		return nil
	}
	ss, err := s.o.Store.GetSession(r.Context(), r.PathValue("id"))
	if err != nil || ss.AccountID != k.AccountID {
		jsonError(w, 404, "no such session")
		return nil
	}
	if ss.TakenDown != "" {
		jsonError(w, 451, "this session was taken down by the server operator")
		return nil
	}
	return ss
}

func (s *Server) manifestOf(ctx context.Context, hash string) (*snapshot.Manifest, []byte, error) {
	b, _, err := s.o.Store.Manifest(ctx, hash)
	if err != nil {
		return nil, nil, err
	}
	s.mcMu.Lock()
	m, ok := s.mc[hash]
	s.mcMu.Unlock()
	if ok {
		return m, b, nil
	}
	m, err = snapshot.Decode(b, hash)
	if err != nil {
		return nil, nil, err
	}
	s.mcMu.Lock()
	s.mc[hash] = m
	s.mcKey = append(s.mcKey, hash)
	if len(s.mcKey) > 64 {
		delete(s.mc, s.mcKey[0])
		s.mcKey = s.mcKey[1:]
	}
	s.mcMu.Unlock()
	return m, b, nil
}

// ---- ingest API --------------------------------------------------------------------------------

func (s *Server) whoami(w http.ResponseWriter, r *http.Request, k *store.Key) {
	writeJSON(w, 200, map[string]any{
		"server":  "codeshow",
		"version": Version,
		"mode":    s.o.Mode,
		"key":     map[string]any{"prefix": k.Prefix, "name": k.Name, "scopes": k.Scopes},
		"limits":  s.limitsFor(r.Context(), k.AccountID),
		"base":    s.baseURL(r),
	})
}

func (s *Server) usage(w http.ResponseWriter, r *http.Request, k *store.Key) {
	a, err := s.o.Store.GetAccount(r.Context(), k.AccountID)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	writeJSON(w, 200, map[string]any{
		"account":       map[string]any{"name": a.Name, "role": a.Role},
		"storage":       a.Storage,
		"live_sessions": a.LiveSessions,
		"sessions":      a.Sessions,
		"keys":          a.Keys,
		"limits":        s.limitsFor(r.Context(), k.AccountID),
	})
}

func (s *Server) createSession(w http.ResponseWriter, r *http.Request, k *store.Key) {
	var req struct {
		Title     string `json:"title"`
		Throwaway bool   `json:"throwaway"`
	}
	if err := readJSON(r, 64<<10, &req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	title := cleanTitle(req.Title)
	if lim := s.limitsFor(r.Context(), k.AccountID); lim.LiveSessions > 0 {
		n, err := s.o.Store.CountLiveSessions(r.Context(), k.AccountID)
		if err != nil {
			jsonError(w, 500, "internal error")
			return
		}
		if n >= lim.LiveSessions {
			jsonError(w, 409, fmt.Sprintf("too many live sessions (%d of %d); end one first (:Codeshow stop, or the dashboard)", n, lim.LiveSessions))
			return
		}
	}
	ss, err := s.o.Store.CreateSessionOpts(r.Context(), k.AccountID, title, req.Throwaway)
	if err != nil {
		s.o.Logger.Error("create session", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	if !req.Throwaway && k.ID != 0 {
		if err := s.o.Store.SetSessionKey(r.Context(), ss.ID, k.ID); err != nil {
			s.o.Logger.Error("record session key", "err", err)
		}
	}
	s.hub.publish(ss)
	base := s.baseURL(r)
	s.o.Logger.Info("session started", "session", ss.ID, "key", k.Prefix, "throwaway", req.Throwaway)
	out := map[string]any{"id": ss.ID, "link": LiveLink(base, ss.ID), "seq": ss.Seq}
	if req.Throwaway {
		out["throwaway"] = true
		out["idle_timeout"] = int64(s.o.Throwaway.IdleTimeout.Seconds())
		out["max_duration"] = int64(s.o.Throwaway.MaxDuration.Seconds())
	}
	writeJSON(w, 201, out)
}

func (s *Server) listSessions(w http.ResponseWriter, r *http.Request, k *store.Key) {
	list, err := s.o.Store.ListSessions(r.Context(), k.AccountID)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	keys, err := s.o.Store.SessionKeys(r.Context(), k.AccountID)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	base := s.baseURL(r)
	out := []map[string]any{}
	for _, ss := range list {
		e := map[string]any{"id": ss.ID, "title": ss.Title, "started": snapshot.FormatTime(ss.Started), "ended": ss.Ended != nil, "link": LiveLink(base, ss.ID)}
		// The key that created it (D215): its name and prefix, never the key.
		if sk, ok := keys[ss.ID]; ok && !ss.Throwaway {
			e["key_name"] = sk.Name
			e["key_prefix"] = sk.Prefix
		}
		if ss.Final != "" {
			e["final"] = ss.Final
			e["frozen_link"] = FrozenLink(base, ss.Final)
		}
		if ss.Throwaway {
			e["throwaway"] = true
		}
		out = append(out, e)
	}
	writeJSON(w, 200, map[string]any{"sessions": out})
}

func (s *Server) missingBlobs(w http.ResponseWriter, r *http.Request, k *store.Key) {
	var req struct {
		Hashes []string `json:"hashes"`
	}
	if err := readJSON(r, 8<<20, &req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	if len(req.Hashes) > 100000 {
		jsonError(w, 413, "too many hashes")
		return
	}
	missing, err := s.o.Store.MissingBlobs(r.Context(), k.AccountID, req.Hashes)
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"missing": missing})
}

// MaxBlobBatch is the largest POST /api/v1/blobs body.
const MaxBlobBatch = 32 << 20

type rejected struct {
	SHA256 string `json:"sha256,omitempty"`
	Path   string `json:"path,omitempty"`
	Reason string `json:"reason"`
}

// putBlobs accepts a batch of blobs as frames: "<sha256 hex> <size>\n<size bytes>" repeated.
// Every blob is hash-checked and content-checked (size, binary, private keys) before storing.
func (s *Server) putBlobs(w http.ResponseWriter, r *http.Request, k *store.Key) {
	lim := s.limitsFor(r.Context(), k.AccountID)
	var used, anonUsed int64
	if lim.Storage > 0 {
		var err error
		if used, err = s.o.Store.AccountStorage(r.Context(), k.AccountID); err != nil {
			jsonError(w, 500, "internal error")
			return
		}
	}
	anonCap := lim.anonymous && s.o.Throwaway.MaxTotalBytes > 0
	if anonCap {
		var err error
		if anonUsed, err = s.o.Store.AnonBytes(r.Context()); err != nil {
			jsonError(w, 500, "internal error")
			return
		}
	}
	br := bufio.NewReader(io.LimitReader(r.Body, MaxBlobBatch+1))
	var stored int
	var rej []rejected
	var total int64
	for {
		line, err := br.ReadString('\n')
		if err == io.EOF && line == "" {
			break
		}
		if err != nil {
			jsonError(w, 400, "bad frame header")
			return
		}
		sha, sizeStr, ok := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
		size, perr := strconv.ParseInt(sizeStr, 10, 64)
		if !ok || !snapshot.IsHash(sha) || perr != nil || size < 0 {
			jsonError(w, 400, "bad frame header (want \"<sha256> <size>\\n\")")
			return
		}
		total += size
		if size > lim.MaxFileSize || total > MaxBlobBatch {
			// Too large: reject without buffering it. The rest of the stream is unusable.
			rej = append(rej, rejected{SHA256: sha, Reason: fmt.Sprintf("larger than %d bytes", lim.MaxFileSize)})
			writeJSON(w, 422, map[string]any{"error": "blob rejected", "stored": stored, "rejected": rej})
			return
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(br, data); err != nil {
			jsonError(w, 400, "truncated blob")
			return
		}
		if snapshot.Hash(data) != sha {
			rej = append(rej, rejected{SHA256: sha, Reason: "content does not match its hash"})
			continue
		}
		if reason := s.o.Rules.Content(data); reason != "" {
			rej = append(rej, rejected{SHA256: sha, Reason: string(reason)})
			continue
		}
		if lim.Storage > 0 || anonCap {
			if has, _ := s.o.Store.AccountHasBlob(r.Context(), k.AccountID, sha); !has {
				if lim.Storage > 0 && used+size > lim.Storage {
					msg := fmt.Sprintf("storage quota exceeded (%d of %d bytes used); delete old sessions in the dashboard", used, lim.Storage)
					if lim.anonymous {
						msg = fmt.Sprintf("this throwaway session's storage is full (%d of %d bytes)", used, lim.Storage)
					}
					writeJSON(w, 413, map[string]any{"error": msg, "stored": stored})
					return
				}
				if anonCap && anonUsed+size > s.o.Throwaway.MaxTotalBytes {
					writeJSON(w, 413, map[string]any{"error": "this server's space for throwaway sessions is full; try again later", "stored": stored})
					return
				}
				used += size
				anonUsed += size
			}
		}
		if err := s.o.Store.PutBlob(r.Context(), k.AccountID, sha, data); err != nil {
			if s.sessionGone(r.Context(), k) {
				jsonError(w, 401, "this throwaway session has ended")
				return
			}
			s.o.Logger.Error("put blob", "err", err)
			jsonError(w, 500, "internal error")
			return
		}
		stored++
	}
	if len(rej) > 0 {
		writeJSON(w, 422, map[string]any{"error": "some blobs were rejected", "stored": stored, "rejected": rej})
		return
	}
	writeJSON(w, 200, map[string]any{"stored": stored})
}

type manifestReq struct {
	Files    []snapshot.File `json:"files"`
	Excluded []string        `json:"excluded,omitempty"`
}

type patchReq struct {
	Base     string          `json:"base"`
	Set      []snapshot.File `json:"set"`
	Delete   []string        `json:"delete"`
	Excluded []string        `json:"excluded,omitempty"`
}

// checkFiles applies the server-side exclusion rules and limits to a file list.
func (s *Server) checkFiles(files []snapshot.File, lim accountLimits) (int, map[string]any) {
	if lim.MaxFileSize == 0 {
		lim.MaxFileSize = s.o.Rules.MaxFileSize
	}
	if len(files) > lim.MaxFiles {
		return 413, map[string]any{"error": fmt.Sprintf("too many files (%d > %d)", len(files), lim.MaxFiles)}
	}
	var rej []rejected
	var total int64
	for _, f := range files {
		if !snapshot.ValidPath(f.Path) {
			rej = append(rej, rejected{Path: f.Path, Reason: "invalid path"})
			continue
		}
		if reason := s.o.Rules.Path(f.Path); reason != "" {
			rej = append(rej, rejected{Path: f.Path, Reason: "excluded: " + string(reason)})
		}
		if f.Size > lim.MaxFileSize {
			rej = append(rej, rejected{Path: f.Path, Reason: "too large"})
		}
		total += f.Size
	}
	if len(rej) > 0 {
		return 422, map[string]any{"error": "manifest contains excluded or invalid files", "rejected": rej}
	}
	if total > lim.MaxBytes {
		return 413, map[string]any{"error": fmt.Sprintf("project too large (%d > %d bytes)", total, lim.MaxBytes)}
	}
	return 0, nil
}

func cleanExcluded(ex []string) []string {
	if ex == nil {
		return nil
	}
	out := make([]string, 0, len(ex))
	for _, p := range ex {
		if len(out) >= 2000 {
			break
		}
		if p = snapshot.CleanText(p); p != "" && len(p) <= 1024 {
			out = append(out, p)
		}
	}
	return out
}

func (s *Server) storeManifest(w http.ResponseWriter, r *http.Request, ss *store.Session, files []snapshot.File, excluded []string) {
	if code, body := s.checkFiles(files, s.limitsFor(r.Context(), ss.AccountID)); code != 0 {
		writeJSON(w, code, body)
		return
	}
	m := &snapshot.Manifest{Version: snapshot.Version, Title: ss.Title, Started: snapshot.FormatTime(ss.Started), Files: files}
	b, hash, err := m.Encode()
	if err != nil {
		jsonError(w, 422, "invalid manifest: "+err.Error())
		return
	}
	upd, err := s.o.Store.SetManifest(r.Context(), ss.ID, b, hash, m, cleanExcluded(excluded))
	switch {
	case errors.Is(err, store.ErrNotFound): // deleted meanwhile (throwaway reaper, operator)
		jsonError(w, 404, "no such session")
		return
	case errors.Is(err, store.ErrEnded):
		jsonError(w, 409, "session has ended")
		return
	case errors.Is(err, store.ErrTakenDown):
		jsonError(w, 451, "this session was taken down by the server operator")
		return
	case errors.Is(err, store.ErrSizeMismatch):
		jsonError(w, 422, err.Error())
		return
	case errors.Is(err, store.ErrMissingBlob):
		missing := []string{}
		for _, f := range files {
			if ok, _ := s.o.Store.AccountHasBlob(r.Context(), ss.AccountID, f.SHA256); !ok {
				missing = append(missing, f.SHA256)
			}
		}
		writeJSON(w, 409, map[string]any{"error": "missing blobs", "missing": missing})
		return
	case err != nil:
		if _, gerr := s.o.Store.GetSession(r.Context(), ss.ID); errors.Is(gerr, store.ErrNotFound) {
			jsonError(w, 404, "no such session")
			return
		}
		s.o.Logger.Error("set manifest", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	s.hub.publish(upd)
	s.hub.liveFiles(ss.ID, files)
	writeJSON(w, 200, map[string]any{"manifest": hash, "seq": upd.Seq, "files": len(files)})
}

func (s *Server) putManifest(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	var req manifestReq
	if err := readJSON(r, 16<<20, &req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	if req.Files == nil {
		req.Files = []snapshot.File{}
	}
	s.storeManifest(w, r, ss, req.Files, req.Excluded)
}

// patchManifest applies {set, delete} to the current manifest. If base is not the current
// manifest hash the client is out of sync and must send the whole list (409 + current hash).
func (s *Server) patchManifest(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	var req patchReq
	if err := readJSON(r, 16<<20, &req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	if ss.Manifest == "" || req.Base != ss.Manifest {
		writeJSON(w, 409, map[string]any{"error": "base mismatch", "manifest": ss.Manifest})
		return
	}
	cur, _, err := s.manifestOf(r.Context(), ss.Manifest)
	if err != nil {
		writeJSON(w, 409, map[string]any{"error": "base mismatch", "manifest": ""})
		return
	}
	files := make(map[string]snapshot.File, len(cur.Files))
	for _, f := range cur.Files {
		files[f.Path] = f
	}
	for _, p := range req.Delete {
		delete(files, p)
	}
	for _, f := range req.Set {
		files[f.Path] = f
	}
	list := make([]snapshot.File, 0, len(files))
	for _, f := range files {
		list = append(list, f)
	}
	s.storeManifest(w, r, ss, list, req.Excluded)
}

func (s *Server) putCursor(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	var c store.Cursor
	if err := readJSON(r, 8<<10, &c); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	var cp *store.Cursor
	switch {
	case c.File != "" && (!snapshot.ValidPath(c.File) || s.o.Rules.Path(c.File) != ""):
		cp = &store.Cursor{Private: true} // never reveal the name of an excluded/invalid file
	case c.File != "":
		c.Private = false
		cp = &c
	case c.Private:
		cp = &store.Cursor{Private: true} // a file that isn't shared: no name, no position
	}
	upd, err := s.o.Store.SetCursor(r.Context(), ss.ID, cp)
	if errors.Is(err, store.ErrNotFound) {
		jsonError(w, 404, "no such session")
		return
	}
	if errors.Is(err, store.ErrEnded) {
		jsonError(w, 409, "session has ended")
		return
	}
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	s.hub.clearLiveCursor(ss.ID)
	s.hub.publish(upd)
	writeJSON(w, 200, map[string]any{"seq": upd.Seq})
}

// editorPresence is the editor's heartbeat (every 20 s while Neovim runs: {"id", "open": true})
// and its goodbye on quitting ({"open": false}). Viewers see "the streamer's editor is closed"
// once no editor of the session is connected (D173). Several editors (two Neovims in one
// project) may share a session: it is closed only when all of them are.
func (s *Server) editorPresence(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	var req struct {
		ID   string `json:"id"`
		Open bool   `json:"open"`
	}
	if err := readJSON(r, 4<<10, &req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	if !validEditorID(req.ID) {
		jsonError(w, 400, "bad request: id must be 8-64 characters a-z, 0-9 or -")
		return
	}
	if ss.Ended != nil {
		jsonError(w, 409, "session has ended")
		return
	}
	seq := ss.Seq
	if s.hub.heartbeat(ss.ID, req.ID, req.Open, time.Now()) {
		upd, err := s.o.Store.EditorChanged(r.Context(), ss.ID, !req.Open)
		switch {
		case errors.Is(err, store.ErrNotFound):
			jsonError(w, 404, "no such session")
			return
		case errors.Is(err, store.ErrEnded):
			jsonError(w, 409, "session has ended")
			return
		case err != nil:
			jsonError(w, 500, "internal error")
			return
		}
		s.hub.publish(upd)
		seq = upd.Seq
	}
	writeJSON(w, 200, map[string]any{"seq": seq})
}

func validEditorID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// CheckEditors marks sessions whose editors went silent (no heartbeat for EditorTimeout) as
// closed and wakes their viewers. Background runs it every 2 s.
func (s *Server) CheckEditors(ctx context.Context, now time.Time) {
	for _, id := range s.hub.expireEditors(now) {
		upd, err := s.o.Store.EditorChanged(ctx, id, true)
		if err != nil {
			s.hub.dropEditors(id)
			continue
		}
		s.hub.publish(upd)
	}
}

func (s *Server) endSession(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	if ss.Throwaway { // never frozen: ending it deletes it
		if err := s.DeleteThrowaway(r.Context(), ss.ID, "ended"); err != nil {
			s.deleteFailed(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"deleted": ss.ID, "throwaway": true})
		return
	}
	upd, err := s.EndSession(r.Context(), ss.ID)
	if err != nil {
		s.o.Logger.Error("end session", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	writeJSON(w, 200, map[string]any{"final": upd.Final, "link": FrozenLink(s.baseURL(r), upd.Final)})
}

// deleteSession removes one of the key's own sessions with its live and frozen snapshots (used
// by "codeshow setup" to clean up its test push; the dashboard has the same action).
func (s *Server) deleteSession(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	if ss.Throwaway {
		if err := s.DeleteThrowaway(r.Context(), ss.ID, "stopped"); err != nil {
			s.deleteFailed(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"deleted": ss.ID})
		return
	}
	if err := s.o.Store.DeleteSession(r.Context(), k.AccountID, ss.ID); err != nil {
		s.o.Logger.Error("delete session", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	s.SessionChanged(r.Context(), ss.ID)
	s.o.Logger.Info("session deleted", "session", ss.ID)
	writeJSON(w, 200, map[string]any{"deleted": ss.ID})
}

func (s *Server) deleteFailed(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) { // a concurrent stop or the reaper got there first
		jsonError(w, 404, "no such session")
		return
	}
	s.o.Logger.Error("delete session", "err", err)
	jsonError(w, 500, "internal error")
}

// EndSession freezes a session and notifies viewers. A throwaway session is deleted instead;
// the returned copy then has Deleted set.
func (s *Server) EndSession(ctx context.Context, id string) (*store.Session, error) {
	if ss, err := s.o.Store.GetSession(ctx, id); err == nil && ss.Throwaway {
		if err := s.DeleteThrowaway(ctx, id, "ended"); err != nil {
			return nil, err
		}
		ss.Deleted = true
		return ss, nil
	}
	upd, err := s.o.Store.EndSession(ctx, id)
	if err != nil {
		return nil, err
	}
	s.hub.publish(upd)
	s.o.Logger.Info("session ended", "session", id, "final", upd.Final)
	return upd, nil
}

// ---- public read API ---------------------------------------------------------------------------

func publicHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*") // public-by-link data; lets a Pages-hosted viewer read it
	h.Set("X-Content-Type-Options", "nosniff")
}

func validSessionID(id string) bool {
	if len(id) < 16 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return false
		}
	}
	return true
}

// liveJSON serves the session state. With ?after=<seq>&wait=<s> it long-polls: it answers as
// soon as seq > after, or after wait seconds (max 30) with the unchanged state.
func (s *Server) liveJSON(w http.ResponseWriter, r *http.Request) {
	s.serveLiveJSON(w, r, false)
}

// serveLiveJSON is live.json; viaRelay: the relay checked that the caller may see this session
// (a Discord session is readable only that way: everywhere else it answers 404, like an id that
// never existed).
func (s *Server) serveLiveJSON(w http.ResponseWriter, r *http.Request, viaRelay bool) {
	publicHeaders(w)
	id := r.PathValue("id")
	if !validSessionID(id) {
		jsonError(w, 404, "no such session")
		return
	}
	st, ch, err := s.hub.get(r.Context(), id)
	if err != nil || (st.discord && !viaRelay) {
		jsonError(w, 404, "no such session")
		return
	}
	if st.takenDown {
		jsonError(w, 451, "this session was taken down by the server operator")
		return
	}
	after, aerr := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	wait, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	lafter := liveAfter(r) // -1: the viewer does not follow the live layer (an older viewer)
	fresh := func(st LiveState) bool { return st.Seq > after || st.Ended || (lafter >= 0 && liveSeq(st) != lafter) }
	if aerr == nil && wait > 0 && !fresh(st) {
		if wait > 30 {
			wait = 30
		}
		if !s.hub.watch(id, s.viewerCap(st)) {
			tooMany(w, 10*time.Second, "too many viewers on this live session")
			return
		}
		defer s.hub.unwatch(id)
		timer := time.NewTimer(time.Duration(wait) * time.Second)
		defer timer.Stop()
	loop:
		for !fresh(st) {
			select {
			case <-ch:
				st, ch, err = s.hub.wake(r.Context(), id)
				if err != nil {
					jsonError(w, 404, "no such session")
					return
				}
				if st.takenDown {
					jsonError(w, 451, "this session was taken down by the server operator")
					return
				}
				if st.Seq <= after && !st.Ended && fresh(st) {
					// Only the live layer moved (typing, the cursor): gather a little more before
					// answering, so a long-poll viewer is not asked back for every keystroke.
					coalesce(r.Context(), liveCoalesce)
					if st2, ch2, err := s.hub.wake(r.Context(), id); err == nil && !st2.takenDown {
						st, ch = st2, ch2
					}
				}
			case <-timer.C:
				break loop
			case <-r.Context().Done():
				return
			}
		}
	}
	writeJSON(w, 200, st)
}

// liveEvents is the same state as server-sent events ("event: state").
func (s *Server) liveEvents(w http.ResponseWriter, r *http.Request) {
	s.serveLiveEvents(w, r, false)
}

func (s *Server) serveLiveEvents(w http.ResponseWriter, r *http.Request, viaRelay bool) {
	publicHeaders(w)
	id := r.PathValue("id")
	fl, ok := w.(http.Flusher)
	if !validSessionID(id) || !ok {
		jsonError(w, 404, "no such session")
		return
	}
	st, ch, err := s.hub.get(r.Context(), id)
	if err != nil || (st.discord && !viaRelay) {
		jsonError(w, 404, "no such session")
		return
	}
	if st.takenDown {
		jsonError(w, 451, "this session was taken down by the server operator")
		return
	}
	if !s.hub.watch(id, s.viewerCap(st)) {
		tooMany(w, 10*time.Second, "too many viewers on this live session")
		return
	}
	defer s.hub.unwatch(id)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	var last, lastLive int64 = -1, -1
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		if st.Seq != last || liveSeq(st) != lastLive {
			if st.Seq == last {
				coalesce(r.Context(), liveCoalesce) // only the live layer moved: gather a little more
				if st2, ch2, err := s.hub.wake(r.Context(), id); err == nil && !st2.takenDown {
					st, ch = st2, ch2
				}
			}
			b, _ := json.Marshal(st)
			fmt.Fprintf(w, "id: %d\nevent: state\ndata: %s\n\n", st.Seq, b)
			fl.Flush()
			last, lastLive = st.Seq, liveSeq(st)
			if st.Ended {
				return
			}
		}
		select {
		case <-ch:
		case <-ping.C:
			io.WriteString(w, ": ping\n\n")
			fl.Flush()
		case <-r.Context().Done():
			return
		}
		if st, ch, err = s.hub.wake(r.Context(), id); err != nil || st.takenDown {
			return
		}
	}
}

// viewerCap is the number of concurrent waiting viewers a session may have.
func (s *Server) viewerCap(st LiveState) int {
	if st.anonymous {
		return s.o.Throwaway.MaxViewers
	}
	return s.o.Limits.ViewersPerSession
}

func immutableHeaders(w http.ResponseWriter, contentType string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", "public, max-age=31536000, immutable")
	// Blobs are user content served from the viewer's origin: never let a browser render them.
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Content-Disposition", "attachment")
}

func (s *Server) snapshotManifest(w http.ResponseWriter, r *http.Request) {
	s.serveSnapshotManifest(w, r, false)
}

func (s *Server) serveSnapshotManifest(w http.ResponseWriter, r *http.Request, viaRelay bool) {
	publicHeaders(w)
	hash := r.PathValue("hash")
	if !snapshot.IsHash(hash) {
		http.NotFound(w, r)
		return
	}
	if _, discord := s.o.Store.ManifestSession(r.Context(), hash); discord && !viaRelay {
		http.NotFound(w, r)
		return
	}
	b, _, err := s.o.Store.Manifest(r.Context(), hash)
	if errors.Is(err, store.ErrTakenDown) {
		http.Error(w, "taken down by the server operator", 451)
		return
	}
	if err != nil {
		http.NotFound(w, r)
		return
	}
	// The bytes never change, but a takedown or a deletion must reach browsers that viewed the
	// snapshot before: manifests are revalidated on every load (a cheap 304 via the ETag).
	// Blobs stay immutable; the viewer only reaches them through a manifest.
	immutableHeaders(w, "application/json")
	etag := `"` + hash + `"`
	w.Header().Set("Cache-Control", "no-cache")
	if s.o.Store.ManifestThrowaway(r.Context(), hash) {
		// Gone when the stream ends: no browser or proxy may keep a copy.
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
		w.Write(b)
		return
	}
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Write(b)
}

// snapshotBlob serves a blob only through a manifest that lists it, so knowing a hash alone
// does not let anyone read content from another snapshot or account.
func (s *Server) snapshotBlob(w http.ResponseWriter, r *http.Request) {
	s.serveSnapshotBlob(w, r, false)
}

func (s *Server) serveSnapshotBlob(w http.ResponseWriter, r *http.Request, viaRelay bool) {
	publicHeaders(w)
	hash, sha := r.PathValue("hash"), r.PathValue("sha")
	if !snapshot.IsHash(hash) || !snapshot.IsHash(sha) {
		http.NotFound(w, r)
		return
	}
	if _, discord := s.o.Store.ManifestSession(r.Context(), hash); discord && !viaRelay {
		http.NotFound(w, r)
		return
	}
	m, _, err := s.manifestOf(r.Context(), hash)
	if errors.Is(err, store.ErrTakenDown) {
		http.Error(w, "taken down by the server operator", 451)
		return
	}
	if err != nil || !m.HasBlob(sha) {
		http.NotFound(w, r)
		return
	}
	b, err := s.o.Store.ReadBlob(sha)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	immutableHeaders(w, "application/octet-stream")
	if s.o.Store.ManifestThrowaway(r.Context(), hash) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Pragma", "no-cache")
	}
	w.Write(b)
}

// ViewerCSP is the Content-Security-Policy of the viewer bundle (index.html carries the same
// policy in a <meta> tag, so static hosts such as GitHub Pages get it too). Scripts come only
// from the bundle; every fetch goes to this origin. Inline styles are allowed because CodeMirror
// injects its base theme at run time; the viewer never builds HTML from streamer data.
const ViewerCSP = "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; " +
	"img-src 'self' data:; font-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'none'"

// hashedAsset matches the bundle's content-hashed file names (app-<hash>.js, chunks/…), which
// never change content and can be cached for good.
var hashedAsset = regexp.MustCompile(`^/(chunks/)?[A-Za-z0-9_.]+-[A-Za-z0-9]{8,}\.(js|css)$`)

// viewer serves the static bundle. No directory listings; index.html is never cached long.
func (s *Server) viewer() http.Handler {
	if s.o.Viewer == nil {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			io.WriteString(w, `<!doctype html><title>codeshow</title><p>codeshow server is running, but no viewer bundle is configured (--viewer-dir).</p>`)
		})
	}
	files := http.FileServerFS(s.o.Viewer)
	gz := &gzipCache{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "method not allowed", 405)
			return
		}
		p := path.Clean("/" + r.URL.Path)
		if p == "/discord" || strings.HasPrefix(p, "/discord/") {
			// The bundle's discord/ folder is the Activity: only the relay serves it (Discord mode).
			http.NotFound(w, r)
			return
		}
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", ViewerCSP)
		if p == "/" || p == "/index.html" {
			h.Set("Cache-Control", "no-cache")
		} else {
			fi, err := fs.Stat(s.o.Viewer, strings.TrimPrefix(p, "/"))
			if err != nil || fi.IsDir() {
				http.NotFound(w, r)
				return
			}
			if hashedAsset.MatchString(p) {
				h.Set("Cache-Control", "public, max-age=31536000, immutable")
			} else {
				h.Set("Cache-Control", "public, max-age=3600")
			}
		}
		if p == "/index.html" {
			r.URL.Path = "/" // FileServer redirects /index.html to ./
		}
		if gz.serve(w, r, s.o.Viewer, p) {
			return
		}
		files.ServeHTTP(w, r)
	})
}

// gzipCache compresses text files of the viewer bundle once and keeps them in memory (the bundle
// is a few hundred KB compressed). A file that changes on disk (--viewer-dir rebuilt while the
// server runs) is recompressed: entries are keyed by path, size and modification time.
type gzipCache struct {
	mu sync.Mutex
	m  map[string]gzEntry
}

type gzEntry struct {
	size    int64
	modTime time.Time
	data    []byte
}

var compressible = map[string]string{
	".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".css": "text/css; charset=utf-8",
	".json": "application/json", ".svg": "image/svg+xml", ".txt": "text/plain; charset=utf-8",
}

// serve writes the gzipped file and returns true, or returns false to let the caller serve it
// plainly (client without gzip, not a text file, missing file, tiny file).
func (c *gzipCache) serve(w http.ResponseWriter, r *http.Request, fsys fs.FS, p string) bool {
	if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		return false
	}
	name := strings.TrimPrefix(p, "/")
	if name == "" {
		name = "index.html"
	}
	ctype, ok := compressible[path.Ext(name)]
	if !ok {
		return false
	}
	fi, err := fs.Stat(fsys, name)
	if err != nil || fi.IsDir() || fi.Size() < 512 {
		return false
	}
	c.mu.Lock()
	e, hit := c.m[name]
	c.mu.Unlock()
	if !hit || e.size != fi.Size() || !e.modTime.Equal(fi.ModTime()) {
		raw, err := fs.ReadFile(fsys, name)
		if err != nil {
			return false
		}
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		zw.Write(raw)
		zw.Close()
		e = gzEntry{size: fi.Size(), modTime: fi.ModTime(), data: buf.Bytes()}
		c.mu.Lock()
		if c.m == nil {
			c.m = map[string]gzEntry{}
		}
		c.m[name] = e
		c.mu.Unlock()
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	r.Header.Del("Range") // byte ranges of a compressed body are not useful here
	http.ServeContent(w, r, "", fi.ModTime(), bytes.NewReader(e.data))
	return true
}
