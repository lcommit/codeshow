package server

import (
	"context"
	"sync"
	"time"

	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// LiveState is what viewers read as live.json and receive as SSE events.
type LiveState struct {
	Version  int           `json:"version"`
	Session  string        `json:"session"`
	Title    string        `json:"title"`
	Started  string        `json:"started"`
	Updated  string        `json:"updated"`
	Seq      int64         `json:"seq"`
	Manifest string        `json:"manifest,omitempty"`
	Cursor   *store.Cursor `json:"cursor,omitempty"`
	Ended    bool          `json:"ended"`
	Final    string        `json:"final,omitempty"`
	// Throwaway: deleted (not frozen) when the stream ends; the viewer shows a badge.
	Throwaway bool `json:"throwaway,omitempty"`

	takenDown bool // never serialised: a taken-down session answers 451
	anonymous bool // never serialised: the anonymous viewer cap applies (anonymous and Discord sessions)
	discord   bool // never serialised: readable only through the Discord relay
}

func stateOf(ss *store.Session) LiveState {
	st := LiveState{
		Version: 1, Session: ss.ID, Title: ss.Title, Seq: ss.Seq,
		Started: snapshot.FormatTime(ss.Started), Updated: snapshot.FormatTime(ss.Updated),
		Manifest: ss.Manifest, Cursor: ss.Cursor, Ended: ss.Ended != nil, Final: ss.Final,
		takenDown: ss.TakenDown != "", Throwaway: ss.Throwaway, anonymous: ss.Anonymous || ss.Discord, discord: ss.Discord,
	}
	return st
}

type liveEntry struct {
	state   LiveState
	changed chan struct{} // closed and replaced on every change
	used    time.Time
	// dead: a deleted throwaway session. Only viewers that were already waiting on it get its
	// final {ended, throwaway} state (wake); a new request is answered 404 like any unknown id.
	dead bool
}

// hub fans out session changes to waiting viewers (long-poll and SSE). State lives in the
// database; the hub only caches the latest LiveState per session and wakes waiters.
type hub struct {
	st       *store.Store
	mu       sync.Mutex
	m        map[string]*liveEntry
	watchers map[string]int // viewers currently waiting per session (long-poll / SSE)
}

func newHub(st *store.Store) *hub {
	return &hub{st: st, m: map[string]*liveEntry{}, watchers: map[string]int{}}
}

// watch registers a waiting viewer; false if the session already has max (0 = unlimited).
func (h *hub) watch(id string, max int) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if max > 0 && h.watchers[id] >= max {
		return false
	}
	h.watchers[id]++
	return true
}

func (h *hub) unwatch(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.watchers[id] <= 1 {
		delete(h.watchers, id)
	} else {
		h.watchers[id]--
	}
}

// forget drops a session's cached state and wakes its waiters (they re-read the database).
func (h *hub) forget(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.m[id]; ok {
		close(e.changed)
		delete(h.m, id)
	}
}

// gone records that a session was deleted: viewers waiting on a throwaway session are told it
// ended (with nothing else: no title, manifest or cursor); any other entry is just dropped.
func (h *hub) gone(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e, ok := h.m[id]
	if !ok {
		return
	}
	if !e.state.Throwaway || e.dead {
		close(e.changed)
		delete(h.m, id)
		return
	}
	e.state = LiveState{Version: 1, Session: id, Seq: e.state.Seq + 1, Ended: true, Throwaway: true}
	e.dead, e.used = true, time.Now()
	close(e.changed)
	e.changed = make(chan struct{})
}

// reset drops every cached state (another process changed the database).
func (h *hub) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, e := range h.m {
		close(e.changed)
		delete(h.m, id)
	}
}

// get returns the current state and a channel closed on the next change.
func (h *hub) get(ctx context.Context, id string) (LiveState, <-chan struct{}, error) {
	return h.load(ctx, id, false)
}

// wake is get for a viewer that was already waiting on the session: it also returns the final
// state of a throwaway session deleted meanwhile.
func (h *hub) wake(ctx context.Context, id string) (LiveState, <-chan struct{}, error) {
	return h.load(ctx, id, true)
}

func (h *hub) load(ctx context.Context, id string, dead bool) (LiveState, <-chan struct{}, error) {
	h.mu.Lock()
	e, ok := h.m[id]
	if ok && (!e.dead || dead) {
		e.used = time.Now()
		st, ch := e.state, e.changed
		h.mu.Unlock()
		return st, ch, nil
	}
	h.mu.Unlock()
	if ok {
		return LiveState{}, nil, store.ErrNotFound
	}
	ss, err := h.st.GetSession(ctx, id)
	if err != nil {
		return LiveState{}, nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.m[id]; ok { // raced with another loader or a publish
		if e.dead && !dead {
			return LiveState{}, nil, store.ErrNotFound
		}
		return e.state, e.changed, nil
	}
	e = &liveEntry{state: stateOf(ss), changed: make(chan struct{}), used: time.Now()}
	h.m[id] = e
	return e.state, e.changed, nil
}

// publish records a new state and wakes all waiters.
func (h *hub) publish(ss *store.Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := stateOf(ss)
	e, ok := h.m[ss.ID]
	if !ok {
		h.m[ss.ID] = &liveEntry{state: st, changed: make(chan struct{}), used: time.Now()}
		return
	}
	if e.dead {
		return // a late publish of a deleted session must not bring it back
	}
	if st.Seq < e.state.Seq {
		return // out-of-order publish of an older read
	}
	e.state = st
	close(e.changed)
	e.changed = make(chan struct{})
}

// sweep drops cache entries nobody has read for a while.
func (h *hub) sweep(maxAge time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, e := range h.m {
		if time.Since(e.used) > maxAge || (e.dead && time.Since(e.used) > time.Minute) {
			close(e.changed) // waiters re-read and re-register
			delete(h.m, id)
		}
	}
}
