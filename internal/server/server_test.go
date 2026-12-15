package server

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

type env struct {
	t   *testing.T
	st  *store.Store
	srv *Server
	ts  *httptest.Server
	key string
}

func newEnv(t *testing.T) *env {
	t.Helper()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	if _, err := st.EnsureAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	key, _, err := st.CreateKey(ctx, 1, "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	viewerFS := fstest.MapFS{
		"index.html":               {Data: []byte("<!doctype html>viewer")},
		"out/a.js":                 {Data: []byte("console.log(1)")},
		"app-ABCDEFGH.js":          {Data: []byte("console.log(2)")},
		"chunks/chunk-ABCDEFGH.js": {Data: []byte("console.log(3)")},
		"snapshots/.keep":          {Data: []byte("")},
		"extensions/x/y.js":        {Data: []byte("1")},
	}
	srv := New(Options{Store: st, Viewer: viewerFS, PublicURL: "https://example.test/"})
	ts := httptest.NewServer(srv.Handler(false))
	t.Cleanup(ts.Close)
	return &env{t: t, st: st, srv: srv, ts: ts, key: key}
}

func (e *env) do(method, path, key string, body any) (int, map[string]any) {
	e.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, e.ts.URL+path, rd)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	return res.StatusCode, out
}

func frames(blobs ...[]byte) []byte {
	var b bytes.Buffer
	for _, x := range blobs {
		fmt.Fprintf(&b, "%s %d\n", snapshot.Hash(x), len(x))
		b.Write(x)
	}
	return b.Bytes()
}

func file(path string, content []byte) snapshot.File {
	return snapshot.File{Path: path, SHA256: snapshot.Hash(content), Size: int64(len(content))}
}

func (e *env) get(path string) (int, []byte, http.Header) {
	e.t.Helper()
	res, err := http.Get(e.ts.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, b, res.Header
}

func TestAuth(t *testing.T) {
	e := newEnv(t)
	if code, _ := e.do("GET", "/api/v1/whoami", "", nil); code != 401 {
		t.Fatalf("no key: %d", code)
	}
	if code, _ := e.do("GET", "/api/v1/whoami", "cs_live_nope", nil); code != 401 {
		t.Fatalf("bad key: %d", code)
	}
	code, out := e.do("GET", "/api/v1/whoami", e.key, nil)
	if code != 200 {
		t.Fatalf("whoami: %d %v", code, out)
	}
	if strings.Contains(out["_raw"].(string), e.key) {
		t.Fatal("whoami echoes the key")
	}
	// Revoked and expired keys stop working.
	ctx := context.Background()
	if err := e.st.RevokeKey(ctx, 0, "1"); err != nil {
		t.Fatal(err)
	}
	if code, _ := e.do("GET", "/api/v1/whoami", e.key, nil); code != 401 {
		t.Fatalf("revoked key: %d", code)
	}
	past := time.Now().Add(-time.Second)
	k2, _, _ := e.st.CreateKey(ctx, 1, "old", nil, &past)
	if code, _ := e.do("GET", "/api/v1/whoami", k2, nil); code != 401 {
		t.Fatalf("expired key: %d", code)
	}
	k3, _, _ := e.st.CreateKey(ctx, 1, "read", []string{store.ScopeReadPrivate}, nil)
	if code, _ := e.do("POST", "/api/v1/sessions", k3, map[string]string{"title": "x"}); code != 403 {
		t.Fatalf("wrong scope: %d", code)
	}
	// Keys are stored hashed only.
	var n int
	e.st.DB.QueryRow(`SELECT count(*) FROM keys WHERE hash=? OR prefix=?`, e.key, e.key).Scan(&n)
	if n != 0 {
		t.Fatal("raw key stored")
	}
}

func TestLiveFlow(t *testing.T) {
	e := newEnv(t)
	code, out := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "demo"})
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	sid := out["id"].(string)
	if out["link"] != "https://example.test/#live="+sid || len(sid) < 26 {
		t.Fatalf("link: %v", out["link"])
	}

	mainGo := []byte("package main\n")
	readme := []byte("# demo\n")
	pemKey := []byte("-----BEGIN PRIVATE KEY-----\nMIIE\n-----END PRIVATE KEY-----\n")
	binary := []byte{0x7f, 'E', 'L', 'F', 0, 1}

	code, out = e.do("POST", "/api/v1/blobs/missing", e.key, map[string]any{"hashes": []string{snapshot.Hash(mainGo)}})
	if code != 200 || len(out["missing"].([]any)) != 1 {
		t.Fatalf("missing: %d %v", code, out)
	}
	// Blob batch: good ones stored, private key and binary rejected.
	code, out = e.do("POST", "/api/v1/blobs", e.key, frames(mainGo, readme, pemKey, binary))
	if code != 422 || out["stored"].(float64) != 2 || len(out["rejected"].([]any)) != 2 {
		t.Fatalf("blobs: %d %v", code, out)
	}
	if ok, _ := e.st.HasBlob(context.Background(), snapshot.Hash(pemKey)); ok {
		t.Fatal("private key stored")
	}
	// Hash mismatch is refused.
	bad := []byte(snapshot.Hash([]byte("other")) + " 3\nabc")
	if code, _ = e.do("POST", "/api/v1/blobs", e.key, bad); code != 422 {
		t.Fatalf("mismatch: %d", code)
	}

	// Server-side exclusions: a manifest naming .env is refused even if the blob were present.
	envBlob := []byte("TOKEN=x\n")
	e.do("POST", "/api/v1/blobs", e.key, frames(envBlob))
	code, out = e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("main.go", mainGo), file(".env", envBlob)}})
	if code != 422 || !strings.Contains(out["_raw"].(string), ".env") {
		t.Fatalf("excluded manifest: %d %v", code, out)
	}
	code, out = e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("../etc/passwd", mainGo)}})
	if code != 422 {
		t.Fatalf("traversal manifest: %d %v", code, out)
	}
	// Missing blob → 409 listing it.
	ghost := []byte("never uploaded")
	code, out = e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("ghost.txt", ghost)}})
	if code != 409 || out["missing"].([]any)[0] != snapshot.Hash(ghost) {
		t.Fatalf("missing blob: %d %v", code, out)
	}

	code, out = e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{
		"files": []snapshot.File{file("main.go", mainGo), file("README.md", readme)}, "excluded": []string{".env"}})
	if code != 200 {
		t.Fatalf("manifest: %d %v", code, out)
	}
	m1 := out["manifest"].(string)

	// live.json now points at it; the manifest verifies and blobs are served through it.
	code, b, _ := e.get("/live/" + sid + "/live.json")
	var st LiveState
	json.Unmarshal(b, &st)
	if code != 200 || st.Manifest != m1 || st.Ended || st.Title != "demo" {
		t.Fatalf("live.json: %d %s", code, b)
	}
	code, mb, h := e.get("/snapshots/" + m1 + "/manifest.json")
	if code != 200 || snapshot.Hash(mb) != m1 || h.Get("Cache-Control") != "no-cache" || h.Get("ETag") != `"`+m1+`"` {
		t.Fatalf("manifest: %d %v", code, h)
	}
	// Revalidation is a cheap 304 (so takedowns and deletions still reach browsers that cached it).
	req, _ := http.NewRequest("GET", e.ts.URL+"/snapshots/"+m1+"/manifest.json", nil)
	req.Header.Set("If-None-Match", `"`+m1+`"`)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 304 {
		t.Fatalf("manifest revalidation: %v %v", res, err)
	}
	code, bb, h := e.get("/snapshots/" + m1 + "/blobs/" + snapshot.Hash(mainGo))
	if code != 200 || !bytes.Equal(bb, mainGo) || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Fatalf("blob: %d", code)
	}
	// A blob that exists but is not in this manifest is not served through it.
	if code, _, _ := e.get("/snapshots/" + m1 + "/blobs/" + snapshot.Hash(envBlob)); code != 404 {
		t.Fatalf("foreign blob: %d", code)
	}

	// Long-poll wakes on the next change (a patch).
	done := make(chan LiveState, 1)
	go func() {
		_, b, _ := e.get(fmt.Sprintf("/live/%s/live.json?after=%d&wait=10", sid, st.Seq))
		var s LiveState
		json.Unmarshal(b, &s)
		done <- s
	}()
	time.Sleep(100 * time.Millisecond)
	mainGo2 := []byte("package main\n\nfunc main() {}\n")
	e.do("POST", "/api/v1/blobs", e.key, frames(mainGo2))
	code, out = e.do("PATCH", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"base": "0000", "set": []snapshot.File{file("main.go", mainGo2)}})
	if code != 409 || out["manifest"] != m1 {
		t.Fatalf("stale base: %d %v", code, out)
	}
	code, out = e.do("PATCH", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"base": m1, "set": []snapshot.File{file("main.go", mainGo2)}, "delete": []string{"README.md"}})
	if code != 200 {
		t.Fatalf("patch: %d %v", code, out)
	}
	m2 := out["manifest"].(string)
	select {
	case s := <-done:
		if s.Manifest != m2 {
			t.Fatalf("long-poll got %+v", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long-poll did not wake")
	}
	mb2, _, _ := e.st.Manifest(context.Background(), m2)
	if m, _ := snapshot.Decode(mb2, m2); len(m.Files) != 1 || m.Files[0].SHA256 != snapshot.Hash(mainGo2) {
		t.Fatalf("patched manifest: %s", mb2)
	}

	// SSE delivers cursor updates; an excluded file name is never published.
	sse, err := http.Get(e.ts.URL + "/live/" + sid + "/events")
	if err != nil {
		t.Fatal(err)
	}
	defer sse.Body.Close()
	events := make(chan LiveState, 10)
	go func() {
		sc := bufio.NewScanner(sse.Body)
		for sc.Scan() {
			if d, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var s LiveState
				json.Unmarshal([]byte(d), &s)
				events <- s
			}
		}
		close(events)
	}()
	<-events // initial state
	e.do("PUT", "/api/v1/sessions/"+sid+"/cursor", e.key, map[string]any{"file": "main.go", "line": 3, "top": 1, "bottom": 30})
	s := <-events
	if s.Cursor == nil || s.Cursor.File != "main.go" || s.Cursor.Line != 3 {
		t.Fatalf("cursor event: %+v", s)
	}
	e.do("PUT", "/api/v1/sessions/"+sid+"/cursor", e.key, map[string]any{"file": ".env.local", "line": 1})
	s = <-events
	if s.Cursor == nil || s.Cursor.File != "" || s.Cursor.Line != 0 || !s.Cursor.Private {
		t.Fatalf("excluded cursor file: want {private:true} only, got %+v", s.Cursor)
	}
	// A file that isn't shared: the plugin sends {private:true}; nothing else is kept.
	e.do("PUT", "/api/v1/sessions/"+sid+"/cursor", e.key, map[string]any{"private": true, "line": 9})
	s = <-events
	if s.Cursor == nil || !s.Cursor.Private || s.Cursor.Line != 0 {
		t.Fatalf("private cursor: %+v", s.Cursor)
	}

	// End → frozen: final manifest has `ended`, live.json says so, the stream closes, writes stop.
	code, out = e.do("POST", "/api/v1/sessions/"+sid+"/end", e.key, nil)
	if code != 200 {
		t.Fatalf("end: %d %v", code, out)
	}
	final := out["final"].(string)
	if out["link"] != "https://example.test/#s="+final {
		t.Fatalf("frozen link %v", out["link"])
	}
	s = <-events
	if !s.Ended || s.Final != final {
		t.Fatalf("end event: %+v", s)
	}
	if _, open := <-events; open {
		t.Fatal("SSE stream not closed after end")
	}
	code, fb, _ := e.get("/snapshots/" + final + "/manifest.json")
	fm, err := snapshot.Decode(fb, final)
	if code != 200 || err != nil || fm.Ended == "" || len(fm.Files) != 1 {
		t.Fatalf("final manifest: %d %v %s", code, err, fb)
	}
	if code, _, _ := e.get("/snapshots/" + final + "/blobs/" + snapshot.Hash(mainGo2)); code != 200 {
		t.Fatal("final blob")
	}
	// Old live manifests are dropped once frozen.
	if code, _, _ := e.get("/snapshots/" + m1 + "/manifest.json"); code != 404 {
		t.Fatal("live manifest kept after end")
	}
	if code, _ := e.do("PATCH", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"base": m2}); code != 409 {
		t.Fatal("write after end")
	}
	if code, _ := e.do("PUT", "/api/v1/sessions/"+sid+"/cursor", e.key, map[string]any{"file": "main.go"}); code != 409 {
		t.Fatal("cursor after end")
	}
	// Ending twice is idempotent.
	_, out = e.do("POST", "/api/v1/sessions/"+sid+"/end", e.key, nil)
	if out["final"] != final {
		t.Fatal("second end changed the snapshot")
	}
}

func TestSessionsAreScopedToAccount(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.st.DB.Exec(`INSERT INTO accounts(id,name,role,created) VALUES(2,'other','user',0)`)
	other, _, _ := e.st.CreateKey(ctx, 2, "b", nil, nil)
	_, out := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "a"})
	sid := out["id"].(string)
	for _, c := range []struct{ m, p string }{
		{"PUT", "/api/v1/sessions/" + sid + "/manifest"},
		{"PATCH", "/api/v1/sessions/" + sid + "/manifest"},
		{"PUT", "/api/v1/sessions/" + sid + "/cursor"},
		{"POST", "/api/v1/sessions/" + sid + "/end"},
	} {
		if code, _ := e.do(c.m, c.p, other, map[string]any{}); code != 404 {
			t.Errorf("%s %s by another account: %d", c.m, c.p, code)
		}
	}
	_, out = e.do("GET", "/api/v1/sessions", other, nil)
	if strings.Contains(out["_raw"].(string), sid) {
		t.Fatal("other account lists the session")
	}
}

func TestPublicHandlerAndStatic(t *testing.T) {
	e := newEnv(t)
	pub := httptest.NewServer(e.srv.Handler(true))
	defer pub.Close()
	req, _ := http.NewRequest("POST", pub.URL+"/api/v1/sessions", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+e.key)
	res, _ := http.DefaultClient.Do(req)
	if res.StatusCode != 404 {
		t.Fatalf("public listener serves ingest: %d", res.StatusCode)
	}
	for path, want := range map[string]int{
		"/":                           200,
		"/index.html":                 200,
		"/out/a.js":                   200,
		"/out/":                       404, // no listings
		"/extensions/":                404,
		"/../../etc/passwd":           404,
		"/snapshots/../codeshow.db":   404,
		"/snapshots/zz/manifest.json": 404,
		"/live/AAAA/live.json":        404,
		"/live/abcdefghijklmnopqrstuvwxyz/live.json":                             404,
		"/snapshots/" + strings.Repeat("a", 64) + "/blobs/..%2f..%2fcodeshow.db": 404,
	} {
		code, b, _ := e.get(path)
		if code != want {
			t.Errorf("GET %s = %d (%s), want %d", path, code, b, want)
		}
	}
	if _, b, _ := e.get("/"); string(b) != "<!doctype html>viewer" {
		t.Fatalf("index: %s", b)
	}
	// Security and cache headers on the viewer bundle.
	for path, cache := range map[string]string{
		"/":                         "no-cache",
		"/index.html":               "no-cache",
		"/out/a.js":                 "public, max-age=3600",
		"/app-ABCDEFGH.js":          "public, max-age=31536000, immutable",
		"/chunks/chunk-ABCDEFGH.js": "public, max-age=31536000, immutable",
	} {
		res, err := http.Get(e.ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		h := res.Header
		if h.Get("Content-Security-Policy") != ViewerCSP || h.Get("X-Content-Type-Options") != "nosniff" ||
			h.Get("Referrer-Policy") != "no-referrer" || h.Get("Cache-Control") != cache {
			t.Errorf("GET %s headers: CSP %q nosniff %q referrer %q cache %q (want %q)", path,
				h.Get("Content-Security-Policy"), h.Get("X-Content-Type-Options"), h.Get("Referrer-Policy"), h.Get("Cache-Control"), cache)
		}
	}
}

func TestViewerGzip(t *testing.T) {
	e := newEnv(t)
	big := strings.Repeat("console.log('codeshow');\n", 400)
	e.srv.o.Viewer.(fstest.MapFS)["app-ZZZZZZZZ.js"] = &fstest.MapFile{Data: []byte(big)}
	req, _ := http.NewRequest("GET", e.ts.URL+"/app-ZZZZZZZZ.js", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	res, err := http.DefaultTransport.RoundTrip(req) // no transparent decompression
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.Header.Get("Content-Encoding") != "gzip" || !strings.HasPrefix(res.Header.Get("Content-Type"), "text/javascript") ||
		res.Header.Get("Content-Security-Policy") != ViewerCSP || len(body) >= len(big)/4 {
		t.Fatalf("gzip: enc %q type %q len %d", res.Header.Get("Content-Encoding"), res.Header.Get("Content-Type"), len(body))
	}
	zr, err := gzip.NewReader(bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != big {
		t.Fatal("gzip body does not round-trip")
	}
	// Without Accept-Encoding: plain.
	req.Header.Del("Accept-Encoding")
	res, _ = http.DefaultTransport.RoundTrip(req)
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.Header.Get("Content-Encoding") != "" || string(body) != big {
		t.Fatalf("plain: enc %q len %d", res.Header.Get("Content-Encoding"), len(body))
	}
}

// The viewer's index.html carries the same CSP in a <meta> tag, for static hosts (GitHub Pages)
// that cannot send headers. The two must not drift apart.
func TestViewerMetaCSPMatchesHeader(t *testing.T) {
	b, err := os.ReadFile("../../viewer/web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`http-equiv="Content-Security-Policy" content="([^"]+)"`).FindSubmatch(b)
	if m == nil {
		t.Fatal("viewer/web/index.html has no CSP meta tag")
	}
	if string(m[1]) != ViewerCSP {
		t.Fatalf("meta CSP %q != server CSP %q", m[1], ViewerCSP)
	}
	for _, bad := range []string{"'unsafe-eval'", "script-src 'self' 'unsafe-inline'", "http:", "https:", "*"} {
		if strings.Contains(ViewerCSP, bad) {
			t.Fatalf("viewer CSP allows %s", bad)
		}
	}
}

func TestIdleSessionsEnd(t *testing.T) {
	e := newEnv(t)
	_, out := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "idle"})
	sid := out["id"].(string)
	e.st.DB.Exec(`UPDATE sessions SET updated=? WHERE id=?`, time.Now().Add(-13*time.Hour).Unix(), sid)
	ids, err := e.st.EndIdle(context.Background(), 12*time.Hour)
	if err != nil || len(ids) != 1 || ids[0] != sid {
		t.Fatalf("EndIdle: %v %v", ids, err)
	}
	ss, _ := e.st.GetSession(context.Background(), sid)
	if ss.Ended == nil || ss.Final == "" {
		t.Fatal("not frozen")
	}
}
