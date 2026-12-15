package server

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/lcommit/codeshow/internal/live"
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
	// Editor is "closed" while the streamer's editor is not connected (it said so on quitting, or
	// sent no heartbeat for EditorTimeout). The cursor is never sent then (D173).
	Editor string `json:"editor,omitempty"`
	// Live is the real-time layer (D190): unsaved buffers and its own counter. Viewers on the
	// WebSocket get every change as it happens; long-poll and SSE viewers see this summary and
	// read the texts from buffers.json.
	Live *LiveSummary `json:"live,omitempty"`

	takenDown bool // never serialised: a taken-down session answers 451
	anonymous bool // never serialised: the anonymous viewer cap applies (anonymous and Discord sessions)
	discord   bool // never serialised: readable only through the Discord relay
}

// LiveSummary: the live layer's counter (bumped on every unsaved edit and cursor move) and the
// unsaved buffers' versions.
type LiveSummary struct {
	Seq     int64            `json:"seq"`
	Buffers map[string]int64 `json:"buffers,omitempty"` // path → version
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
	base    LiveState     // from the database (stateOf); the editor presence and live layer are added on read
	changed chan struct{} // closed and replaced on every change
	used    time.Time
	// dead: a deleted throwaway session. Only viewers that were already waiting on it get its
	// final {ended, throwaway} state (wake); a new request is answered 404 like any unknown id.
	dead bool
}

// hub fans out session changes to waiting viewers (long-poll, SSE and WebSocket). State lives in
// the database; the hub caches the latest LiveState per session and wakes waiters. The live
// layer (unsaved buffers, the live cursor) lives only here, in memory (D192).
type hub struct {
	st       *store.Store
	mu       sync.Mutex
	m        map[string]*liveEntry
	watchers map[string]int // viewers currently waiting per session (long-poll / SSE / WebSocket)
	editors  map[string]*presence
	live     map[string]*liveSess
	subs     map[string]map[*sub]struct{} // WebSocket viewers per session
}

// sub is one WebSocket viewer: encoded messages in order. The channel is closed when the viewer
// falls too far behind (it reconnects and starts over) or the session is gone.
type sub struct {
	ch       chan []byte
	overflow bool
}

// subBuffer: messages a WebSocket viewer may fall behind by before it is dropped.
const subBuffer = 1024

// presence tracks the streamer's editors of one session (memory only, D173). Only a session
// whose editor has sent a heartbeat since this server started is tracked: older plugins never
// send one, and their sessions must not look closed whenever the streamer pauses.
type presence struct {
	seen   map[string]time.Time // editor instance id → last heartbeat
	closed bool                 // what viewers are shown
}

// EditorTimeout: an editor that sent no heartbeat for this long counts as closed (the plugin
// sends one every 20 s).
const EditorTimeout = 60 * time.Second

func newHub(st *store.Store) *hub {
	return &hub{st: st, m: map[string]*liveEntry{}, watchers: map[string]int{}, editors: map[string]*presence{},
		live: map[string]*liveSess{}, subs: map[string]map[*sub]struct{}{}}
}

// compose is what viewers see: the stored state plus the editor presence and the live layer
// (h.mu held).
func (h *hub) compose(st LiveState) LiveState {
	if st.Ended {
		return st
	}
	if ls := h.live[st.Session]; ls != nil {
		sum := &LiveSummary{Seq: ls.seq}
		for p, b := range ls.bufs {
			if b.shown {
				if sum.Buffers == nil {
					sum.Buffers = map[string]int64{}
				}
				sum.Buffers[p] = b.buf.V
			}
		}
		st.Live = sum
		if ls.cursor != nil {
			st.Cursor = ls.cursor
		}
	}
	if p := h.editors[st.Session]; p != nil && p.closed {
		st.Editor, st.Cursor, st.Live = "closed", nil, nil
	}
	return st
}

// heartbeat records an editor's heartbeat (open) or goodbye (!open) and reports whether the
// session's shown presence changed (then the caller bumps seq and publishes).
func (h *hub) heartbeat(session, editor string, open bool, now time.Time) (changed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.editors[session]
	if p == nil {
		p = &presence{seen: map[string]time.Time{}}
		h.editors[session] = p
	}
	if open {
		p.seen[editor] = now
	} else {
		delete(p.seen, editor)
	}
	closed := !p.anyOpen(now)
	changed = closed != p.closed
	p.closed = closed
	return changed
}

func (p *presence) anyOpen(now time.Time) bool {
	for id, t := range p.seen {
		if now.Sub(t) < EditorTimeout {
			return true
		}
		delete(p.seen, id)
	}
	return false
}

// expireEditors returns the sessions whose last editor went silent (newly closed).
func (h *hub) expireEditors(now time.Time) []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for id, p := range h.editors {
		if !p.closed && !p.anyOpen(now) {
			p.closed = true
			out = append(out, id)
		}
	}
	return out
}

// dropEditors forgets a session's presence (it ended or was deleted).
func (h *hub) dropEditors(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.editors, id)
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
	h.sendLocked(id, reloadMsg)
}

// gone records that a session was deleted: viewers waiting on a throwaway session are told it
// ended (with nothing else: no title, manifest or cursor); any other entry is just dropped.
func (h *hub) gone(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.editors, id)
	delete(h.live, id)
	e, ok := h.m[id]
	if !ok {
		h.closeSubsLocked(id, reloadMsg)
		return
	}
	if !e.base.Throwaway || e.dead {
		close(e.changed)
		delete(h.m, id)
		h.closeSubsLocked(id, reloadMsg)
		return
	}
	e.base = LiveState{Version: 1, Session: id, Seq: e.base.Seq + 1, Ended: true, Throwaway: true}
	e.dead, e.used = true, time.Now()
	close(e.changed)
	e.changed = make(chan struct{})
	h.closeSubsLocked(id, stateMsg(e.base))
}

// reset drops every cached state (another process changed the database).
func (h *hub) reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, e := range h.m {
		close(e.changed)
		delete(h.m, id)
	}
	for id := range h.subs {
		h.sendLocked(id, reloadMsg)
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
		st, ch := h.compose(e.base), e.changed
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
		return h.compose(e.base), e.changed, nil
	}
	e = &liveEntry{base: stateOf(ss), changed: make(chan struct{}), used: time.Now()}
	h.m[id] = e
	return h.compose(e.base), e.changed, nil
}

// publish records a new state and wakes all waiters.
func (h *hub) publish(ss *store.Session) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := stateOf(ss)
	e, ok := h.m[ss.ID]
	if ok && e.dead {
		return // a late publish of a deleted session must not bring it back
	}
	if ok && st.Seq < e.base.Seq {
		return // out-of-order publish of an older read
	}
	if st.Ended {
		delete(h.editors, ss.ID)
		delete(h.live, ss.ID) // unsaved text is never kept past the end
	} else if p := h.editors[ss.ID]; p != nil && p.closed {
		h.clearLiveLocked(ss.ID, false) // the editor is gone: so is its unsaved text
	}
	if !ok {
		e = &liveEntry{changed: make(chan struct{}), used: time.Now()}
		h.m[ss.ID] = e
	} else {
		close(e.changed)
		e.changed = make(chan struct{})
	}
	e.base = st
	if st.Ended {
		h.closeSubsLocked(ss.ID, stateMsg(h.compose(st)))
		return
	}
	h.sendLocked(ss.ID, stateMsg(h.compose(st)))
}

// changedLocked wakes long-poll and SSE waiters after a live-layer change (h.mu held).
func (h *hub) changedLocked(id string) {
	if e, ok := h.m[id]; ok && !e.dead {
		close(e.changed)
		e.changed = make(chan struct{})
	}
}

// sweep drops cache entries nobody has read for a while, and live layers whose editor has been
// disconnected for a while.
func (h *hub) sweep(maxAge time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, e := range h.m {
		if time.Since(e.used) > maxAge || (e.dead && time.Since(e.used) > time.Minute) {
			close(e.changed) // waiters re-read and re-register
			delete(h.m, id)
		}
	}
	for id, ls := range h.live {
		if ls.conns == 0 && time.Since(ls.lastConn) > LiveOrphan {
			h.clearLiveLocked(id, true)
		}
	}
}

// LiveOrphan: the live layer of a session whose editor is not connected (no WebSocket, no HTTP
// fallback batch) for this long is dropped: viewers see the saved code again.
const LiveOrphan = 2 * time.Minute

// ---- WebSocket viewers ---------------------------------------------------------------------------

var reloadMsg = mustJSON(live.Msg{T: live.TReload})

// readyMsg ends a WebSocket viewer's initial burst (the state and every unsaved buffer): buffers
// it had before reconnecting and did not get again were dropped meanwhile.
var readyMsg = mustJSON(live.Msg{T: "ready"})

func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func stateMsg(st LiveState) []byte {
	return mustJSON(live.Msg{T: live.TState, State: st})
}

// subscribe registers a WebSocket viewer. It returns the messages that bring it up to date (the
// state, then every unsaved buffer in full), queued in order before anything newer.
func (h *hub) subscribe(id string, st LiveState) *sub {
	h.mu.Lock()
	defer h.mu.Unlock()
	s := &sub{ch: make(chan []byte, subBuffer)}
	if h.subs[id] == nil {
		h.subs[id] = map[*sub]struct{}{}
	}
	h.subs[id][s] = struct{}{}
	if e, ok := h.m[id]; ok && (!e.dead || st.Ended) {
		st = h.compose(e.base)
	}
	s.ch <- stateMsg(st)
	if ls := h.live[id]; ls != nil && st.Editor != "closed" && !st.Ended {
		paths := make([]string, 0, len(ls.bufs))
		for p, b := range ls.bufs {
			if b.shown {
				paths = append(paths, p)
			}
		}
		sort.Strings(paths)
		for _, p := range paths {
			select {
			case s.ch <- ls.bufs[p].bufMsgLocked(p):
			default:
				s.overflow = true
			}
		}
	}
	s.ch <- readyMsg // the initial burst is complete (cannot block: at most 1 + 32 buffers queued so far)
	return s
}

func (h *hub) unsubscribe(id string, s *sub) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if m := h.subs[id]; m != nil {
		if _, ok := m[s]; ok {
			delete(m, s)
			close(s.ch)
		}
		if len(m) == 0 {
			delete(h.subs, id)
		}
	}
}

// sendLocked queues b for every WebSocket viewer of the session; one that is too far behind is
// dropped (its channel is closed; it reconnects and starts over).
func (h *hub) sendLocked(id string, b []byte) {
	for s := range h.subs[id] {
		select {
		case s.ch <- b:
		default:
			s.overflow = true
			delete(h.subs[id], s)
			close(s.ch)
		}
	}
	if len(h.subs[id]) == 0 {
		delete(h.subs, id)
	}
}

// closeSubsLocked sends a last message to every WebSocket viewer of the session and closes them.
func (h *hub) closeSubsLocked(id string, last []byte) {
	for s := range h.subs[id] {
		select {
		case s.ch <- last:
		default:
			s.overflow = true
		}
		close(s.ch)
	}
	delete(h.subs, id)
}
