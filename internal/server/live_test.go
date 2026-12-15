package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/live"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// liveEnv: a session with main.go (and README.md) in its manifest.
func liveEnv(t *testing.T) (*env, string) {
	t.Helper()
	e := newEnv(t)
	code, body := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "t"})
	if code != 201 {
		t.Fatal(code, body)
	}
	id := body["id"].(string)
	saved := []byte("package main\n\nfunc main() {}\n")
	readme := []byte("# hi\n")
	if code, b := e.do("POST", "/api/v1/blobs", e.key, frames(saved, readme)); code != 200 {
		t.Fatal(code, b)
	}
	if code, b := e.do("PUT", "/api/v1/sessions/"+id+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("main.go", saved), file("README.md", readme)}}); code != 200 {
		t.Fatal(code, b)
	}
	return e, id
}

func wsURLOf(e *env, path string) string {
	return "ws" + strings.TrimPrefix(e.ts.URL, "http") + path
}

// tc is a test connection: a background reader feeds msgs (a timed-out Read would close the
// connection, so tests never read directly).
type tc struct {
	*websocket.Conn
	msgs chan map[string]any
	err  chan error
}

func wrap(c *websocket.Conn) *tc {
	w := &tc{Conn: c, msgs: make(chan map[string]any, 4096), err: make(chan error, 1)}
	go func() {
		for {
			_, b, err := c.Read(context.Background())
			if err != nil {
				w.err <- err
				close(w.msgs)
				return
			}
			out := map[string]any{}
			json.Unmarshal(b, &out)
			w.msgs <- out
		}
	}()
	return w
}

// closed waits for the connection to close and returns the error.
func (w *tc) closed(t *testing.T) error {
	t.Helper()
	timeout := time.After(3 * time.Second)
	for {
		select {
		case _, ok := <-w.msgs:
			if !ok {
				return <-w.err
			}
		case <-timeout:
			t.Fatal("connection not closed")
		}
	}
}

func dialEditor(t *testing.T, e *env, id, key string) *tc {
	t.Helper()
	h := http.Header{}
	if key != "" {
		h.Set("Authorization", "Bearer "+key)
	}
	c, res, err := websocket.Dial(context.Background(), wsURLOf(e, "/api/v1/sessions/"+id+"/ws"), &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		st := 0
		if res != nil {
			st = res.StatusCode
		}
		t.Fatalf("dial editor: %v (HTTP %d)", err, st)
	}
	t.Cleanup(func() { c.CloseNow() })
	c.SetReadLimit(32 << 20)
	w := wrap(c)
	hello := readMsg(t, w)
	if hello["t"] != "hello" {
		t.Fatalf("first message %v", hello)
	}
	return w
}

func dialViewer(t *testing.T, e *env, id string) *tc {
	t.Helper()
	c, _, err := websocket.Dial(context.Background(), wsURLOf(e, "/live/"+id+"/ws"), nil)
	if err != nil {
		t.Fatalf("dial viewer: %v", err)
	}
	c.SetReadLimit(32 << 20)
	t.Cleanup(func() { c.CloseNow() })
	return wrap(c)
}

// dialViewerReady dials and reads through the initial burst ("ready").
func dialViewerReady(t *testing.T, e *env, id string) *tc {
	t.Helper()
	v := dialViewer(t, e, id)
	next(t, v, "ready")
	return v
}

func send(t *testing.T, c *tc, m live.Msg) {
	t.Helper()
	b, _ := json.Marshal(m)
	if err := c.Write(context.Background(), websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
}

func readMsg(t *testing.T, c *tc) map[string]any {
	t.Helper()
	select {
	case m, ok := <-c.msgs:
		if !ok {
			t.Fatalf("read: closed: %v", <-c.err)
		}
		return m
	case <-time.After(3 * time.Second):
		t.Fatal("read: timeout")
	}
	return nil
}

// next reads until a message of type typ (skipping others), failing after 3 s.
func next(t *testing.T, c *tc, typ string) map[string]any {
	t.Helper()
	for i := 0; i < 50; i++ {
		m := readMsg(t, c)
		if m["t"] == typ {
			return m
		}
	}
	t.Fatalf("no %q message", typ)
	return nil
}

// noMsg checks that nothing arrives for d.
func noMsg(t *testing.T, c *tc, d time.Duration) {
	t.Helper()
	select {
	case m := <-c.msgs:
		t.Fatalf("unexpected message %v", m)
	case <-time.After(d):
	}
}

func TestLiveWSAuth(t *testing.T) {
	e, id := liveEnv(t)
	for _, tc := range []struct {
		key  string
		want int
	}{{"", 401}, {"cs_live_wrong", 401}} {
		h := http.Header{}
		if tc.key != "" {
			h.Set("Authorization", "Bearer "+tc.key)
		}
		_, res, err := websocket.Dial(context.Background(), wsURLOf(e, "/api/v1/sessions/"+id+"/ws"), &websocket.DialOptions{HTTPHeader: h})
		if err == nil || res == nil || res.StatusCode != tc.want {
			t.Errorf("key %q: want %d, got %v %v", tc.key, tc.want, res, err)
		}
	}
	// The key in the URL is never accepted (only the header).
	_, res, err := websocket.Dial(context.Background(), wsURLOf(e, "/api/v1/sessions/"+id+"/ws?key="+e.key), nil)
	if err == nil || res.StatusCode != 401 {
		t.Errorf("key in the query: want 401")
	}
	// Another account's key: 404 (the session is not even confirmed).
	ctx := context.Background()
	acct, err := e.st.CreateAccount(ctx, store.NewAccount{Name: "bob", Email: "bob@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	other, _, _ := e.st.CreateKey(ctx, acct.ID, "bob", nil, nil)
	h := http.Header{}
	h.Set("Authorization", "Bearer "+other)
	_, res, err = websocket.Dial(ctx, wsURLOf(e, "/api/v1/sessions/"+id+"/ws"), &websocket.DialOptions{HTTPHeader: h})
	if err == nil || res.StatusCode != 404 {
		t.Errorf("other account: want 404, got %v", res)
	}
	// A read-only key: 403.
	ro, _, _ := e.st.CreateKey(ctx, 1, "ro", []string{store.ScopeReadPrivate}, nil)
	h.Set("Authorization", "Bearer "+ro)
	_, res, err = websocket.Dial(ctx, wsURLOf(e, "/api/v1/sessions/"+id+"/ws"), &websocket.DialOptions{HTTPHeader: h})
	if err == nil || res.StatusCode != 403 {
		t.Errorf("read-only key: want 403, got %v", res)
	}
	// Viewers cannot write: anything a viewer sends closes its socket, nothing is applied.
	v := dialViewer(t, e, id)
	next(t, v, "state")
	b, _ := json.Marshal(live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{"evil"}})
	v.Write(ctx, websocket.MessageText, b)
	time.Sleep(100 * time.Millisecond)
	if bufs := string(e.srv.hub.liveBuffersJSON(id)); strings.Contains(bufs, "evil") || !strings.Contains(bufs, `"buffers":{}`) {
		t.Errorf("a viewer's message was applied: %s", bufs)
	}
}

func TestLiveFanOut(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	var viewers []*tc
	for i := 0; i < 20; i++ {
		v := dialViewer(t, e, id)
		if st := next(t, v, "state"); st["state"].(map[string]any)["manifest"] == "" {
			t.Fatal("no manifest in the first state")
		}
		next(t, v, "ready")
		viewers = append(viewers, v)
	}
	// The saved text: clean, nothing shown.
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{"package main", "", "func main() {}"}})
	noMsg(t, viewers[0], 150*time.Millisecond)
	// Typing: every viewer gets the whole buffer once, then edits.
	start := time.Now()
	send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: 2, S: 2, E: 3, Lines: []string{"func main() { println(1) }"}})
	for _, v := range viewers {
		m := next(t, v, "buf")
		if m["path"] != "main.go" || m["v"].(float64) != 2 || m["lines"].([]any)[2] != "func main() { println(1) }" {
			t.Fatalf("buf %v", m)
		}
	}
	send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: 3, S: 3, E: 3, Lines: []string{"// more"}})
	for _, v := range viewers {
		m := next(t, v, "edit")
		if m["v"].(float64) != 3 || m["s"].(float64) != 3 {
			t.Fatalf("edit %v", m)
		}
	}
	t.Logf("fan-out to 20 viewers: %v", time.Since(start))
	// A version gap: resync for the editor, nothing for viewers.
	send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: 9, S: 0, E: 0, Lines: []string{"x"}})
	if m := next(t, ed, "resync"); m["path"] != "main.go" {
		t.Fatal(m)
	}
	// A late viewer gets the state and the buffer at once.
	late := dialViewer(t, e, id)
	next(t, late, "state")
	if m := next(t, late, "buf"); m["v"].(float64) != 3 {
		t.Fatal(m)
	}
	// The cursor with a selection.
	send(t, ed, live.Msg{T: live.TCursor, Cursor: &live.Cursor{File: "main.go", Line: 3, Col: 5, Top: 1, Bottom: 4, Sel: &live.Selection{Line: 3, Col: 1, EndLine: 3, EndCol: 9, Mode: "v"}}})
	if m := next(t, late, "cur"); m["cursor"].(map[string]any)["sel"] == nil {
		t.Fatal(m)
	}
	// The cursor in a file that is not in the manifest: private, the name never leaves.
	send(t, ed, live.Msg{T: live.TCursor, Cursor: &live.Cursor{File: "secret-plans.txt", Line: 1}})
	if m := next(t, late, "cur"); m["cursor"].(map[string]any)["private"] != true || strings.Contains(fmt.Sprint(m), "secret-plans") {
		t.Fatal(m)
	}
	// Saved: the manifest gets the new text; viewers drop the buffer (after the new state).
	text := []byte("package main\n\nfunc main() { println(1) }\n// more\n")
	send(t, ed, live.Msg{T: live.TSaved, Path: "main.go", SHA256: snapshot.Hash(text)})
	e.do("POST", "/api/v1/blobs", e.key, frames(text))
	if code, b := e.do("PATCH", "/api/v1/sessions/"+id+"/manifest", e.key, map[string]any{"base": manifestOf(e, id), "set": []snapshot.File{file("main.go", text)}}); code != 200 {
		t.Fatal(code, b)
	}
	if m := readMsg(t, late); m["t"] != "state" {
		t.Fatalf("want the new state first, got %v", m)
	}
	if m := next(t, late, "drop"); m["path"] != "main.go" {
		t.Fatal(m)
	}
}

func manifestOf(e *env, id string) string {
	ss, err := e.st.GetSession(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return ss.Manifest
}

func TestLiveRefusesUnsharedFiles(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	v := dialViewerReady(t, e, id)
	// Never shared (server rules): refused whatever the manifest says.
	send(t, ed, live.Msg{T: live.TBuf, Path: ".env", V: 1, Lines: []string{"SECRET=1"}})
	if m := next(t, ed, "limit"); m["path"] != ".env" {
		t.Fatal(m)
	}
	// Not in the manifest (not shared yet): resync, nothing shown.
	send(t, ed, live.Msg{T: live.TBuf, Path: "notes.txt", V: 1, Lines: []string{"private notes"}})
	if m := next(t, ed, "resync"); m["path"] != "notes.txt" {
		t.Fatal(m)
	}
	send(t, ed, live.Msg{T: live.TBuf, Path: "../x", V: 1, Lines: []string{"x"}})
	next(t, ed, "limit")
	noMsg(t, v, 200*time.Millisecond)
	if bufs := string(e.srv.hub.liveBuffersJSON(id)); !strings.Contains(bufs, `"buffers":{}`) {
		t.Fatalf("buffers %s", bufs)
	}
	// A file that leaves the manifest loses its live buffer.
	send(t, ed, live.Msg{T: live.TBuf, Path: "README.md", V: 1, Lines: []string{"# hi there"}})
	next(t, v, "buf")
	e.do("PATCH", "/api/v1/sessions/"+id+"/manifest", e.key, map[string]any{"base": manifestOf(e, id), "delete": []string{"README.md"}})
	if m := next(t, v, "drop"); m["path"] != "README.md" {
		t.Fatal(m)
	}
}

func TestLiveLimits(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	big := make([]string, 0, 1100)
	for i := 0; i < 1100; i++ {
		big = append(big, strings.Repeat("x", 1000)) // ~1.1 MB > 1 MiB per file
	}
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: big})
	if m := next(t, ed, "limit"); !strings.Contains(m["error"].(string), "larger than") {
		t.Fatal(m)
	}
	// Growing past the limit by edits.
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: big[:1000]})
	send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: 2, S: 0, E: 0, Lines: big[:100]})
	next(t, ed, "limit")
	// A message over the read limit closes the connection.
	huge := strings.Repeat("y", int(MaxLiveMessage(1<<20))+10)
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{huge}})
	if err := ed.closed(t); websocket.CloseStatus(err) != websocket.StatusMessageTooBig {
		t.Fatalf("want 1009, got %v", err)
	}
	// Memory: anonymous sessions get the small budget and few buffers.
	ls := liveLimits{maxBytes: 3000, maxBufs: 2, maxFile: 2000}
	files := &liveManifest{shas: map[string]string{"a": "x", "b": "x", "c": "x"}, sizes: map[string]int64{}}
	h := e.srv.hub
	if r, _ := h.applyLive("s1", &live.Msg{T: live.TBuf, Path: "a", V: 1, Lines: []string{strings.Repeat("a", 1500)}}, ls, files); r != nil {
		t.Fatal(r)
	}
	if r, _ := h.applyLive("s1", &live.Msg{T: live.TBuf, Path: "b", V: 1, Lines: []string{strings.Repeat("b", 1500)}}, ls, files); r == nil || r.T != live.TLimit {
		t.Fatalf("over the session budget: %v", r)
	}
	if r, _ := h.applyLive("s1", &live.Msg{T: live.TBuf, Path: "b", V: 1, Lines: []string{"b"}}, ls, files); r != nil {
		t.Fatal(r)
	}
	if r, _ := h.applyLive("s1", &live.Msg{T: live.TBuf, Path: "c", V: 1, Lines: []string{"c"}}, ls, files); r == nil || r.T != live.TLimit {
		t.Fatalf("over the buffer count: %v", r)
	}
	h.mu.Lock()
	got := h.live["s1"].bytes
	h.mu.Unlock()
	if got != 1501+2 {
		t.Fatalf("accounted bytes %d", got)
	}
}

func TestLiveLongPollAndBuffersJSON(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	_, b, _ := e.get("/live/" + id + "/live.json")
	var st LiveState
	json.Unmarshal(b, &st)
	type res struct {
		st  LiveState
		dur time.Duration
	}
	done := make(chan res, 1)
	go func() {
		start := time.Now()
		_, b, _ := e.get(fmt.Sprintf("/live/%s/live.json?after=%d&lafter=%d&wait=10", id, st.Seq, liveSeq(st)))
		var got LiveState
		json.Unmarshal(b, &got)
		done <- res{got, time.Since(start)}
	}()
	time.Sleep(100 * time.Millisecond)
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{"typed"}})
	r := <-done
	if r.st.Live == nil || r.st.Live.Buffers["main.go"] != 1 || r.dur > 2*time.Second {
		t.Fatalf("long-poll: %+v after %v", r.st.Live, r.dur)
	}
	_, b, _ = e.get("/live/" + id + "/buffers.json")
	if !strings.Contains(string(b), `"text":"typed\n"`) {
		t.Fatalf("buffers.json %s", b)
	}
	// An older viewer (no lafter) is not woken by typing.
	go func() {
		start := time.Now()
		e.get(fmt.Sprintf("/live/%s/live.json?after=%d&wait=1", id, r.st.Seq))
		done <- res{dur: time.Since(start)}
	}()
	time.Sleep(50 * time.Millisecond)
	send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: 2, S: 0, E: 1, Lines: []string{"typed more"}})
	if r := <-done; r.dur < 900*time.Millisecond {
		t.Fatalf("an older viewer was woken by typing after %v", r.dur)
	}
}

func TestLiveHTTPFallback(t *testing.T) {
	e, id := liveEnv(t)
	v := dialViewer(t, e, id)
	next(t, v, "state")
	code, body := e.do("POST", "/api/v1/sessions/"+id+"/live", e.key, map[string]any{"msgs": []live.Msg{
		{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{"via http"}},
		{T: live.TEdit, Path: "main.go", V: 5, S: 0, E: 1, Lines: []string{"gap"}},
	}})
	if code != 200 || !strings.Contains(body["_raw"].(string), `"resync"`) {
		t.Fatal(code, body)
	}
	if m := next(t, v, "buf"); m["lines"].([]any)[0] != "via http" {
		t.Fatal(m)
	}
	if code, _ := e.do("POST", "/api/v1/sessions/"+id+"/live", "", map[string]any{"msgs": []live.Msg{}}); code != 401 {
		t.Fatal(code)
	}
}

func TestLiveEndClears(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	v := dialViewer(t, e, id)
	next(t, v, "state")
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{"unsaved"}})
	next(t, v, "buf")
	if code, _ := e.do("POST", "/api/v1/sessions/"+id+"/end", e.key, nil); code != 200 {
		t.Fatal(code)
	}
	m := next(t, v, "state")
	if m["state"].(map[string]any)["ended"] != true || m["state"].(map[string]any)["live"] != nil {
		t.Fatal(m)
	}
	if err := v.closed(t); websocket.CloseStatus(err) != websocket.StatusNormalClosure {
		t.Fatalf("viewer not closed: %v", err)
	}
	// The editor is told and closed.
	send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: 2, S: 0, E: 1, Lines: []string{"x"}})
	if err := ed.closed(t); websocket.CloseStatus(err) != 4409 {
		t.Fatalf("editor not closed with 4409: %v", err)
	}
	e.srv.hub.mu.Lock()
	n := len(e.srv.hub.live)
	e.srv.hub.mu.Unlock()
	if n != 0 {
		t.Fatal("live layer kept after the end")
	}
	_, b, _ := e.get("/live/" + id + "/buffers.json")
	if strings.Contains(string(b), "unsaved") {
		t.Fatal("unsaved text served after the end")
	}
}

func TestLiveEditorClosedHidesBuffers(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": "nvim-aaaaaaaa", "open": true})
	v := dialViewer(t, e, id)
	next(t, v, "state")
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{"unsaved"}})
	next(t, v, "buf")
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": "nvim-aaaaaaaa", "open": false})
	if m := next(t, v, "drop"); m["path"] != "main.go" {
		t.Fatal(m)
	}
	_, b, _ := e.get("/live/" + id + "/buffers.json")
	if strings.Contains(string(b), "unsaved") {
		t.Fatal("unsaved text served while the editor is closed")
	}
}

func TestLiveRateLimit(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	var wg sync.WaitGroup
	wg.Add(1)
	resyncs := 0
	go func() {
		defer wg.Done()
		for {
			select {
			case m, ok := <-ed.msgs:
				if !ok {
					return
				}
				if m["error"] == "rate limit" {
					resyncs++
				}
			case <-time.After(500 * time.Millisecond):
				return
			}
		}
	}()
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: []string{"x"}})
	for i := 2; i < LiveBurst+200; i++ {
		send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: int64(i), S: 0, E: 1, Lines: []string{fmt.Sprint(i)}})
	}
	wg.Wait()
	if resyncs == 0 {
		t.Fatal("no rate limit after a burst")
	}
	// Still over the limit: a drop goes through anyway (it only takes text off the screen).
	for i := 0; i < LiveBurst+100; i++ { // empty the bucket again (it refilled during the wait)
		send(t, ed, live.Msg{T: live.TCursor, Cursor: &live.Cursor{File: "main.go", Line: 1, Col: 1}})
	}
	send(t, ed, live.Msg{T: live.TDrop, Path: "main.go"})
	deadline := time.Now().Add(2 * time.Second)
	for {
		_, b, _ := e.get("/live/" + id + "/buffers.json")
		if !strings.Contains(string(b), "main.go") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("drop ignored under the rate limit: %s", b)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLiveSlowViewerDropped(t *testing.T) {
	e, id := liveEnv(t)
	h := e.srv.hub
	st, _, _ := h.get(context.Background(), id)
	sb := h.subscribe(id, st)
	h.mu.Lock()
	for i := 0; i < subBuffer+5; i++ {
		h.sendLocked(id, []byte("x"))
	}
	h.mu.Unlock()
	n := 0
	for range sb.ch {
		n++
	}
	if !sb.overflow || n != subBuffer {
		t.Fatalf("overflow %v after %d", sb.overflow, n)
	}
	h.unsubscribe(id, sb) // must not panic on a closed sub
}

func TestLiveAnonymousToken(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	id, token := te.anon(t)
	h := http.Header{}
	h.Set("Authorization", "Bearer "+token)
	c, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(te.ts.URL, "http")+"/api/v1/sessions/"+id+"/ws", &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		t.Fatalf("anonymous token on its own session: %v %v", err, res)
	}
	c.CloseNow()
	// Another session's id: 404.
	_, res, err = websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(te.ts.URL, "http")+"/api/v1/sessions/aaaaaaaaaaaaaaaaaaaaaaaaaa/ws", &websocket.DialOptions{HTTPHeader: h})
	if err == nil || res.StatusCode != 404 {
		t.Fatalf("another session: %v", res)
	}
}

// TestLiveCursorWaitsForShare: the cursor (WebSocket) can arrive before the manifest that shares
// its file (HTTP). It is private until then, and named as soon as the manifest lists the file;
// unsharing the file under the cursor makes it private again.
func TestLiveCursorWaitsForShare(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	v := dialViewerReady(t, e, id)
	send(t, ed, live.Msg{T: live.TCursor, Cursor: &live.Cursor{File: "notes.txt", Line: 2, Col: 1}})
	if m := next(t, v, "cur"); m["cursor"].(map[string]any)["private"] != true || m["cursor"].(map[string]any)["file"] != nil {
		t.Fatal("named a file that is not shared:", m)
	}
	notes := []byte("notes\nline two\n")
	if code, b := e.do("POST", "/api/v1/blobs", e.key, frames(notes)); code != 200 {
		t.Fatal(code, b)
	}
	if code, b := e.do("PATCH", "/api/v1/sessions/"+id+"/manifest", e.key, map[string]any{"base": manifestOf(e, id), "set": []snapshot.File{file("notes.txt", notes)}}); code != 200 {
		t.Fatal(code, b)
	}
	if m := next(t, v, "cur"); m["cursor"].(map[string]any)["file"] != "notes.txt" {
		t.Fatal("cursor not shown once the file is shared:", m)
	}
	e.do("PATCH", "/api/v1/sessions/"+id+"/manifest", e.key, map[string]any{"base": manifestOf(e, id), "delete": []string{"notes.txt"}})
	if m := next(t, v, "cur"); m["cursor"].(map[string]any)["private"] != true {
		t.Fatal("cursor still names an unshared file:", m)
	}
}

// TestLiveRevokedKeyClosesWS: a key revoked while its editor WebSocket is open closes it, and the
// reconnect is refused.
func TestLiveRevokedKeyClosesWS(t *testing.T) {
	old := LiveReauthEvery
	LiveReauthEvery = 50 * time.Millisecond
	t.Cleanup(func() { LiveReauthEvery = old })
	e, id := liveEnv(t)
	ctx := context.Background()
	key2, _, err := e.st.CreateKey(ctx, 1, "second", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ed := dialEditor(t, e, id, key2)
	if err := e.st.RevokeKey(ctx, 1, key2[:len("cs_live_")+6]); err != nil {
		t.Fatal(err)
	}
	if err := ed.closed(t); websocket.CloseStatus(err) != 4401 {
		t.Fatalf("want 4401 after revocation, got %v", err)
	}
	h := http.Header{}
	h.Set("Authorization", "Bearer "+key2)
	if _, res, err := websocket.Dial(ctx, wsURLOf(e, "/api/v1/sessions/"+id+"/ws"), &websocket.DialOptions{HTTPHeader: h}); err == nil || res.StatusCode != 401 {
		t.Fatalf("reconnect with a revoked key: %v", res)
	}
	// A valid key stays connected across checks.
	ok := dialEditor(t, e, id, e.key)
	time.Sleep(300 * time.Millisecond)
	send(t, ok, live.Msg{T: live.TPing})
	if m := next(t, ok, "pong"); m == nil {
		t.Fatal("no pong")
	}
}

// TestLiveFallbackSpendsNoTokenBudget: the editor's HTTP fallback (a batch every 100 ms while
// typing) must not use up an anonymous throwaway token's request budget (5/s, burst 50), or the
// streamer's saves would be refused.
func TestLiveFallbackSpendsNoTokenBudget(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	id, token := te.anon(t)
	for i := 0; i < 80; i++ {
		code, out := te.doH("POST", "/api/v1/sessions/"+id+"/live", token, map[string]any{"msgs": []live.Msg{{T: live.TCursor, Cursor: &live.Cursor{}}}})
		if code != 200 {
			t.Fatalf("batch %d: %d %v", i, code, out)
		}
	}
	if code, out := te.doH("PUT", "/api/v1/sessions/"+id+"/cursor", token, map[string]any{}); code != 200 {
		t.Fatalf("the streamer's own request after live batches: %d %v", code, out)
	}
}

// TestLiveViewerWSUncompressed: viewers' WebSockets are not compressed (a flate writer per
// viewer is ~1.2 MB).
func TestLiveViewerWSUncompressed(t *testing.T) {
	e, id := liveEnv(t)
	c, res, err := websocket.Dial(context.Background(), wsURLOf(e, "/live/"+id+"/ws"), &websocket.DialOptions{CompressionMode: websocket.CompressionContextTakeover})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	if x := res.Header.Get("Sec-WebSocket-Extensions"); x != "" {
		t.Fatalf("viewer socket negotiated %q", x)
	}
}

// TestLiveViewersShareBuffers: viewers joining get the same encoded buffer (one copy, not one
// per viewer), and buffers.json is built once per change.
func TestLiveViewersShareBuffers(t *testing.T) {
	e, id := liveEnv(t)
	ed := dialEditor(t, e, id, e.key)
	v := dialViewerReady(t, e, id)
	big := make([]string, 2000)
	for i := range big {
		big[i] = fmt.Sprintf("line %d", i)
	}
	send(t, ed, live.Msg{T: live.TBuf, Path: "main.go", V: 1, Lines: big})
	next(t, v, "buf")
	h := e.srv.hub
	st, _, _ := h.get(context.Background(), id)
	a, b := h.subscribe(id, st), h.subscribe(id, st)
	defer h.unsubscribe(id, a)
	defer h.unsubscribe(id, b)
	<-a.ch
	<-b.ch
	ma, mb := <-a.ch, <-b.ch
	if len(ma) < 1000 || &ma[0] != &mb[0] {
		t.Fatal("each viewer got its own copy of the buffer")
	}
	j1, j2 := h.liveBuffersJSON(id), h.liveBuffersJSON(id)
	if &j1[0] != &j2[0] || !strings.Contains(string(j1), "line 1999") {
		t.Fatal("buffers.json rebuilt for every viewer")
	}
	send(t, ed, live.Msg{T: live.TEdit, Path: "main.go", V: 2, S: 0, E: 1, Lines: []string{"changed"}})
	next(t, v, "edit")
	if j3 := h.liveBuffersJSON(id); !strings.Contains(string(j3), "changed") {
		t.Fatal("buffers.json not rebuilt after a change")
	}
}
