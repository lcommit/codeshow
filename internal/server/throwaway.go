package server

// Throwaway sessions: live while the stream runs, deleted when it ends (stop, idle, maximum
// length, operator). Anonymous ones are created without a key through POST /api/v1/throwaway
// and pushed to with a session-scoped cs_tmp_ token. See docs/DECISIONS.md (D77–).

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// createThrowaway is POST /api/v1/throwaway: an anonymous throwaway session (no key, no account).
func (s *Server) createThrowaway(w http.ResponseWriter, r *http.Request) {
	t := s.o.Throwaway
	if !t.Anonymous {
		jsonError(w, 404, "anonymous throwaway sessions are not enabled on this server")
		return
	}
	var req struct {
		Title string `json:"title"`
	}
	if err := readJSON(r, 64<<10, &req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	ctx := r.Context()
	ipHash, err := s.o.Store.HashIP(ctx, limitAddr(s.ClientIP(r)))
	if err != nil {
		s.o.Logger.Error("hash ip", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	s.anonMu.Lock() // check-then-create must not race with another creation
	defer s.anonMu.Unlock()
	u, err := s.o.Store.ThrowawayUsageFor(ctx, ipHash)
	if err != nil {
		s.o.Logger.Error("throwaway usage", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	switch {
	case t.ConcurrentPerIP > 0 && u.IPLive >= t.ConcurrentPerIP:
		tooMany(w, time.Minute, fmt.Sprintf("you already have %d live throwaway session(s) from this address (the limit); stop it first (:Codeshow stop)", u.IPLive))
		return
	case t.SessionsPerIPPerHour > 0 && u.IPHour >= t.SessionsPerIPPerHour:
		tooMany(w, 10*time.Minute, fmt.Sprintf("this address has started %d throwaway sessions in the last hour (the limit)", u.IPHour))
		return
	case t.MaxSessions > 0 && u.AnonSessions >= t.MaxSessions,
		t.MaxTotalBytes > 0 && u.AnonBytes >= t.MaxTotalBytes:
		w.Header().Set("Retry-After", "300")
		jsonError(w, 503, "this server has no room for more throwaway sessions right now; try again later")
		return
	}
	ss, token, err := s.o.Store.CreateAnonSession(ctx, cleanTitle(req.Title), ipHash)
	if err != nil {
		s.o.Logger.Error("create throwaway session", "err", err)
		jsonError(w, 500, "internal error")
		return
	}
	s.hub.publish(ss)
	s.o.Logger.Info("throwaway session started", "session", ss.ID, "anonymous", true)
	writeJSON(w, 201, map[string]any{
		"id": ss.ID, "link": LiveLink(s.baseURL(r), ss.ID), "token": token, "seq": ss.Seq,
		"throwaway": true, "anonymous": true,
		"idle_timeout": int64(t.IdleTimeout.Seconds()), "max_duration": int64(t.MaxDuration.Seconds()),
		"limits": map[string]any{"max_files": t.MaxFiles, "max_bytes": t.MaxBytes, "max_file_size": t.MaxFileSize},
	})
}

// limitAddr is the unit the per-address limits count: an IPv4 address, or the /64 of a public
// IPv6 address (one customer usually holds a whole /64, i.e. 2^64 addresses). Private and
// other IPv6 addresses (ULA, tailnet, loopback) count one by one.
func limitAddr(addr string) string {
	ip := net.ParseIP(addr)
	if ip == nil || ip.To4() != nil {
		return addr
	}
	if ip.IsGlobalUnicast() && !ip.IsPrivate() {
		return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return ip.String()
}

func cleanTitle(t string) string {
	title := strings.TrimSpace(snapshot.CleanText(t))
	if len(title) > 200 {
		title = title[:200]
	}
	if title == "" {
		title = "codeshow"
	}
	return title
}

// DeleteThrowaway deletes a throwaway session now and tells its waiting viewers it has ended.
func (s *Server) DeleteThrowaway(ctx context.Context, id, why string) error {
	if err := s.o.Store.DeleteThrowaway(ctx, id); err != nil {
		return err
	}
	s.deleted(id, why)
	return nil
}

// deleted wakes the viewers of a deleted throwaway session and drops parsed manifests from
// memory (they list its file names).
func (s *Server) deleted(id, why string) {
	s.hub.gone(id)
	if s.relayHooks != nil {
		s.relayHooks.SessionGone(id)
	}
	s.mcMu.Lock()
	s.mc, s.mcKey = map[string]*snapshot.Manifest{}, nil
	s.mcMu.Unlock()
	s.o.Logger.Info("throwaway session deleted", "session", id, "why", why)
}

// reap deletes throwaway sessions that were idle too long or reached the maximum length, and
// prunes hashed addresses and superseded anonymous blobs. Expiry is computed from the database
// (last push, start), so a restart neither loses nor resets it.
func (s *Server) reap(ctx context.Context) {
	t := s.o.Throwaway
	ids, err := s.o.Store.ExpiredThrowaway(ctx, t.IdleTimeout.Duration, t.MaxDuration.Duration)
	if err != nil {
		s.o.Logger.Error("throwaway reaper", "err", err)
		return
	}
	for _, id := range ids {
		if err := s.reapOne(ctx, id); err != nil {
			s.o.Logger.Error("throwaway reaper", "session", id, "err", err)
		}
	}
	grace := 5 * time.Minute
	if t.IdleTimeout.Duration > 0 && t.IdleTimeout.Duration < grace {
		grace = t.IdleTimeout.Duration
	}
	if err := s.o.Store.PruneThrowaway(ctx, grace); err != nil {
		s.o.Logger.Error("throwaway prune", "err", err)
	}
	if s.relay != nil {
		if err := s.o.Store.PruneDiscord(ctx); err != nil {
			s.o.Logger.Error("discord prune", "err", err)
		}
	}
}

// reapOne deletes one session the reaper found expired.
// It checks the expiry again inside the deleting transaction: a push that landed after the
// listing keeps the session alive.
func (s *Server) reapOne(ctx context.Context, id string) error {
	t := s.o.Throwaway
	err := s.o.Store.DeleteExpiredThrowaway(ctx, id, t.IdleTimeout.Duration, t.MaxDuration.Duration)
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrNotExpired) {
		return nil
	}
	if err == nil {
		s.deleted(id, "expired")
	}
	return err
}

// reapEvery is how often the reaper runs: a quarter of the shorter lifetime, between 1 s and 30 s.
func (s *Server) reapEvery() time.Duration {
	d := 30 * time.Second
	for _, x := range []time.Duration{s.o.Throwaway.IdleTimeout.Duration, s.o.Throwaway.MaxDuration.Duration} {
		if x > 0 && x/4 < d {
			d = x / 4
		}
	}
	return max(d, time.Second)
}

// ReapNow runs the throwaway reaper once (tests of other packages, e.g. the Discord relay).
func (s *Server) ReapNow(ctx context.Context) { s.reap(ctx) }

// Reaper runs the throwaway reaper until ctx is done (once at start: sessions that expired while
// the server was down are deleted at once).
func (s *Server) Reaper(ctx context.Context) {
	s.reap(ctx)
	t := time.NewTicker(s.reapEvery())
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.reap(ctx)
		}
	}
}
