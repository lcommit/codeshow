package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lcommit/codeshow/internal/live"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// world: a real server with a session sharing main.go and config.py.
type world struct {
	t     *testing.T
	st    *store.Store
	ts    *httptest.Server
	key   string
	id    string
	front http.Handler // what the test server serves (the codeshow handler, or a proxy in front of it)
	logs  *bytes.Buffer
}

func newWorld(t *testing.T, wrapFront func(http.Handler) http.Handler) *world {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	st.EnsureAdmin(ctx)
	key, _, err := st.CreateKey(ctx, 1, "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, st: st, key: key, logs: &bytes.Buffer{}}
	srv := server.New(server.Options{Store: st, PublicURL: "https://example.test/"})
	h := srv.Handler(false)
	if wrapFront != nil {
		h = wrapFront(h)
	}
	w.ts = httptest.NewServer(h)
	t.Cleanup(w.ts.Close)
	w.id = w.startSession()
	return w
}

func (w *world) do(method, path string, body any) map[string]any {
	w.t.Helper()
	var rd io.Reader
	if b, ok := body.([]byte); ok {
		rd = bytes.NewReader(b)
	} else if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, w.ts.URL+path, rd)
	req.Header.Set("Authorization", "Bearer "+w.key)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer res.Body.Close()
	out := map[string]any{}
	json.NewDecoder(res.Body).Decode(&out)
	if res.StatusCode >= 300 {
		w.t.Fatalf("%s %s: %d %v", method, path, res.StatusCode, out)
	}
	return out
}

func (w *world) startSession() string {
	id := w.do("POST", "/api/v1/sessions", map[string]string{"title": "t"})["id"].(string)
	a, b := []byte("package main\n"), []byte("x = 1\n")
	var fr bytes.Buffer
	for _, x := range [][]byte{a, b} {
		fmt.Fprintf(&fr, "%s %d\n", snapshot.Hash(x), len(x))
		fr.Write(x)
	}
	w.do("POST", "/api/v1/blobs", fr.Bytes())
	w.do("PUT", "/api/v1/sessions/"+id+"/manifest", map[string]any{"files": []snapshot.File{
		{Path: "main.go", SHA256: snapshot.Hash(a), Size: int64(len(a))},
		{Path: "config.py", SHA256: snapshot.Hash(b), Size: int64(len(b))},
	}})
	return id
}

// viewer is a WebSocket viewer collecting every message.
type viewer struct {
	mu   sync.Mutex
	msgs []map[string]any
	raw  bytes.Buffer
}

func (w *world) viewer() *viewer {
	w.t.Helper()
	c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(w.ts.URL, "http")+"/live/"+w.id+"/ws", nil)
	if err != nil {
		w.t.Fatal(err)
	}
	c.SetReadLimit(64 << 20)
	w.t.Cleanup(func() { c.CloseNow() })
	v := &viewer{}
	go func() {
		for {
			_, b, err := c.Read(context.Background())
			if err != nil {
				return
			}
			m := map[string]any{}
			json.Unmarshal(b, &m)
			v.mu.Lock()
			v.msgs = append(v.msgs, m)
			v.raw.Write(b)
			v.mu.Unlock()
		}
	}()
	return v
}

// wait until f (over the messages so far) is true.
func (v *viewer) wait(t *testing.T, what string, f func(ms []map[string]any) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		v.mu.Lock()
		ok := f(v.msgs)
		v.mu.Unlock()
		if ok {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	t.Fatalf("viewer: no %s; got %v", what, v.msgs)
}

func (v *viewer) contains(s string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return bytes.Contains(v.raw.Bytes(), []byte(s))
}

func hasLines(path string, want string) func([]map[string]any) bool {
	return func(ms []map[string]any) bool {
		for _, m := range ms {
			if m["path"] == path && (m["t"] == "buf" || m["t"] == "edit") {
				if strings.Contains(fmt.Sprint(m["lines"]), want) {
					return true
				}
			}
		}
		return false
	}
}

// events collects the agent's output lines.
type events struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (e *events) Write(p []byte) (int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.buf.Write(p)
}

func (e *events) list() []Out {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []Out
	sc := bufio.NewScanner(bytes.NewReader(e.buf.Bytes()))
	for sc.Scan() {
		var o Out
		json.Unmarshal(sc.Bytes(), &o)
		out = append(out, o)
	}
	return out
}

func (e *events) wait(t *testing.T, what string, f func(Out) bool) Out {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		for _, o := range e.list() {
			if f(o) {
				return o
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("agent: no %s; events %+v", what, e.list())
	return Out{}
}

func mode(m string) func(Out) bool {
	return func(o Out) bool { return o.Ev == "status" && o.Mode == m }
}

func startAgent(t *testing.T, w *world, extra ...func(*In)) (*Agent, *events) {
	ev := &events{}
	a := New(ev)
	c := &In{Op: "connect", Server: w.ts.URL, Session: w.id, Key: w.key, SecretCheck: "ask"}
	for _, f := range extra {
		f(c)
	}
	a.Handle(c)
	t.Cleanup(func() { a.Handle(&In{Op: "disconnect"}) })
	return a, ev
}

func TestAgentTypingReachesViewers(t *testing.T) {
	w := newWorld(t, nil)
	v := w.viewer()
	a, ev := startAgent(t, w)
	ev.wait(t, "ws mode", mode(ModeWS))
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"package main", ""}})
	a.Handle(&In{Op: "edit", Path: "main.go", V: 2, S: 1, E: 2, Lines: []string{"func main() {}"}})
	v.wait(t, "typed text", hasLines("main.go", "func main() {}"))
	a.Handle(&In{Op: "cursor", Cursor: &live.Cursor{File: "main.go", Line: 2, Col: 3, Top: 1, Bottom: 2}})
	v.wait(t, "cursor", func(ms []map[string]any) bool {
		for _, m := range ms {
			if m["t"] == "cur" {
				return true
			}
		}
		return false
	})
	// A cursor in a never-shared file is private (the agent itself refuses the name).
	a.Handle(&In{Op: "cursor", Cursor: &live.Cursor{File: ".env", Line: 1}})
	time.Sleep(200 * time.Millisecond)
	if v.contains(".env") {
		t.Fatal("a never-shared file's name reached a viewer")
	}
	// Latency of one keystroke, agent to viewer.
	var worst time.Duration
	for i := 3; i < 23; i++ {
		start := time.Now()
		text := fmt.Sprintf("// keystroke %d", i)
		a.Handle(&In{Op: "edit", Path: "main.go", V: int64(i), S: 1, E: 2, Lines: []string{text}})
		v.wait(t, text, hasLines("main.go", text))
		worst = max(worst, time.Since(start))
	}
	t.Logf("agent → server → viewer, worst of 20 keystrokes: %v", worst)
}

func TestAgentSecretGuard(t *testing.T) {
	w := newWorld(t, nil)
	v := w.viewer()
	a, ev := startAgent(t, w)
	ev.wait(t, "ws mode", mode(ModeWS))
	token := "ghp_" + "Zq7Xw9Rt2Lm5Kp8Vb3Nc6Hd1Fg4Js0Ay2Ue9"
	a.Handle(&In{Op: "buf", Path: "config.py", V: 1, Lines: []string{"x = 1", "y = 2"}})
	a.Handle(&In{Op: "edit", Path: "config.py", V: 2, S: 2, E: 2, Lines: []string{"z = 3"}})
	v.wait(t, "safe typing", hasLines("config.py", "z = 3"))
	// The token is typed: held, never sent; viewers are told to drop the buffer.
	a.Handle(&In{Op: "edit", Path: "config.py", V: 3, S: 1, E: 2, Lines: []string{`TOKEN = "` + token + `"`}})
	held := ev.wait(t, "held", func(o Out) bool { return o.Ev == "held" && o.Path == "config.py" })
	if len(held.Hits) != 1 || held.Hits[0].Line != 2 || held.Hits[0].Name != "GitHub token" || len(held.FPs) != 1 {
		t.Fatalf("held %+v", held)
	}
	if strings.Contains(fmt.Sprint(held), token) {
		t.Fatal("the held event carries the value")
	}
	v.wait(t, "drop", func(ms []map[string]any) bool { return ms[len(ms)-1]["t"] == "drop" })
	// More typing in the held buffer: still nothing.
	a.Handle(&In{Op: "edit", Path: "config.py", V: 4, S: 0, E: 1, Lines: []string{"x = 42"}})
	time.Sleep(300 * time.Millisecond)
	if v.contains(token) || v.contains("x = 42") {
		t.Fatal("held text reached a viewer")
	}
	// Removing the token releases it: the whole (clean) buffer goes out.
	a.Handle(&In{Op: "edit", Path: "config.py", V: 5, S: 1, E: 2, Lines: []string{"TOKEN = load()"}})
	ev.wait(t, "released", func(o Out) bool { return o.Ev == "released" })
	v.wait(t, "released text", hasLines("config.py", "TOKEN = load()"))
	// Allowed (:Codeshow allow): the same token goes out.
	a.Handle(&In{Op: "allow", Path: "config.py", FPs: held.FPs})
	a.Handle(&In{Op: "edit", Path: "config.py", V: 6, S: 1, E: 2, Lines: []string{`TOKEN = "` + token + `"`}})
	v.wait(t, "allowed token", hasLines("config.py", token))
	// A different token in a big file (only the change is scanned) is caught too.
	big := make([]string, 30000)
	for i := range big {
		big[i] = fmt.Sprintf("line %d of a big file", i)
	}
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: big})
	other := "sk-proj-" + strings.Repeat("Ab3Cd5Ef7Gh9", 4)
	a.Handle(&In{Op: "edit", Path: "main.go", V: 2, S: 20000, E: 20001, Lines: []string{"key = '" + other + "'"}})
	ev.wait(t, "held big", func(o Out) bool { return o.Ev == "held" && o.Path == "main.go" && o.Hits[0].Line == 20001 })
	time.Sleep(200 * time.Millisecond)
	if v.contains(other) {
		t.Fatal("a token typed in a big file reached a viewer")
	}
	// secret_check = off: nothing is held.
	a.Handle(&In{Op: "connect", Server: w.ts.URL, Session: w.id, Key: w.key, SecretCheck: "off"})
	a.Handle(&In{Op: "edit", Path: "main.go", V: 3, S: 0, E: 1, Lines: []string{"first"}})
	v.wait(t, "check off", hasLines("main.go", other))
}

// TestAgentNeverSendsHeldAcrossReconnect: a held buffer is not resent when the connection comes back.
func TestAgentReconnect(t *testing.T) {
	var mu sync.Mutex
	var conns []net.Conn
	w := newWorld(t, nil)
	// A TCP proxy the test can cut.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	up := strings.TrimPrefix(w.ts.URL, "http://")
	blocked := false
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if blocked {
				mu.Unlock()
				c.Close()
				continue
			}
			s, err := net.Dial("tcp", up)
			if err != nil {
				mu.Unlock()
				c.Close()
				continue
			}
			conns = append(conns, c, s)
			mu.Unlock()
			go io.Copy(s, c)
			go io.Copy(c, s)
		}
	}()
	cut := func(block bool) {
		mu.Lock()
		defer mu.Unlock()
		blocked = block
		for _, c := range conns {
			c.Close()
		}
		conns = nil
	}
	v := w.viewer()
	ev := &events{}
	a := New(ev)
	a.Handle(&In{Op: "connect", Server: "http://" + ln.Addr().String(), Session: w.id, Key: w.key})
	defer a.Handle(&In{Op: "disconnect"})
	ev.wait(t, "ws", mode(ModeWS))
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"one"}})
	token := "ghp_" + "Zq7Xw9Rt2Lm5Kp8Vb3Nc6Hd1Fg4Js0Ay2Ue9"
	a.Handle(&In{Op: "buf", Path: "config.py", V: 1, Lines: []string{"t = '" + token + "'"}})
	v.wait(t, "one", hasLines("main.go", "one"))
	// The network goes away: edits are kept (latest text), then delivered on reconnect.
	cut(true)
	ev.wait(t, "offline", mode(ModeOffline))
	for i := 2; i < 50; i++ {
		a.Handle(&In{Op: "edit", Path: "main.go", V: int64(i), S: 0, E: 1, Lines: []string{fmt.Sprintf("edit %d", i)}})
	}
	time.Sleep(700 * time.Millisecond)
	start := time.Now()
	cut(false)
	v.wait(t, "the latest text after reconnecting", hasLines("main.go", "edit 49"))
	t.Logf("caught up %v after the network came back (backoff ≤ 10 s)", time.Since(start))
	if v.contains(token) {
		t.Fatal("a held buffer was sent on reconnect")
	}
	var modes []string
	for _, o := range ev.list() {
		if o.Ev == "status" {
			modes = append(modes, o.Mode)
		}
	}
	t.Logf("modes: %v", modes)
}

// TestAgentHTTPFallback: a proxy that refuses WebSocket upgrades; the agent uses HTTP batches.
func TestAgentHTTPFallback(t *testing.T) {
	w := newWorld(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && strings.HasPrefix(r.URL.Path, "/api/") {
				http.Error(rw, "no websockets here", http.StatusBadRequest)
				return
			}
			h.ServeHTTP(rw, r)
		})
	})
	v := w.viewer()
	a, ev := startAgent(t, w)
	ev.wait(t, "http mode", mode(ModeHTTP))
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"over http"}})
	v.wait(t, "text over the HTTP fallback", hasLines("main.go", "over http"))
	var worst time.Duration
	for i := 2; i < 12; i++ {
		start := time.Now()
		text := fmt.Sprintf("http %d", i)
		a.Handle(&In{Op: "edit", Path: "main.go", V: int64(i), S: 0, E: 1, Lines: []string{text}})
		v.wait(t, text, hasLines("main.go", text))
		worst = max(worst, time.Since(start))
	}
	t.Logf("HTTP fallback, worst of 10 keystrokes: %v", worst)
}

// TestAgentHungUpgrade: a proxy that takes the upgrade request and never answers (it does not
// pass WebSockets, and does not say so): the agent notices plain HTTP works and uses it.
func TestAgentHungUpgrade(t *testing.T) {
	old := DialTimeout
	DialTimeout = 300 * time.Millisecond
	t.Cleanup(func() { DialTimeout = old })
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	w := newWorld(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") && strings.HasPrefix(r.URL.Path, "/api/") {
				select {
				case <-hold:
				case <-r.Context().Done():
				}
				return
			}
			h.ServeHTTP(rw, r)
		})
	})
	v := w.viewer()
	a, ev := startAgent(t, w)
	ev.wait(t, "http mode", mode(ModeHTTP))
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"past a hung proxy"}})
	v.wait(t, "text over HTTP", hasLines("main.go", "past a hung proxy"))
}

// TestAgentOldServer: a server without the live endpoints: "unavailable", the plugin keeps its
// own HTTP path.
func TestAgentOldServer(t *testing.T) {
	w := newWorld(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/ws") || strings.HasSuffix(r.URL.Path, "/live") {
				rw.Header().Set("Content-Type", "application/json")
				rw.WriteHeader(404)
				io.WriteString(rw, `{"error":"no such API endpoint"}`)
				return
			}
			h.ServeHTTP(rw, r)
		})
	})
	_, ev := startAgent(t, w)
	ev.wait(t, "unavailable", mode(ModeUnavailable))
}

func TestAgentEndedSession(t *testing.T) {
	w := newWorld(t, nil)
	a, ev := startAgent(t, w)
	ev.wait(t, "ws", mode(ModeWS))
	w.do("POST", "/api/v1/sessions/"+w.id+"/end", nil)
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"x"}})
	ev.wait(t, "ended", func(o Out) bool { return o.Ev == "ended" })
	// A wrong key: refused, the agent stops (no retry loop with a bad key).
	ev2 := &events{}
	b := New(ev2)
	b.Handle(&In{Op: "connect", Server: w.ts.URL, Session: w.id, Key: "cs_live_wrongwrongwrongwrongwrong"})
	defer b.Handle(&In{Op: "disconnect"})
	ev2.wait(t, "ended (401)", func(o Out) bool { return o.Ev == "ended" })
}

func TestAgentBackpressure(t *testing.T) {
	ev := &events{}
	a := New(ev)
	// Not connected: everything queues; past the limit the backlog becomes whole buffers.
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"a"}})
	for i := 2; i < 2000; i++ {
		a.Handle(&In{Op: "edit", Path: "main.go", V: int64(i), S: 0, E: 1, Lines: []string{fmt.Sprint(i)}})
	}
	a.mu.Lock()
	n := len(a.queue)
	last := a.queue[len(a.queue)-1]
	a.mu.Unlock()
	if n > maxQueue {
		t.Fatalf("queue %d > %d", n, maxQueue)
	}
	if last.V != 1999 {
		t.Fatalf("last queued %+v", last)
	}
	// A version gap from the plugin: it is asked to send the buffer whole.
	a.Handle(&In{Op: "edit", Path: "main.go", V: 5000, S: 0, E: 1, Lines: []string{"x"}})
	ev.wait(t, "resync", func(o Out) bool { return o.Ev == "resync" && o.Path == "main.go" })
}

// TestAgentKeyNeverInOutput: the key never appears in the agent's events.
func TestAgentKeyNeverInOutput(t *testing.T) {
	w := newWorld(t, nil)
	a, ev := startAgent(t, w)
	ev.wait(t, "ws", mode(ModeWS))
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"x"}})
	time.Sleep(100 * time.Millisecond)
	ev.mu.Lock()
	defer ev.mu.Unlock()
	if bytes.Contains(ev.buf.Bytes(), []byte(w.key)) {
		t.Fatal("the key is in the agent's output")
	}
}

func TestAgentRunStdio(t *testing.T) {
	w := newWorld(t, nil)
	v := w.viewer()
	pr, pw := io.Pipe()
	ev := &events{}
	done := make(chan error, 1)
	go func() { done <- New(ev).Run(pr) }()
	enc := json.NewEncoder(pw)
	enc.Encode(In{Op: "connect", Server: w.ts.URL, Session: w.id, Key: w.key})
	ev.wait(t, "ws", mode(ModeWS))
	enc.Encode(In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"from stdin"}})
	v.wait(t, "stdin text", hasLines("main.go", "from stdin"))
	pw.Close()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("the agent did not exit when stdin closed")
	}
}

// cutProxy is a TCP proxy to the world's server the test can cut (block: refuse new connections).
func cutProxy(t *testing.T, w *world) (string, func(block bool)) {
	var mu sync.Mutex
	var conns []net.Conn
	blocked := false
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	up := strings.TrimPrefix(w.ts.URL, "http://")
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if blocked {
				mu.Unlock()
				c.Close()
				continue
			}
			s, err := net.Dial("tcp", up)
			if err != nil {
				mu.Unlock()
				c.Close()
				continue
			}
			conns = append(conns, c, s)
			mu.Unlock()
			go io.Copy(s, c)
			go io.Copy(c, s)
		}
	}()
	return "http://" + ln.Addr().String(), func(block bool) {
		mu.Lock()
		defer mu.Unlock()
		blocked = block
		for _, c := range conns {
			c.Close()
		}
		conns = nil
	}
}

// lastCursorLine: the line of the newest cursor a viewer was shown (a "cur" or a state's cursor).
func (v *viewer) lastCursorLine() float64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return cursorLine(v.msgs)
}

func cursorLine(ms []map[string]any) float64 {
	line := -1.0
	for _, m := range ms {
		var c any
		switch m["t"] {
		case "cur":
			c = m["cursor"]
		case "state":
			if st, ok := m["state"].(map[string]any); ok {
				c = st["cursor"]
			}
		default:
			continue
		}
		if cm, ok := c.(map[string]any); ok {
			if l, ok := cm["line"].(float64); ok {
				line = l
			}
		}
	}
	return line
}

// TestAgentNoStaleCursorAfterReconnect: while the agent is away the plugin sends the cursor over
// its own HTTP path; on reconnecting, the agent must not put back the older cursor it sent last.
func TestAgentNoStaleCursorAfterReconnect(t *testing.T) {
	w := newWorld(t, nil)
	addr, cut := cutProxy(t, w)
	v := w.viewer()
	ev := &events{}
	a := New(ev)
	a.Handle(&In{Op: "connect", Server: addr, Session: w.id, Key: w.key})
	defer a.Handle(&In{Op: "disconnect"})
	ev.wait(t, "ws", mode(ModeWS))
	a.Handle(&In{Op: "cursor", Cursor: &live.Cursor{File: "main.go", Line: 1, Col: 1}})
	v.wait(t, "cursor on line 1", func(ms []map[string]any) bool { return cursorLine(ms) == 1 })
	cut(true)
	ev.wait(t, "offline", mode(ModeOffline))
	// The plugin's own path while the agent is offline.
	w.do("PUT", "/api/v1/sessions/"+w.id+"/cursor", map[string]any{"file": "main.go", "line": 2, "col": 1})
	v.wait(t, "cursor on line 2", func(ms []map[string]any) bool { return cursorLine(ms) == 2 })
	n := len(ev.list())
	cut(false)
	ev.wait(t, "ws again", func(o Out) bool { return o.Ev == "status" && o.Mode == ModeWS && len(ev.list()) > n })
	time.Sleep(500 * time.Millisecond)
	if l := v.lastCursorLine(); l != 2 {
		t.Fatalf("viewer shows the cursor on line %v after the reconnect (stale), want 2", l)
	}
}

// TestAgentDropForgetsQueued: a dropped buffer's queued edits never leave (typing off, unshared).
func TestAgentDropForgetsQueued(t *testing.T) {
	w := newWorld(t, nil)
	addr, cut := cutProxy(t, w)
	v := w.viewer()
	ev := &events{}
	a := New(ev)
	a.Handle(&In{Op: "connect", Server: addr, Session: w.id, Key: w.key})
	defer a.Handle(&In{Op: "disconnect"})
	ev.wait(t, "ws", mode(ModeWS))
	a.Handle(&In{Op: "buf", Path: "main.go", V: 1, Lines: []string{"visible"}})
	v.wait(t, "visible", hasLines("main.go", "visible"))
	cut(true)
	ev.wait(t, "offline", mode(ModeOffline))
	a.Handle(&In{Op: "edit", Path: "main.go", V: 2, S: 0, E: 1, Lines: []string{"typed then unshared"}})
	a.Handle(&In{Op: "drop", Path: "main.go"})
	a.mu.Lock()
	for _, q := range a.queue {
		if q.T != live.TDrop {
			a.mu.Unlock()
			t.Fatalf("still queued after drop: %+v", q)
		}
	}
	a.mu.Unlock()
	cut(false)
	v.wait(t, "drop", func(ms []map[string]any) bool { return ms[len(ms)-1]["t"] == "drop" })
	if v.contains("typed then unshared") {
		t.Fatal("a dropped buffer's edit reached a viewer")
	}
}
