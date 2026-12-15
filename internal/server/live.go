package server

// The real-time layer (D190–D199): the editor's WebSocket (unsaved buffers and the live cursor,
// sent by `codeshow agent`), its HTTP fallback, the viewers' WebSocket, and buffers.json for
// viewers on long-poll or SSE. Everything here is memory only: unsaved text never reaches the
// database, a manifest or a frozen snapshot.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/lcommit/codeshow/internal/live"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// Live-layer limits (D193). Unsaved buffers count against a per-session byte budget; anonymous
// and Discord sessions get the small one.
const (
	LiveBytes        = 8 << 20 // unsaved text per session
	LiveBytesAnon    = 1 << 20
	LiveBuffers      = 32 // unsaved buffers per session
	LiveBuffersAnon  = 8
	LiveRate         = 120 // messages per second per session (burst LiveBurst)
	LiveBurst        = 600
	liveTouchEvery   = 30 * time.Second // live activity counts as activity for the idle timeout
	editorPingEvery  = 25 * time.Second
	viewerPingEvery  = 25 * time.Second
	liveWriteTimeout = 10 * time.Second
)

type liveBuf struct {
	buf   *live.Buffer
	shown bool // viewers see it (it differs from the saved file)
	// enc: the buffer as one encoded "buf" message for viewers (built once per change, shared by
	// every viewer that joins meanwhile: a crowd joining must not cost a copy each).
	enc []byte
	// savedV: the editor wrote this version with savedSHA; once the manifest lists that sha the
	// buffer counts as saved while it is still at that version (line endings, 'noeol').
	savedV   int64
	savedSHA string
}

// liveSess is one session's live layer.
type liveSess struct {
	bufs  map[string]*liveBuf
	files map[string]string // the current manifest: path → sha256 (only these may be live)
	sizes map[string]int64  // … and path → size (a buffer of another size is not the saved file: no hashing)
	// bufJSON: buffers.json's body for seq bufJSONSeq (built once, served to every long-poll viewer).
	bufJSON    []byte
	bufJSONSeq int64
	cursor     *store.Cursor // the live cursor (newer than the stored one)
	// pending: a cursor in a file the manifest does not list (yet): shown as private, and shown
	// as it is once the manifest lists the file (the save that shares it goes over HTTP and may
	// arrive after the cursor).
	pending  *store.Cursor
	seq      int64
	bytes    int
	conns    int
	lastConn time.Time
	touched  time.Time
}

func (s *Server) liveLimits(ctx context.Context, accountID int64) (maxBytes, maxBufs int, maxFile int64) {
	lim := s.limitsFor(ctx, accountID)
	maxBytes, maxBufs = LiveBytes, LiveBuffers
	if lim.anonymous {
		maxBytes, maxBufs = LiveBytesAnon, LiveBuffersAnon
	}
	maxFile = lim.MaxFileSize
	if maxFile <= 0 {
		maxFile = s.o.Rules.MaxFileSize
	}
	return
}

// liveSessLocked returns (creating) a session's live layer (h.mu held).
func (h *hub) liveSessLocked(id string) *liveSess {
	ls := h.live[id]
	if ls == nil {
		ls = &liveSess{bufs: map[string]*liveBuf{}, lastConn: time.Now()}
		h.live[id] = ls
	}
	return ls
}

// clearLiveLocked drops a session's unsaved buffers and live cursor (h.mu held); viewers are told.
func (h *hub) clearLiveLocked(id string, wake bool) {
	ls := h.live[id]
	if ls == nil {
		return
	}
	for p, b := range ls.bufs {
		if b.shown {
			h.sendLocked(id, mustJSON(live.Msg{T: live.TDrop, Path: p}))
		}
	}
	delete(h.live, id)
	if wake {
		h.changedLocked(id)
	}
}

// liveFiles sets the manifest the live layer checks paths against, after a manifest change: a
// buffer whose file left the manifest is dropped; one that now matches the saved file is hidden.
func (h *hub) liveFiles(id string, files []snapshot.File) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ls := h.live[id]
	if ls == nil {
		return
	}
	ls.files, ls.sizes = manifestMaps(files)
	changed := false
	switch {
	case ls.pending != nil && ls.files[ls.pending.File] != "":
		// The file the cursor is in is shared now.
		ls.cursor, ls.pending = ls.pending, nil
		changed = true
	case ls.cursor != nil && ls.cursor.File != "" && ls.files[ls.cursor.File] == "":
		// Unshared under the cursor: private from now on (kept, in case it comes back).
		ls.pending, ls.cursor = ls.cursor, &store.Cursor{Private: true}
		changed = true
	}
	if changed {
		if p := h.editors[id]; p == nil || !p.closed {
			h.sendLocked(id, mustJSON(live.Msg{T: live.TCursor, Cursor: ls.cursor}))
		}
	}
	for p, b := range ls.bufs {
		sha, ok := ls.files[p]
		if !ok {
			ls.bytes -= b.buf.Size
			delete(ls.bufs, p)
			if b.shown {
				h.sendLocked(id, mustJSON(live.Msg{T: live.TDrop, Path: p}))
				changed = true
			}
			continue
		}
		if b.shown && b.clean(sha, ls.sizes[p]) {
			b.shown = false
			h.sendLocked(id, mustJSON(live.Msg{T: live.TDrop, Path: p}))
			changed = true
		}
	}
	if changed {
		ls.seq++
		h.changedLocked(id)
	}
}

// clean: the buffer is the saved file (sha, size from the manifest). Hashing is skipped when the
// sizes cannot match (most keystrokes): this runs under the hub's lock on every edit.
func (b *liveBuf) clean(sha string, size int64) bool {
	if b.savedSHA != "" && b.savedSHA == sha && b.savedV == b.buf.V {
		return true
	}
	if n := int64(b.buf.Size); n != size && n-1 != size {
		return false
	}
	return b.buf.Matches(sha)
}

func manifestMaps(files []snapshot.File) (map[string]string, map[string]int64) {
	shas, sizes := make(map[string]string, len(files)), make(map[string]int64, len(files))
	for _, f := range files {
		shas[f.Path], sizes[f.Path] = f.SHA256, f.Size
	}
	return shas, sizes
}

// liveManifest is a session's manifest as the live layer reads it (loaded outside the hub's lock).
type liveManifest struct {
	shas  map[string]string
	sizes map[string]int64
}

// needsFiles: the session's live layer has no manifest yet (the first editor message).
func (h *hub) needsFiles(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	ls := h.live[id]
	return ls == nil || ls.files == nil
}

// bufMsgLocked is the buffer's encoded "buf" message for viewers (cached until it changes).
func (b *liveBuf) bufMsgLocked(path string) []byte {
	if b.enc == nil {
		b.enc = mustJSON(live.Msg{T: live.TBuf, Path: path, V: b.buf.V, Lines: b.buf.Lines})
	}
	return b.enc
}

// liveConn counts the editor connections of a session (for LiveOrphan).
func (h *hub) liveConn(id string, delta int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ls := h.liveSessLocked(id)
	ls.conns += delta
	ls.lastConn = time.Now()
}

// liveInput is one editor message for the hub (already checked by the server: path allowed).
type liveLimits struct {
	maxBytes, maxBufs int
	maxFile           int64
}

// applyLive applies one editor message; it returns the reply for the editor (nil: none) and
// whether the session was touched long enough ago to count as activity again.
func (h *hub) applyLive(id string, m *live.Msg, lim liveLimits, pre *liveManifest) (reply *live.Msg, touch bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ls := h.liveSessLocked(id)
	ls.lastConn = time.Now()
	if ls.files == nil {
		if pre == nil {
			pre = &liveManifest{shas: map[string]string{}, sizes: map[string]int64{}}
		}
		ls.files, ls.sizes = pre.shas, pre.sizes
	}
	if time.Since(ls.touched) > liveTouchEvery {
		ls.touched, touch = time.Now(), true
	}
	switch m.T {
	case live.TCursor:
		c := m.Cursor
		var cp *store.Cursor
		ls.pending = nil // a newer cursor replaces a pending one
		switch {
		case c == nil:
			cp = &store.Cursor{}
		case c.Private:
			cp = &store.Cursor{Private: true}
		case c.File == "":
			cp = &store.Cursor{}
		case !snapshot.ValidPath(c.File):
			cp = &store.Cursor{Private: true}
		case ls.files[c.File] == "":
			cp = &store.Cursor{Private: true} // never name a file that is not shared
			pc := *c
			ls.pending = &pc
		default:
			cc := *c
			if cc.Sel != nil {
				sel := *cc.Sel
				if sel.Mode != "v" && sel.Mode != "V" && sel.Mode != "b" {
					sel.Mode = "v"
				}
				cc.Sel = &sel
			}
			cp = &cc
		}
		ls.cursor = cp
		ls.seq++
		if p := h.editors[id]; p == nil || !p.closed {
			h.sendLocked(id, mustJSON(live.Msg{T: live.TCursor, Cursor: cp}))
		}
		h.changedLocked(id)
		return nil, touch
	case live.TBuf, live.TEdit:
		sha, ok := ls.files[m.Path]
		if !ok {
			// Not (yet) in the manifest: a file is live only once it is shared (saved and listed).
			return &live.Msg{T: live.TResync, Path: m.Path, Error: "not shared yet"}, touch
		}
		b := ls.bufs[m.Path]
		if m.T == live.TBuf && b == nil && len(ls.bufs) >= lim.maxBufs {
			return &live.Msg{T: live.TLimit, Path: m.Path, Error: fmt.Sprintf("too many unsaved files at once (%d)", lim.maxBufs)}, touch
		}
		var cur *live.Buffer
		before := 0
		if b != nil {
			cur, before = b.buf, b.buf.Size
		}
		// Size checks before applying: the buffer's size afterwards, and the session's total.
		after := live.EditSize(m)
		if m.T == live.TEdit && cur != nil && m.S >= 0 && m.E >= m.S && m.E <= len(cur.Lines) {
			after = cur.Size + live.EditSize(m)
			for _, l := range cur.Lines[m.S:m.E] {
				after -= len(l) + 1
			}
		}
		if int64(after) > lim.maxFile || ls.bytes-before+after > lim.maxBytes {
			why := fmt.Sprintf("larger than %d bytes", lim.maxFile)
			if int64(after) <= lim.maxFile {
				why = fmt.Sprintf("unsaved text over this session's limit (%d bytes)", lim.maxBytes)
			}
			h.dropBufLocked(id, ls, m.Path)
			return &live.Msg{T: live.TLimit, Path: m.Path, Error: why}, touch
		}
		nb, err := live.Apply(cur, m)
		if err != nil {
			return &live.Msg{T: live.TResync, Path: m.Path}, touch
		}
		if b == nil {
			b = &liveBuf{}
			ls.bufs[m.Path] = b
		}
		b.buf, b.enc = nb, nil
		ls.bytes += nb.Size - before
		clean := b.clean(sha, ls.sizes[m.Path])
		switch {
		case clean && b.shown:
			b.shown = false
			h.sendLocked(id, mustJSON(live.Msg{T: live.TDrop, Path: m.Path}))
		case !clean && (!b.shown || m.T == live.TBuf):
			b.shown = true
			h.sendLocked(id, b.bufMsgLocked(m.Path))
		case !clean:
			h.sendLocked(id, mustJSON(live.Msg{T: m.T, Path: m.Path, V: m.V, S: m.S, E: m.E, Lines: m.Lines}))
		default:
			return nil, touch // clean and hidden: nothing to tell viewers
		}
		ls.seq++
		h.changedLocked(id)
		return nil, touch
	case live.TDrop:
		h.dropBufLocked(id, ls, m.Path)
		return nil, touch
	case live.TSaved:
		b := ls.bufs[m.Path]
		if b == nil || !snapshot.IsHash(m.SHA256) {
			return nil, touch
		}
		b.savedV, b.savedSHA = b.buf.V, m.SHA256
		if b.shown && b.clean(ls.files[m.Path], ls.sizes[m.Path]) {
			b.shown = false
			h.sendLocked(id, mustJSON(live.Msg{T: live.TDrop, Path: m.Path}))
			ls.seq++
			h.changedLocked(id)
		}
		return nil, touch
	case live.TPing:
		return &live.Msg{T: live.TPong}, false
	}
	return &live.Msg{T: live.TError, Error: "unknown message type"}, false
}

func (h *hub) dropBufLocked(id string, ls *liveSess, path string) {
	b := ls.bufs[path]
	if b == nil {
		return
	}
	ls.bytes -= b.buf.Size
	delete(ls.bufs, path)
	if b.shown {
		h.sendLocked(id, mustJSON(live.Msg{T: live.TDrop, Path: path}))
		ls.seq++
		h.changedLocked(id)
	}
}

// liveBuffersJSON returns buffers.json's body: the shown unsaved buffers. It is built once per
// change of the live layer and shared by every long-poll viewer asking meanwhile (each keystroke
// wakes them all).
func (h *hub) liveBuffersJSON(id string) []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	ls := h.live[id]
	if ls == nil {
		return buffersBody(0, nil)
	}
	if p := h.editors[id]; p != nil && p.closed {
		return buffersBody(ls.seq, nil)
	}
	if ls.bufJSON == nil || ls.bufJSONSeq != ls.seq {
		out := map[string]map[string]any{}
		for p, b := range ls.bufs {
			if b.shown {
				out[p] = map[string]any{"v": b.buf.V, "text": b.buf.Text()}
			}
		}
		ls.bufJSON, ls.bufJSONSeq = buffersBody(ls.seq, out), ls.seq
	}
	return ls.bufJSON
}

func buffersBody(seq int64, bufs map[string]map[string]any) []byte {
	if bufs == nil {
		bufs = map[string]map[string]any{}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.Encode(map[string]any{"seq": seq, "buffers": bufs})
	return buf.Bytes()
}

// clearLiveCursor: a cursor arrived over HTTP (PUT cursor); it is newer than the live one.
func (h *hub) clearLiveCursor(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ls := h.live[id]; ls != nil {
		ls.cursor = nil
	}
}

// ---- the editor's side ------------------------------------------------------------------------------

// liveCheck applies the server's own rules to an editor message (paths that are never shared are
// refused outright, whatever the manifest says).
func (s *Server) liveCheck(m *live.Msg) *live.Msg {
	switch m.T {
	case live.TBuf, live.TEdit, live.TDrop, live.TSaved:
		if !snapshot.ValidPath(m.Path) || s.o.Rules.Path(m.Path) != "" {
			return &live.Msg{T: live.TLimit, Path: m.Path, Error: "this file is never shared"}
		}
		if m.T == live.TEdit && (m.S < 0 || m.E < m.S) {
			return &live.Msg{T: live.TResync, Path: m.Path}
		}
	case live.TCursor:
		if m.Cursor != nil && m.Cursor.File != "" && s.o.Rules.Path(m.Cursor.File) != "" {
			m.Cursor = &store.Cursor{Private: true}
		}
	}
	return nil
}

// liveSession is the editor side of one session: the checks every message passes.
type liveSession struct {
	s   *Server
	id  string
	acc int64
	lim liveLimits
}

func (s *Server) newLiveSession(ctx context.Context, ss *store.Session) *liveSession {
	mb, mbufs, mf := s.liveLimits(ctx, ss.AccountID)
	return &liveSession{s: s, id: ss.ID, acc: ss.AccountID, lim: liveLimits{maxBytes: mb, maxBufs: mbufs, maxFile: mf}}
}

// files reads the session's current manifest, for a live layer that has none yet (outside the
// hub's lock: it reads the database).
func (l *liveSession) files() *liveManifest {
	out := &liveManifest{shas: map[string]string{}, sizes: map[string]int64{}}
	ss, err := l.s.o.Store.GetSession(context.Background(), l.id)
	if err != nil || ss.Manifest == "" {
		return out
	}
	m, _, err := l.s.manifestOf(context.Background(), ss.Manifest)
	if err != nil {
		return out
	}
	out.shas, out.sizes = manifestMaps(m.Files)
	return out
}

// handle runs one editor message. ended: the session is over (the connection closes).
func (l *liveSession) handle(ctx context.Context, m *live.Msg) (reply *live.Msg, ended bool) {
	st, _, err := l.s.hub.get(ctx, l.id)
	if err != nil {
		return &live.Msg{T: live.TError, Error: "no such session"}, true
	}
	if st.Ended || st.takenDown {
		return &live.Msg{T: live.TError, Error: "session has ended"}, true
	}
	// drop and saved only shrink the live layer (and a lost drop would leave text on screen the
	// editor took back): never rate-limited.
	if m.T != live.TPing && m.T != live.TDrop && m.T != live.TSaved {
		if ok, _ := l.s.liveRL.Allow("live:" + l.id); !ok {
			if m.T == live.TEdit || m.T == live.TBuf {
				return &live.Msg{T: live.TResync, Path: m.Path, Error: "rate limit"}, false
			}
			return nil, false // a cursor move: the next one replaces it
		}
	}
	if r := l.s.liveCheck(m); r != nil {
		return r, false
	}
	var pre *liveManifest
	if (m.T == live.TBuf || m.T == live.TEdit || m.T == live.TCursor) && l.s.hub.needsFiles(l.id) {
		pre = l.files()
	}
	reply, touch := l.s.hub.applyLive(l.id, m, l.lim, pre)
	if touch {
		if err := l.s.o.Store.Touch(ctx, l.id); err != nil && !errors.Is(err, store.ErrNotFound) {
			l.s.o.Logger.Warn("touch session", "err", err)
		}
	}
	return reply, false
}

// editorWS is GET /api/v1/sessions/{id}/ws: the editor's WebSocket. The key is in the
// Authorization header of the upgrade request (never in the URL).
func (s *Server) editorWS(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	if ss.Ended != nil {
		jsonError(w, 409, "session has ended")
		return
	}
	l := s.newLiveSession(r.Context(), ss)
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// The key in the header authenticates; browsers cannot set it, so any origin is fine.
		InsecureSkipVerify: true,
		CompressionMode:    websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(MaxLiveMessage(l.lim.maxFile))
	s.hub.liveConn(ss.ID, 1)
	defer s.hub.liveConn(ss.ID, -1)
	ctx := r.Context()
	// The key was checked once, at the upgrade; the connection may last for hours. A key revoked
	// (or an account suspended, a throwaway session ended) meanwhile closes it: the agent's
	// reconnect is then refused (401) and it stops.
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	go func() {
		t := time.NewTicker(LiveReauthEvery)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if !s.stillAuthorized(ctx, token, k) {
					c.Close(websocket.StatusCode(4401), "key revoked")
					return
				}
			}
		}
	}()
	hello, _ := json.Marshal(map[string]any{"t": "hello", "max_file_size": l.lim.maxFile, "max_bytes": l.lim.maxBytes, "max_buffers": l.lim.maxBufs})
	if err := writeWS(ctx, c, hello); err != nil {
		return
	}
	for {
		typ, data, err := c.Read(ctx)
		if err != nil {
			return
		}
		if typ != websocket.MessageText {
			c.Close(websocket.StatusUnsupportedData, "text frames only")
			return
		}
		var m live.Msg
		if err := json.Unmarshal(data, &m); err != nil {
			c.Close(websocket.StatusInvalidFramePayloadData, "bad message")
			return
		}
		reply, ended := l.handle(ctx, &m)
		if reply != nil {
			b, _ := json.Marshal(reply)
			if err := writeWS(ctx, c, b); err != nil {
				return
			}
		}
		if ended {
			c.Close(websocket.StatusCode(4409), "session has ended")
			return
		}
	}
}

// LiveReauthEvery: how often an editor WebSocket's key is checked again.
var LiveReauthEvery = 30 * time.Second

// stillAuthorized: is the token that opened an editor connection still valid for the same key?
// A database error is not a revocation (the connection stays).
func (s *Server) stillAuthorized(ctx context.Context, token string, was *store.Key) bool {
	var k *store.Key
	var err error
	switch {
	case strings.HasPrefix(token, store.DiscordPrefix):
		k, err = s.o.Store.AuthenticateDiscord(ctx, token)
	case strings.HasPrefix(token, store.TempPrefix):
		k, err = s.o.Store.AuthenticateTemp(ctx, token)
	default:
		k, err = s.o.Store.Authenticate(ctx, token)
	}
	if err != nil {
		return !errors.Is(err, store.ErrUnauthorized) && !errors.Is(err, store.ErrThrowawayEnded)
	}
	return k.AccountID == was.AccountID && k.SessionID == was.SessionID
}

// MaxLiveMessage is the largest editor message: a whole buffer of the largest file, JSON-escaped.
func MaxLiveMessage(maxFile int64) int64 {
	return 2*maxFile + 64<<10
}

func writeWS(ctx context.Context, c *websocket.Conn, b []byte) error {
	ctx, cancel := context.WithTimeout(ctx, liveWriteTimeout)
	defer cancel()
	return c.Write(ctx, websocket.MessageText, b)
}

// editorLive is POST /api/v1/sessions/{id}/live: the same messages over plain HTTP, for an editor
// whose WebSocket is blocked (a proxy). Body {"msgs": [...]}; answer {"replies": [...]}.
func (s *Server) editorLive(w http.ResponseWriter, r *http.Request, k *store.Key) {
	ss := s.ownSession(w, r, k)
	if ss == nil {
		return
	}
	if ss.Ended != nil {
		jsonError(w, 409, "session has ended")
		return
	}
	// One token per request too (the messages in it pay their own): an editor polling with empty
	// batches is bounded by the same per-session limit.
	if ok, retry := s.liveRL.Allow("live:" + ss.ID); !ok {
		tooMany(w, retry, "live rate limit for this session")
		return
	}
	l := s.newLiveSession(r.Context(), ss)
	var req struct {
		Msgs []live.Msg `json:"msgs"`
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 4*MaxLiveMessage(l.lim.maxFile)))
	if err := dec.Decode(&req); err != nil {
		jsonError(w, 400, "bad request: "+err.Error())
		return
	}
	if len(req.Msgs) > 1000 {
		jsonError(w, 413, "too many messages in one batch")
		return
	}
	s.hub.liveConn(ss.ID, 1)
	defer s.hub.liveConn(ss.ID, -1)
	replies := []live.Msg{}
	for i := range req.Msgs {
		reply, ended := l.handle(r.Context(), &req.Msgs[i])
		if ended {
			jsonError(w, 409, "session has ended")
			return
		}
		if reply != nil {
			replies = append(replies, *reply)
		}
	}
	writeJSON(w, 200, map[string]any{"replies": replies})
}

// ---- the viewers' side ------------------------------------------------------------------------------

// liveWS is GET /live/{id}/ws: the viewer's WebSocket (public, read-only, like live.json). The
// first message is the state, then every unsaved buffer; afterwards each change as it happens.
func (s *Server) liveWS(w http.ResponseWriter, r *http.Request) {
	s.serveLiveWS(w, r, false)
}

func (s *Server) serveLiveWS(w http.ResponseWriter, r *http.Request, viaRelay bool) {
	publicHeaders(w)
	id := r.PathValue("id")
	if !validSessionID(id) {
		jsonError(w, 404, "no such session")
		return
	}
	st, _, err := s.hub.get(r.Context(), id)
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
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // public-by-link data, readable from any origin (like CORS *)
		// No compression: context takeover costs a fixed ~1.2 MB flate writer per viewer (a
		// thousand viewers: over a gigabyte), and every viewer would compress the same message
		// again. Edits are small; whole buffers are sent once per viewer.
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		return
	}
	defer c.CloseNow()
	c.SetReadLimit(4 << 10)
	ctx := c.CloseRead(r.Context()) // viewers send nothing; this notices them leaving
	sb := s.hub.subscribe(id, st)
	defer s.hub.unsubscribe(id, sb)
	ping := time.NewTicker(viewerPingEvery)
	defer ping.Stop()
	for {
		select {
		case b, ok := <-sb.ch:
			if !ok {
				if sb.overflow {
					c.Close(websocket.StatusCode(4008), "too far behind; reconnect")
				} else {
					c.Close(websocket.StatusNormalClosure, "")
				}
				return
			}
			if string(b) == string(reloadMsg) {
				nst, _, err := s.hub.wake(ctx, id)
				switch {
				case err != nil:
					c.Close(websocket.StatusCode(4404), "no such session")
					return
				case nst.takenDown:
					c.Close(websocket.StatusCode(4451), "taken down")
					return
				}
				b = stateMsg(nst)
				if err := writeWS(ctx, c, b); err != nil {
					return
				}
				if nst.Ended {
					c.Close(websocket.StatusNormalClosure, "")
					return
				}
				continue
			}
			if err := writeWS(ctx, c, b); err != nil {
				return
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, liveWriteTimeout)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// buffersJSON is GET /live/{id}/buffers.json: the unsaved buffers' texts, for viewers that read
// live.json (long-poll, SSE) instead of the WebSocket.
func (s *Server) buffersJSON(w http.ResponseWriter, r *http.Request) {
	s.serveBuffersJSON(w, r, false)
}

func (s *Server) serveBuffersJSON(w http.ResponseWriter, r *http.Request, viaRelay bool) {
	publicHeaders(w)
	id := r.PathValue("id")
	if !validSessionID(id) {
		jsonError(w, 404, "no such session")
		return
	}
	st, _, err := s.hub.get(r.Context(), id)
	if err != nil || (st.discord && !viaRelay) {
		jsonError(w, 404, "no such session")
		return
	}
	if st.takenDown {
		jsonError(w, 451, "this session was taken down by the server operator")
		return
	}
	body := s.hub.liveBuffersJSON(id)
	if st.Ended {
		body = buffersBody(0, nil)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	w.Write(body)
}

// liveAfter parses ?lafter= (the live counter the viewer has); -1 when absent.
func liveAfter(r *http.Request) int64 {
	v, err := strconv.ParseInt(r.URL.Query().Get("lafter"), 10, 64)
	if err != nil {
		return -1
	}
	return v
}

func liveSeq(st LiveState) int64 {
	if st.Live == nil {
		return 0
	}
	return st.Live.Seq
}

// liveCoalesce: how long a long-poll or SSE answer waits after a live-only change (typing, the
// cursor) for more of them.
const liveCoalesce = 80 * time.Millisecond

func coalesce(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
