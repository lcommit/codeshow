// Package agent is `codeshow agent`: the helper the Neovim plugin starts (one per Neovim) to send
// live typing and the live cursor over ONE authenticated WebSocket (D190–D199). Neovim has no
// WebSocket or TLS client of its own.
//
// It talks to the plugin as JSON lines on stdin/stdout. The key arrives on stdin (memory only,
// never in argv, the environment, a file, a URL or a log). Every unsaved edit is checked for
// secrets here, BEFORE anything is queued: a hit holds that buffer back (the plugin shows the
// notice; viewers keep the saved version). It batches, applies backpressure (a slow link gets
// whole buffers instead of a backlog of edits), reconnects with backoff, and falls back to
// plain HTTP batches when the WebSocket cannot be established (a proxy).
//
// Plugin → agent (op): connect {server, session, key, secret_check, allowed}, disconnect,
// buf {path, v, lines}, edit {path, v, s, e, lines}, drop {path}, saved {path, sha256},
// cursor {cursor}, allow {path, fps}.
// Agent → plugin (ev): ready, status {mode, err}, held {path, hits, fps}, released {path},
// resync {path}, limit {path, error}, ended {error}.
package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/lcommit/codeshow/internal/exclude"
	"github.com/lcommit/codeshow/internal/live"
	"github.com/lcommit/codeshow/internal/secrets"
	"github.com/lcommit/codeshow/internal/snapshot"
)

// In is one message from the plugin.
type In struct {
	Op          string              `json:"op"`
	Server      string              `json:"server,omitempty"`
	Session     string              `json:"session,omitempty"`
	Key         string              `json:"key,omitempty"`
	SecretCheck string              `json:"secret_check,omitempty"`
	Allowed     map[string][]string `json:"allowed,omitempty"`
	Path        string              `json:"path,omitempty"`
	V           int64               `json:"v,omitempty"`
	S           int                 `json:"s,omitempty"`
	E           int                 `json:"e,omitempty"`
	Lines       []string            `json:"lines,omitempty"`
	SHA256      string              `json:"sha256,omitempty"`
	FPs         []string            `json:"fps,omitempty"`
	Cursor      *live.Cursor        `json:"cursor,omitempty"`
	HTTPOnly    bool                `json:"http_only,omitempty"` // tests: pretend the WebSocket is blocked
}

// Out is one event for the plugin.
type Out struct {
	Ev    string       `json:"ev"`
	Mode  string       `json:"mode,omitempty"`
	Err   string       `json:"err,omitempty"`
	Path  string       `json:"path,omitempty"`
	Hits  []secretsHit `json:"hits,omitempty"`
	FPs   []string     `json:"fps,omitempty"`
	Error string       `json:"error,omitempty"`
	Sent  int64        `json:"sent,omitempty"`
}

type secretsHit struct {
	Line int    `json:"line"`
	Name string `json:"name"`
}

// Connection modes reported to the plugin.
const (
	ModeConnecting  = "connecting"
	ModeWS          = "ws"
	ModeHTTP        = "http"        // the WebSocket is blocked; batches over plain HTTP
	ModeOffline     = "offline"     // the server is unreachable; retrying with backoff
	ModeUnavailable = "unavailable" // the server has no live endpoint (older server): the plugin uses its own HTTP path
	ModeEnded       = "ended"
)

// Limits on what the agent queues (backpressure).
const (
	maxQueue      = 512     // messages
	maxQueueBytes = 8 << 20 // bytes of edit lines
	scanWhole     = 512 << 10
	batchEvery    = 100 * time.Millisecond // HTTP fallback: one batch at most this often
)

type abuf struct {
	b        *live.Buffer
	held     bool
	tooBig   bool
	needFull bool // the server does not have this buffer: send it whole next
}

// Agent is one running agent.
type Agent struct {
	out   io.Writer
	outMu sync.Mutex
	rules *exclude.Rules
	// Dialer settings (tests).
	HTTPClient *http.Client

	mu        sync.Mutex
	cond      *sync.Cond
	server    string
	session   string
	key       string
	secretOff bool
	httpOnly  bool
	gen       int // bumped on connect/disconnect: the connection loop of an older gen stops
	bufs      map[string]*abuf
	allowed   map[string]map[string]bool
	queue     []live.Msg
	qbytes    int
	cursor    *live.Cursor // the latest cursor not yet sent
	mode      string
	maxFile   int64
	resyncs   map[string][]time.Time
	closed    bool
	// sent counts messages delivered (tests and :Codeshow status).
	sent int64
}

// New returns an agent writing events to out.
func New(out io.Writer) *Agent {
	a := &Agent{out: out, rules: exclude.Default(), bufs: map[string]*abuf{}, allowed: map[string]map[string]bool{},
		resyncs: map[string][]time.Time{}, HTTPClient: &http.Client{Timeout: 20 * time.Second}}
	a.cond = sync.NewCond(&a.mu)
	return a
}

func (a *Agent) emit(o Out) {
	b, _ := json.Marshal(o)
	a.outMu.Lock()
	defer a.outMu.Unlock()
	a.out.Write(append(b, '\n'))
}

// Run reads the plugin's messages until stdin closes.
func (a *Agent) Run(in io.Reader) error {
	a.emit(Out{Ev: "ready"})
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	for sc.Scan() {
		var m In
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			a.emit(Out{Ev: "error", Error: "bad message from the plugin"})
			continue
		}
		a.Handle(&m)
	}
	a.mu.Lock()
	a.closed = true
	a.gen++
	a.cond.Broadcast()
	a.mu.Unlock()
	return sc.Err()
}

// Handle applies one plugin message.
func (a *Agent) Handle(m *In) {
	a.mu.Lock()
	defer a.mu.Unlock()
	switch m.Op {
	case "connect":
		if m.Session != a.session || m.Server != a.server {
			a.bufs = map[string]*abuf{}
			a.allowed = map[string]map[string]bool{}
			a.queue, a.qbytes, a.cursor = nil, 0, nil
		}
		a.server, a.session, a.key = strings.TrimRight(m.Server, "/"), m.Session, m.Key
		a.secretOff = m.SecretCheck == "off"
		a.httpOnly = m.HTTPOnly
		for p, fps := range m.Allowed {
			a.allowLocked(p, fps)
		}
		a.gen++
		a.mode = ""
		a.cond.Broadcast()
		if a.server != "" && a.session != "" && a.key != "" {
			go a.loop(a.gen)
		}
	case "disconnect":
		a.gen++
		a.key, a.session = "", ""
		a.bufs = map[string]*abuf{}
		a.queue, a.qbytes, a.cursor = nil, 0, nil
		a.cond.Broadcast()
	case "allow":
		a.allowLocked(m.Path, m.FPs)
		if b := a.bufs[m.Path]; b != nil && b.held {
			a.checkLocked(m.Path, b, nil)
		}
	case "buf", "edit":
		a.editLocked(m)
	case "drop":
		if b := a.bufs[m.Path]; b != nil {
			delete(a.bufs, m.Path)
			a.dropQueuedLocked(m.Path) // its queued edits never leave (unshared, typing off)
			a.enqueueLocked(live.Msg{T: live.TDrop, Path: m.Path})
		}
	case "saved":
		if b := a.bufs[m.Path]; b != nil && !b.held && !b.tooBig && snapshot.IsHash(m.SHA256) {
			a.enqueueLocked(live.Msg{T: live.TSaved, Path: m.Path, SHA256: m.SHA256})
		}
	case "cursor":
		c := m.Cursor
		if c != nil && c.File != "" && (a.rules.Path(c.File) != "" || !snapshot.ValidPath(c.File)) {
			c = &live.Cursor{Private: true}
		}
		if c == nil {
			c = &live.Cursor{}
		}
		a.cursor = c
		a.cond.Broadcast()
	default:
		a.emit(Out{Ev: "error", Error: "unknown op " + m.Op})
	}
}

func (a *Agent) allowLocked(path string, fps []string) {
	if path == "" {
		return
	}
	if a.allowed[path] == nil {
		a.allowed[path] = map[string]bool{}
	}
	for _, fp := range fps {
		a.allowed[path][fp] = true
	}
}

// editLocked applies a buffer change to the agent's copy, checks it for secrets, then queues it.
func (a *Agent) editLocked(m *In) {
	if !snapshot.ValidPath(m.Path) || a.rules.Path(m.Path) != "" {
		return // never streamed, whatever the plugin says
	}
	msg := live.Msg{T: live.TBuf, Path: m.Path, V: m.V, S: m.S, E: m.E, Lines: m.Lines}
	if m.Op == "edit" {
		msg.T = live.TEdit
	}
	b := a.bufs[m.Path]
	var cur *live.Buffer
	if b != nil {
		cur = b.b
	}
	nb, err := live.Apply(cur, &msg)
	if err != nil {
		a.emit(Out{Ev: "resync", Path: m.Path}) // the plugin sends the buffer whole
		return
	}
	if b == nil {
		b = &abuf{needFull: true}
		a.bufs[m.Path] = b
	}
	if msg.T == live.TBuf {
		b.needFull = true
	}
	b.b = nb
	if a.maxFile > 0 && int64(nb.Size) > a.maxFile {
		if !b.tooBig {
			b.tooBig = true
			a.enqueueLocked(live.Msg{T: live.TDrop, Path: m.Path})
			a.emit(Out{Ev: "limit", Path: m.Path, Error: fmt.Sprintf("larger than %d bytes: its unsaved text is not shown live", a.maxFile)})
		}
		return
	}
	if b.tooBig {
		b.tooBig, b.needFull = false, true
	}
	if !a.checkLocked(m.Path, b, &msg) {
		return
	}
	if b.needFull {
		a.queueFullLocked(m.Path, b)
		return
	}
	a.enqueueLocked(msg)
}

// checkLocked runs the secret check on a changed buffer. It returns true when the change may be
// sent. A held buffer is checked whole; a big one is otherwise checked around the change only
// (tokens are one line; a private key block's first line is itself a hit).
func (a *Agent) checkLocked(path string, b *abuf, msg *live.Msg) bool {
	if a.secretOff {
		if b.held {
			b.held, b.needFull = false, true
			a.emit(Out{Ev: "released", Path: path})
			if msg == nil {
				a.queueFullLocked(path, b)
			}
		}
		return true
	}
	var text []byte
	lineBase := 0
	if b.held || msg == nil || msg.T == live.TBuf || b.b.Size <= scanWhole || b.needFull {
		text = []byte(b.b.Text())
	} else {
		from := max(0, msg.S-3)
		to := min(len(b.b.Lines), msg.S+len(msg.Lines)+3)
		text = []byte(strings.Join(b.b.Lines[from:to], "\n") + "\n")
		lineBase = from
	}
	hits, fps := secrets.ScanFP(text)
	var bad []secretsHit
	var badFP []string
	ok := a.allowed[path]
	if len(hits) > 0 {
		for fp := range fps {
			if !ok[fp] {
				badFP = append(badFP, fp)
			}
		}
		if len(badFP) > 0 {
			for _, h := range hits {
				bad = append(bad, secretsHit{Line: h.Line + lineBase, Name: h.Name})
			}
		}
	}
	if len(badFP) > 0 {
		if !b.held {
			b.held = true
			a.dropQueuedLocked(path) // nothing queued for it may leave now
			a.enqueueLocked(live.Msg{T: live.TDrop, Path: path})
		}
		// Every new hit is reported (the plugin announces a new one once).
		a.emit(Out{Ev: "held", Path: path, Hits: bad, FPs: badFP})
		return false
	}
	if b.held {
		b.held, b.needFull = false, true
		a.emit(Out{Ev: "released", Path: path})
		if msg == nil {
			a.queueFullLocked(path, b)
		}
	}
	return true
}

func (a *Agent) queueFullLocked(path string, b *abuf) {
	a.dropQueuedLocked(path)
	b.needFull = false
	a.enqueueLocked(live.Msg{T: live.TBuf, Path: path, V: b.b.V, Lines: append([]string(nil), b.b.Lines...)})
}

// dropQueuedLocked removes the queued buffer messages of path (a whole buffer replaces them).
func (a *Agent) dropQueuedLocked(path string) {
	out := a.queue[:0]
	for _, q := range a.queue {
		if (q.T == live.TBuf || q.T == live.TEdit || q.T == live.TSaved) && q.Path == path {
			a.qbytes -= live.EditSize(&q)
			continue
		}
		out = append(out, q)
	}
	a.queue = out
}

// enqueueLocked queues a message; past the limits the backlog is replaced by whole buffers
// (backpressure: a slow link gets the latest text, not every keystroke).
func (a *Agent) enqueueLocked(m live.Msg) {
	a.queue = append(a.queue, m)
	a.qbytes += live.EditSize(&m)
	if len(a.queue) > maxQueue || a.qbytes > maxQueueBytes {
		a.compactLocked()
	}
	a.cond.Broadcast()
}

func (a *Agent) compactLocked() {
	var keep []live.Msg
	for _, q := range a.queue {
		if q.T != live.TBuf && q.T != live.TEdit && q.T != live.TSaved {
			keep = append(keep, q)
		}
	}
	a.queue, a.qbytes = keep, 0
	for p, b := range a.bufs {
		if !b.held && !b.tooBig {
			b.needFull = false
			m := live.Msg{T: live.TBuf, Path: p, V: b.b.V, Lines: append([]string(nil), b.b.Lines...)}
			a.queue = append(a.queue, m)
			a.qbytes += live.EditSize(&m)
		}
	}
}

// take waits for something to send (or gen to change) and returns it.
func (a *Agent) take(gen int, wait bool) ([]live.Msg, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for wait && a.gen == gen && len(a.queue) == 0 && a.cursor == nil {
		a.cond.Wait()
	}
	if a.gen != gen {
		return nil, false
	}
	out := a.queue
	a.queue, a.qbytes = nil, 0
	if a.cursor != nil {
		out = append(out, live.Msg{T: live.TCursor, Cursor: a.cursor})
		a.cursor = nil
	}
	return out, true
}

// requeue puts messages back at the front (a send failed).
func (a *Agent) requeue(gen int, ms []live.Msg) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gen != gen {
		return
	}
	for _, m := range ms {
		if m.T == live.TCursor && a.cursor == nil {
			a.cursor = m.Cursor
		}
	}
	var keep []live.Msg
	for _, m := range ms {
		if m.T != live.TCursor {
			keep = append(keep, m)
		}
	}
	a.queue = append(keep, a.queue...)
	// After a reconnect the server has nothing: every buffer goes whole anyway.
}

// resetForReconnect: a new connection starts from nothing on the server: whole buffers. The
// cursor is not replayed: while the agent was away the plugin sent cursors over its own HTTP path,
// so the last one this agent sent may be older than what the server shows. The plugin sends a
// fresh one on every "status" ws/http event.
func (a *Agent) resetForReconnect(gen int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gen != gen {
		return
	}
	var keep []live.Msg
	for _, q := range a.queue {
		if q.T == live.TDrop {
			keep = append(keep, q)
		}
	}
	a.queue, a.qbytes = keep, 0
	for p, b := range a.bufs {
		if !b.held && !b.tooBig {
			b.needFull = false
			a.queue = append(a.queue, live.Msg{T: live.TBuf, Path: p, V: b.b.V, Lines: append([]string(nil), b.b.Lines...)})
		}
	}
	a.cond.Broadcast()
}

func (a *Agent) setMode(gen int, mode, err string) {
	a.setModeAlways(gen, mode, err, false)
}

// setModeAlways reports the mode; always: even when unchanged (a new connection in the same mode:
// the plugin re-sends its cursor then).
func (a *Agent) setModeAlways(gen int, mode, err string, always bool) {
	a.mu.Lock()
	if a.gen != gen || (a.mode == mode && !always) {
		a.mu.Unlock()
		return
	}
	a.mode = mode
	a.mu.Unlock()
	a.emit(Out{Ev: "status", Mode: mode, Err: err})
}

func (a *Agent) creds(gen int) (server, session, key string, httpOnly, ok bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.server, a.session, a.key, a.httpOnly, a.gen == gen && !a.closed
}

// handleReply acts on a server message. It returns false when the session is over.
func (a *Agent) handleReply(gen int, m *live.Msg) bool {
	switch m.T {
	case "hello":
	case live.TResync:
		a.mu.Lock()
		if a.gen != gen {
			a.mu.Unlock()
			return true
		}
		b := a.bufs[m.Path]
		if b != nil && !b.held && !b.tooBig {
			// A repeated resync (the file is not in the manifest yet): wait a little.
			now := time.Now()
			rs := append(a.resyncs[m.Path], now)
			for len(rs) > 0 && now.Sub(rs[0]) > 2*time.Second {
				rs = rs[1:]
			}
			a.resyncs[m.Path] = rs
			if len(rs) > 3 {
				b.needFull = true // sent whole with its next change
			} else {
				a.queueFullLocked(m.Path, b)
			}
		}
		a.mu.Unlock()
	case live.TLimit:
		a.mu.Lock()
		if b := a.bufs[m.Path]; b != nil && !b.tooBig {
			b.tooBig = true
			a.mu.Unlock()
			a.emit(Out{Ev: "limit", Path: m.Path, Error: m.Error})
		} else {
			a.mu.Unlock()
		}
	case live.TError:
		if m.Error == "session has ended" || m.Error == "no such session" {
			a.setMode(gen, ModeEnded, m.Error)
			a.emit(Out{Ev: "ended", Error: m.Error})
			return false
		}
	}
	return true
}

// loop keeps the connection: WebSocket first, else HTTP batches, with backoff.
func (a *Agent) loop(gen int) {
	a.setMode(gen, ModeConnecting, "")
	backoff := 500 * time.Millisecond
	wsBlockedUntil := time.Time{}
	for {
		server, session, key, httpOnly, ok := a.creds(gen)
		if !ok {
			return
		}
		var err error
		var permanent bool
		started := time.Now()
		if !httpOnly && time.Now().After(wsBlockedUntil) {
			err, permanent = a.runWS(gen, server, session, key)
			if err == nil || permanent {
				if permanent {
					return
				}
				backoff = 500 * time.Millisecond
				continue
			}
			if !errors.Is(err, errUpgrade) {
				a.setMode(gen, ModeOffline, err.Error())
				goto wait
			}
			wsBlockedUntil = time.Now().Add(2 * time.Minute) // a proxy in the way: plain HTTP for a while
		}
		err, permanent = a.runHTTP(gen, server, session, key, wsBlockedUntil, httpOnly)
		if permanent {
			return
		}
		if err == nil {
			backoff = 500 * time.Millisecond
			continue
		}
		a.setMode(gen, ModeOffline, err.Error())
	wait:
		if time.Since(started) > 30*time.Second {
			backoff = 500 * time.Millisecond
		}
		d := time.Duration(float64(backoff) * (0.8 + 0.4*rand.Float64()))
		backoff = min(backoff*2, 10*time.Second)
		if !a.sleep(gen, d) {
			return
		}
	}
}

func (a *Agent) sleep(gen int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if _, _, _, _, ok := a.creds(gen); !ok {
			return false
		}
		time.Sleep(min(100*time.Millisecond, time.Until(deadline)))
	}
	_, _, _, _, ok := a.creds(gen)
	return ok
}

var errUpgrade = errors.New("the WebSocket could not be established")

// DialTimeout: how long the WebSocket upgrade may take (a real one takes milliseconds).
var DialTimeout = 6 * time.Second

func (a *Agent) dialTimeout() time.Duration { return DialTimeout }

// healthy: does the server answer GET /healthz over plain HTTP (within 5 s)?
func (a *Agent) healthy(server string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", server+"/healthz", nil)
	if err != nil {
		return false
	}
	res, err := a.HTTPClient.Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(res.Body, 1024))
	res.Body.Close()
	return res.StatusCode == 200
}

func wsURL(server, session string) (string, error) {
	u, err := url.Parse(server + "/api/v1/sessions/" + session + "/ws")
	if err != nil {
		return "", err
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("unsupported server address")
	}
	return u.String(), nil
}

// statusErr describes a refused upgrade or request; permanent ones stop the agent.
func (a *Agent) refused(gen int, status int, body []byte) (error, bool) {
	var e struct {
		Error string `json:"error"`
	}
	json.Unmarshal(body, &e)
	switch {
	case status == 404 && e.Error == "no such API endpoint":
		a.setMode(gen, ModeUnavailable, "the server has no live endpoint (older server)")
		return errors.New("unavailable"), true
	case status == 401 || status == 403 || status == 404 || status == 409 || status == 451:
		msg := e.Error
		if msg == "" {
			msg = http.StatusText(status)
		}
		a.setMode(gen, ModeEnded, msg)
		a.emit(Out{Ev: "ended", Error: msg})
		return errors.New(msg), true
	}
	return fmt.Errorf("HTTP %d", status), false
}

func (a *Agent) runWS(gen int, server, session, key string) (error, bool) {
	u, err := wsURL(server, session)
	if err != nil {
		return err, true
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dctx, dcancel := context.WithTimeout(ctx, a.dialTimeout())
	h := http.Header{}
	h.Set("Authorization", "Bearer "+key)
	h.Set("User-Agent", "codeshow-agent")
	c, res, err := websocket.Dial(dctx, u, &websocket.DialOptions{HTTPHeader: h, HTTPClient: a.HTTPClient, CompressionMode: websocket.CompressionDisabled})
	dcancel()
	if err != nil {
		if res != nil {
			body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
			if res.StatusCode != 101 {
				if e, perm := a.refused(gen, res.StatusCode, body); perm {
					return e, true
				}
			}
			return errUpgrade, false // a proxy answered, but not with a WebSocket
		}
		if strings.Contains(err.Error(), "connection refused") || strings.Contains(err.Error(), "no such host") {
			return errors.New("server unreachable"), false
		}
		var ne interface{ Timeout() bool }
		if errors.As(err, &ne) || errors.Is(err, context.DeadlineExceeded) {
			// No answer to the upgrade. If plain HTTP gets through, something in between holds
			// WebSocket upgrades (a proxy that does not pass them): use HTTP batches.
			if a.healthy(server) {
				return errUpgrade, false
			}
			return errors.New("server unreachable"), false
		}
		return errUpgrade, false
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	a.resetForReconnect(gen)
	a.setModeAlways(gen, ModeWS, "", true)
	done := make(chan error, 2)
	ended := make(chan struct{})
	go func() {
		for {
			_, data, err := c.Read(ctx)
			if err != nil {
				if websocket.CloseStatus(err) == 4409 {
					close(ended)
				}
				done <- err
				cancel()
				return
			}
			var m live.Msg
			if json.Unmarshal(data, &m) != nil {
				continue
			}
			if m.T == "hello" {
				var h struct {
					MaxFileSize int64 `json:"max_file_size"`
				}
				json.Unmarshal(data, &h)
				a.SetMaxFile(h.MaxFileSize)
				continue
			}
			if !a.handleReply(gen, &m) {
				close(ended)
				done <- errors.New("ended")
				cancel()
				return
			}
		}
	}()
	go func() {
		// Wake take() when the reader stops, so the writer notices.
		<-ctx.Done()
		a.mu.Lock()
		a.cond.Broadcast()
		a.mu.Unlock()
	}()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	go func() {
		for {
			select {
			case <-ping.C:
				pctx, pc := context.WithTimeout(ctx, 10*time.Second)
				err := c.Ping(pctx)
				pc()
				if err != nil {
					done <- err
					cancel()
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case err := <-done:
			select {
			case <-ended:
				a.setMode(gen, ModeEnded, "session has ended")
				a.emit(Out{Ev: "ended", Error: "session has ended"})
				return err, true
			default:
			}
			if _, _, _, _, ok := a.creds(gen); !ok {
				return nil, true
			}
			return fmt.Errorf("connection lost: %v", err), false
		default:
		}
		msgs, ok := a.takeCtx(gen, ctx)
		if !ok {
			if _, _, _, _, still := a.creds(gen); !still {
				c.Close(websocket.StatusNormalClosure, "")
				return nil, true
			}
			continue
		}
		for i, m := range msgs {
			b, _ := json.Marshal(m)
			wctx, wc := context.WithTimeout(ctx, 15*time.Second)
			err := c.Write(wctx, websocket.MessageText, b)
			wc()
			if err != nil {
				a.requeue(gen, msgs[i:])
				return fmt.Errorf("connection lost: %v", err), false
			}
			a.mu.Lock()
			a.sent++
			a.mu.Unlock()
		}
	}
}

// takeCtx is take that also returns when ctx is done.
func (a *Agent) takeCtx(gen int, ctx context.Context) ([]live.Msg, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.gen == gen && len(a.queue) == 0 && a.cursor == nil && ctx.Err() == nil {
		a.cond.Wait()
	}
	if a.gen != gen || ctx.Err() != nil {
		return nil, false
	}
	out := a.queue
	a.queue, a.qbytes = nil, 0
	if a.cursor != nil {
		out = append(out, live.Msg{T: live.TCursor, Cursor: a.cursor})
		a.cursor = nil
	}
	return out, true
}

// runHTTP sends batches over POST …/live until the WebSocket is worth trying again.
func (a *Agent) runHTTP(gen int, server, session, key string, until time.Time, httpOnly bool) (error, bool) {
	post := func(msgs []live.Msg) (int, error) {
		if msgs == nil {
			msgs = []live.Msg{}
		}
		body, _ := json.Marshal(map[string]any{"msgs": msgs})
		req, err := http.NewRequest("POST", server+"/api/v1/sessions/"+session+"/live", bytes.NewReader(body))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "codeshow-agent")
		res, err := a.HTTPClient.Do(req)
		if err != nil {
			return 0, errors.New("server unreachable")
		}
		defer res.Body.Close()
		rb, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		if res.StatusCode != 200 {
			if e, perm := a.refused(gen, res.StatusCode, rb); perm {
				return res.StatusCode, e
			}
			return res.StatusCode, fmt.Errorf("HTTP %d", res.StatusCode)
		}
		var out struct {
			Replies []live.Msg `json:"replies"`
		}
		json.Unmarshal(rb, &out)
		for i := range out.Replies {
			if !a.handleReply(gen, &out.Replies[i]) {
				return 409, errors.New("ended")
			}
		}
		return 200, nil
	}
	if st, err := post(nil); err != nil {
		if st == 404 || st == 401 || st == 403 || st == 409 || st == 451 {
			return err, true
		}
		return err, false
	}
	a.resetForReconnect(gen)
	a.setModeAlways(gen, ModeHTTP, "", true)
	for {
		if !httpOnly && time.Now().After(until) {
			return nil, false // try the WebSocket again
		}
		msgs, ok := a.take(gen, false)
		if !ok {
			return nil, true
		}
		if len(msgs) == 0 {
			if !a.sleep(gen, batchEvery) {
				return nil, true
			}
			continue
		}
		st, err := post(msgs)
		if err != nil {
			if st == 404 || st == 401 || st == 403 || st == 409 || st == 451 {
				return err, true
			}
			a.requeue(gen, msgs)
			return err, false
		}
		a.mu.Lock()
		a.sent += int64(len(msgs))
		a.mu.Unlock()
		if !a.sleep(gen, batchEvery) {
			return nil, true
		}
	}
}

// Sent is how many messages reached the server (tests).
func (a *Agent) Sent() int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sent
}

// Mode is the connection mode (tests).
func (a *Agent) Mode() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.mode
}

// SetMaxFile sets the largest buffer streamed (bytes; 0 = no limit beyond the server's).
func (a *Agent) SetMaxFile(n int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.maxFile = n
}
