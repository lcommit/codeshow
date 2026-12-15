package server

// Discord mode, the server's half: ingest for Discord-linked tokens (cs_dsc_…) and the read API
// for the Activity, both mounted by the relay (internal/discord) under /discord/. See
// docs/DISCORD-RELAY.md and DECISIONS D121–.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/store"
)

// DiscordHooks lets the relay hear about session changes it must pass on to Activity clients.
type DiscordHooks interface {
	SessionCreated(accountID int64, sessionID string)
	SessionGone(sessionID string)
}

// SetDiscord attaches the Discord relay (mounted at /discord/ on both listeners) and its hooks.
// Call before Handler.
func (s *Server) SetDiscord(relay http.Handler, hooks DiscordHooks) {
	s.relay, s.relayHooks = relay, hooks
}

// Store is the server's store (for the relay).
func (s *Server) Store() *store.Store { return s.o.Store }

// DiscordIngest is the ingest API for Discord-linked tokens, with paths as under /api/v1/ (the
// relay strips its /discord prefix). Only cs_dsc_ tokens are accepted; a key or an anonymous
// throwaway token is refused here (401), and the endpoints are the eight a streamer needs:
// whoami, create a session (always a throwaway Discord session), and the seven push endpoints on
// the token's own account's sessions.
func (s *Server) DiscordIngest() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/whoami", s.authDiscord(s.discordWhoami))
	mux.HandleFunc("POST /api/v1/sessions", s.authDiscord(s.createDiscordSession))
	mux.HandleFunc("POST /api/v1/blobs/missing", s.authDiscord(s.missingBlobs))
	mux.HandleFunc("POST /api/v1/blobs", s.authDiscord(s.putBlobs))
	mux.HandleFunc("PUT /api/v1/sessions/{id}/manifest", s.authDiscord(s.putManifest))
	mux.HandleFunc("PATCH /api/v1/sessions/{id}/manifest", s.authDiscord(s.patchManifest))
	mux.HandleFunc("PUT /api/v1/sessions/{id}/cursor", s.authDiscord(s.putCursor))
	mux.HandleFunc("POST /api/v1/sessions/{id}/end", s.authDiscord(s.endSession))
	mux.HandleFunc("GET /api/v1/sessions/{id}/ws", s.authDiscord(s.editorWS))
	mux.HandleFunc("POST /api/v1/sessions/{id}/live", s.authDiscord(s.editorLive))
	mux.HandleFunc("DELETE /api/v1/sessions/{id}", s.authDiscord(s.deleteSession))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { jsonError(w, 404, "no such API endpoint") })
	return s.limitIPs(mux)
}

// authDiscord accepts only a valid Discord-linked token; the per-token rate limit is the key
// rate. Sessions are then checked by ownSession (the token's account only).
func (s *Server) authDiscord(next func(http.ResponseWriter, *http.Request, *store.Key)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		token = strings.TrimSpace(token)
		if !ok || token == "" {
			w.Header().Set("WWW-Authenticate", `Bearer realm="codeshow-discord"`)
			jsonError(w, 401, "missing token (sign in with :Codeshow discord)")
			return
		}
		if !strings.HasPrefix(token, store.DiscordPrefix) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="codeshow-discord", error="invalid_token"`)
			jsonError(w, 401, "this endpoint accepts only Discord sign-in tokens (:Codeshow discord)")
			return
		}
		k, err := s.o.Store.AuthenticateDiscord(r.Context(), token)
		if err != nil {
			if !errors.Is(err, store.ErrUnauthorized) {
				s.o.Logger.Error("auth", "err", err)
				jsonError(w, 500, "internal error")
				return
			}
			msg := "Discord sign-in token is invalid, revoked or expired (sign in again with :Codeshow discord)"
			switch {
			case errors.Is(err, store.ErrKeyRevoked):
				msg = "Discord sign-in token has been revoked (sign in again with :Codeshow discord)"
			case errors.Is(err, store.ErrKeyExpired):
				msg = "Discord sign-in token has expired (sign in again with :Codeshow discord)"
			case errors.Is(err, store.ErrAccountSuspended):
				msg = "this Discord account is suspended on this server"
			}
			w.Header().Set("WWW-Authenticate", `Bearer realm="codeshow-discord", error="invalid_token"`)
			jsonError(w, 401, msg)
			return
		}
		if ok, retry := s.keyRL.Allow(fmt.Sprintf("key:%d", k.ID)); !ok {
			tooMany(w, retry, "rate limit for this Discord sign-in")
			return
		}
		next(w, r, k)
	}
}

func (s *Server) discordWhoami(w http.ResponseWriter, r *http.Request, k *store.Key) {
	a, err := s.o.Store.GetAccount(r.Context(), k.AccountID)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	out := map[string]any{
		"server": "codeshow", "version": Version, "mode": "discord",
		"user":         map[string]any{"id": s.o.Store.DiscordIDOf(r.Context(), k.AccountID), "name": a.Name},
		"token":        map[string]any{"prefix": k.Prefix, "scopes": k.Scopes},
		"limits":       s.limitsFor(r.Context(), k.AccountID),
		"session_ttl":  int64(s.o.Discord.SessionTTL.Seconds()),
		"idle_timeout": int64(s.o.Throwaway.IdleTimeout.Seconds()),
	}
	if k.Expires != nil {
		out["token"].(map[string]any)["expires"] = k.Expires.UTC().Format(time.RFC3339)
	}
	writeJSON(w, 200, out)
}

// createDiscordSession is POST /discord/api/v1/sessions: a throwaway Discord session for the
// token's Discord user, within the per-user, per-address and server-wide limits.
func (s *Server) createDiscordSession(w http.ResponseWriter, r *http.Request, k *store.Key) {
	var req struct {
		Title     string `json:"title"`
		Throwaway *bool  `json:"throwaway"`
	}
	if err := readJSON(r, 64<<10, &req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	if req.Throwaway != nil && !*req.Throwaway {
		jsonError(w, 400, "Discord sessions are always throwaway (deleted when the stream ends)")
		return
	}
	ctx := r.Context()
	d, t := s.o.Discord, s.o.Throwaway
	ipHash, err := s.o.Store.HashIP(ctx, limitAddr(s.ClientIP(r)))
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	s.anonMu.Lock()
	defer s.anonMu.Unlock()
	du, err := s.o.Store.DiscordUsageFor(ctx, k.AccountID, ipHash)
	if err != nil {
		s.o.Logger.Error("discord usage", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	tu, err := s.o.Store.ThrowawayUsageFor(ctx, ipHash)
	if err != nil {
		jsonError(w, 500, "internal error")
		return
	}
	switch {
	case d.ConcurrentPerUser > 0 && du.UserLive >= d.ConcurrentPerUser:
		tooMany(w, time.Minute, fmt.Sprintf("you already have %d live Discord session(s) (the limit); stop it first (:Codeshow stop)", du.UserLive))
		return
	case d.SessionsPerUserPerHour > 0 && du.UserHour >= d.SessionsPerUserPerHour:
		tooMany(w, 10*time.Minute, fmt.Sprintf("you have started %d Discord sessions in the last hour (the limit)", du.UserHour))
		return
	case d.SessionsPerIPPerHour > 0 && du.IPHour >= d.SessionsPerIPPerHour:
		tooMany(w, 10*time.Minute, "too many Discord sessions were started from your address in the last hour")
		return
	case t.MaxSessions > 0 && tu.AnonSessions >= t.MaxSessions,
		t.MaxTotalBytes > 0 && tu.AnonBytes >= t.MaxTotalBytes:
		w.Header().Set("Retry-After", "300")
		jsonError(w, 503, "this server has no room for more Discord sessions right now; try again later")
		return
	}
	ss, err := s.o.Store.CreateDiscordSession(ctx, k.AccountID, cleanTitle(req.Title), ipHash, d.SessionTTL.Duration)
	if err != nil {
		s.o.Logger.Error("create discord session", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	s.hub.publish(ss)
	if s.relayHooks != nil {
		s.relayHooks.SessionCreated(k.AccountID, ss.ID)
	}
	s.o.Logger.Info("discord session started", "session", ss.ID, "token", k.Prefix)
	writeJSON(w, 201, map[string]any{
		"id": ss.ID, "seq": ss.Seq, "throwaway": true, "discord": true,
		"idle_timeout": int64(t.IdleTimeout.Seconds()), "max_duration": int64(d.SessionTTL.Seconds()),
		"expires": ss.Expires.UTC().Format(time.RFC3339),
		"limits":  s.limitsFor(ctx, k.AccountID),
	})
}

// RelayRead serves the read API (live.json, events, manifests, blobs) for the relay, with paths
// as under the server root (live/…, snapshots/…). allow decides, per session id, whether this
// request may see it (the relay: bound to the caller's Activity instance); anything else is 404,
// exactly like an id that never existed.
func (s *Server) RelayRead(allow func(r *http.Request, sessionID string) bool) http.Handler {
	mux := http.NewServeMux()
	gate := func(id string, r *http.Request, w http.ResponseWriter) bool {
		if id == "" || !allow(r, id) {
			publicHeaders(w)
			jsonError(w, 404, "no such session")
			return false
		}
		return true
	}
	mux.HandleFunc("GET /live/{id}/live.json", func(w http.ResponseWriter, r *http.Request) {
		if gate(r.PathValue("id"), r, w) {
			s.serveLiveJSON(w, r, true)
		}
	})
	mux.HandleFunc("GET /live/{id}/events", func(w http.ResponseWriter, r *http.Request) {
		if gate(r.PathValue("id"), r, w) {
			s.serveLiveEvents(w, r, true)
		}
	})
	mux.HandleFunc("GET /live/{id}/buffers.json", func(w http.ResponseWriter, r *http.Request) {
		if gate(r.PathValue("id"), r, w) {
			s.serveBuffersJSON(w, r, true)
		}
	})
	mux.HandleFunc("GET /snapshots/{hash}/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		sid, _ := s.o.Store.ManifestSession(r.Context(), r.PathValue("hash"))
		if gate(sid, r, w) {
			s.serveSnapshotManifest(w, r, true)
		}
	})
	mux.HandleFunc("GET /snapshots/{hash}/blobs/{sha}", func(w http.ResponseWriter, r *http.Request) {
		sid, _ := s.o.Store.ManifestSession(r.Context(), r.PathValue("hash"))
		if gate(sid, r, w) {
			s.serveSnapshotBlob(w, r, true)
		}
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) })
	return mux
}

// EndDiscordSession deletes a Discord session now (operator, takedown).
func (s *Server) EndDiscordSession(ctx context.Context, id string) error {
	return s.DeleteThrowaway(ctx, id, "ended by the operator")
}
