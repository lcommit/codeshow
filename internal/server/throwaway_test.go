package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// syncBuf is a goroutine-safe log buffer.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// tenv is a server with throwaway settings, restartable on the same data directory.
type tenv struct {
	*env
	dir    string
	tw     config.Throwaway
	limits config.Limits
	log    *syncBuf
	clock  *time.Time
}

func throwawayDefaults() config.Throwaway {
	c := &config.Config{Throwaway: config.Throwaway{Anonymous: true}}
	return c.EffectiveThrowaway()
}

func newTEnv(t *testing.T, tw config.Throwaway, limits config.Limits) *tenv {
	t.Helper()
	te := &tenv{dir: t.TempDir(), tw: tw, limits: limits, log: &syncBuf{}}
	te.start(t)
	ctx := context.Background()
	if _, err := te.st.EnsureAdmin(ctx); err != nil {
		t.Fatal(err)
	}
	key, _, err := te.st.CreateKey(ctx, 1, "test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	te.key = key
	return te
}

// start opens the store and a server on te.dir (again, after stop: a restart).
func (te *tenv) start(t *testing.T) {
	t.Helper()
	st, err := store.Open(te.dir)
	if err != nil {
		t.Fatal(err)
	}
	if te.clock != nil {
		st.SetClock(func() time.Time { return *te.clock })
	}
	srv := New(Options{Store: st, PublicURL: "https://example.test/", Throwaway: te.tw, Limits: te.limits,
		Logger: slog.New(slog.NewTextHandler(te.log, nil))})
	ts := httptest.NewServer(srv.Handler(false))
	key := ""
	if te.env != nil {
		key = te.key
	}
	te.env = &env{t: t, st: st, srv: srv, ts: ts, key: key}
	t.Cleanup(func() { ts.Close(); st.Close() })
}

func (te *tenv) stop() {
	te.ts.Close()
	te.st.Close()
}

// anon creates an anonymous session; returns id and token.
func (te *tenv) anon(t *testing.T, hdr ...string) (string, string) {
	t.Helper()
	code, out := te.doH("POST", "/api/v1/throwaway", "", map[string]string{"title": "anon"}, hdr...)
	if code != 201 {
		t.Fatalf("create anonymous: %d %v", code, out)
	}
	return out["id"].(string), out["token"].(string)
}

// doH is do with extra headers (name, value pairs).
func (e *env) doH(method, path, key string, body any, hdr ...string) (int, map[string]any) {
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
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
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
	out["_retry"] = res.Header.Get("Retry-After")
	return res.StatusCode, out
}

// push uploads the files and sets them as the session's manifest; returns the manifest hash.
func (e *env) push(t *testing.T, key, id string, files map[string][]byte) string {
	t.Helper()
	var blobs [][]byte
	var list []snapshot.File
	for p, c := range files {
		blobs = append(blobs, c)
		list = append(list, file(p, c))
	}
	if code, out := e.do("POST", "/api/v1/blobs", key, frames(blobs...)); code != 200 {
		t.Fatalf("blobs: %d %v", code, out)
	}
	code, out := e.do("PUT", "/api/v1/sessions/"+id+"/manifest", key, map[string]any{"files": list})
	if code != 200 {
		t.Fatalf("manifest: %d %v", code, out)
	}
	return out["manifest"].(string)
}

func TestThrowawayDisabledByDefault(t *testing.T) {
	e := newEnv(t)
	code, out := e.do("POST", "/api/v1/throwaway", "", map[string]string{"title": "x"})
	if code != 404 || !strings.Contains(out["_raw"].(string), "not enabled") {
		t.Fatalf("anonymous while disabled: %d %v", code, out)
	}
	_, b, _ := e.get("/site.json")
	if !strings.Contains(string(b), `"throwaway":"keyed"`) {
		t.Fatalf("site.json: %s", b)
	}
	// Keyed throwaway works on every server.
	code, out = e.do("POST", "/api/v1/sessions", e.key, map[string]any{"title": "k", "throwaway": true})
	if code != 201 || out["throwaway"] != true {
		t.Fatalf("keyed throwaway: %d %v", code, out)
	}
}

// TestThrowawayTokenScope: a cs_tmp_ token reaches only its own session, and none of the keyed
// endpoints; it is stored hashed and never logged.
func TestThrowawayTokenScope(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	_, b, _ := te.get("/site.json")
	if !strings.Contains(string(b), `"throwaway":"anonymous"`) {
		t.Fatalf("site.json: %s", b)
	}
	// Two anonymous sessions from two addresses (no trusted proxy here, so use a second
	// server-side identity: create B after lifting the per-address limit for this test).
	te.srv.o.Throwaway.ConcurrentPerIP = 0
	te.srv.o.Throwaway.SessionsPerIPPerHour = 0
	idA, tokA := te.anon(t)
	idB, tokB := te.anon(t)
	if !strings.HasPrefix(tokA, store.TempPrefix) || len(tokA) != len(store.TempPrefix)+52 || tokA == tokB {
		t.Fatalf("token format: %q", tokA[:10])
	}
	secretA := []byte("A's secret file " + idA)
	secretB := []byte("B's secret file " + idB)
	te.push(t, tokA, idA, map[string][]byte{"a.txt": secretA})
	hB := te.push(t, tokB, idB, map[string][]byte{"b.txt": secretB})

	// A cannot push to, end or delete B.
	for _, c := range []struct{ method, path string }{
		{"PUT", "/api/v1/sessions/" + idB + "/manifest"},
		{"PATCH", "/api/v1/sessions/" + idB + "/manifest"},
		{"PUT", "/api/v1/sessions/" + idB + "/cursor"},
		{"POST", "/api/v1/sessions/" + idB + "/end"},
		{"DELETE", "/api/v1/sessions/" + idB},
	} {
		body := map[string]any{"files": []snapshot.File{file("x.txt", secretA)}, "base": hB}
		if c.path[len(c.path)-6:] == "cursor" {
			body = map[string]any{"file": "a.txt", "line": 1}
		}
		if code, out := te.do(c.method, c.path, tokA, body); code != 404 {
			t.Fatalf("A on B %s %s: %d %v", c.method, c.path, code, out)
		}
	}
	// A cannot read B's blob through the missing-blob answer or reference it in a manifest.
	code, out := te.do("POST", "/api/v1/blobs/missing", tokA, map[string]any{"hashes": []string{snapshot.Hash(secretB)}})
	if code != 200 || len(out["missing"].([]any)) != 1 {
		t.Fatalf("missing-blob oracle: %d %v", code, out)
	}
	code, out = te.do("PUT", "/api/v1/sessions/"+idA+"/manifest", tokA, map[string]any{"files": []snapshot.File{file("stolen.txt", secretB)}})
	if code != 409 {
		t.Fatalf("A referenced B's blob: %d %v", code, out)
	}
	// A cannot use any keyed endpoint.
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/v1/whoami"}, {"GET", "/api/v1/usage"}, {"GET", "/api/v1/sessions"}, {"POST", "/api/v1/sessions"},
	} {
		code, out := te.do(c.method, c.path, tokA, map[string]any{"title": "x"})
		if code != 403 || !strings.Contains(out["_raw"].(string), "only push to its own session") {
			t.Fatalf("token on %s %s: %d %v", c.method, c.path, code, out)
		}
	}
	// A cannot touch a keyed session; the key cannot touch A.
	code, out = te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "keyed"})
	if code != 201 {
		t.Fatal(code, out)
	}
	kid := out["id"].(string)
	if code, _ := te.do("PUT", "/api/v1/sessions/"+kid+"/cursor", tokA, map[string]any{}); code != 404 {
		t.Fatalf("token on keyed session: %d", code)
	}
	if code, _ := te.do("DELETE", "/api/v1/sessions/"+idA, te.key, nil); code != 404 {
		t.Fatalf("key on anonymous session: %d", code)
	}
	code, out = te.do("GET", "/api/v1/sessions", te.key, nil)
	if strings.Contains(out["_raw"].(string), idA) || strings.Contains(out["_raw"].(string), idB) {
		t.Fatalf("keyed listing shows anonymous sessions: %v", out)
	}
	// Forged and wrong tokens.
	for _, bad := range []string{store.TempPrefix + strings.Repeat("a", 52), store.TempPrefix, tokA + "x"} {
		if code, out := te.do("PUT", "/api/v1/sessions/"+idA+"/cursor", bad, map[string]any{}); code != 401 {
			t.Fatalf("bad token: %d %v", code, out)
		}
	}
	// A ends itself; B is untouched; A's token is dead.
	if code, out := te.do("POST", "/api/v1/sessions/"+idA+"/end", tokA, nil); code != 200 || out["deleted"] != idA || out["final"] != nil {
		t.Fatalf("end A: %d %v", code, out)
	}
	if code, out := te.do("PUT", "/api/v1/sessions/"+idA+"/cursor", tokA, map[string]any{}); code != 401 || !strings.Contains(out["_raw"].(string), "has ended") {
		t.Fatalf("dead token: %d %v", code, out)
	}
	if code, _, _ := te.get("/live/" + idB + "/live.json"); code != 200 {
		t.Fatalf("B gone after A ended: %d", code)
	}
	// Tokens: hashed only (byte-search every file of the data dir), never logged.
	te.stop()
	filepath.WalkDir(te.dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			for _, tok := range []string{tokA, tokB, tokA[len(store.TempPrefix):], tokB[len(store.TempPrefix):]} {
				if bytes.Contains(b, []byte(tok)) {
					t.Fatalf("token found in %s", p)
				}
			}
		}
		return nil
	})
	if l := te.log.String(); strings.Contains(l, tokA[len(store.TempPrefix):]) || strings.Contains(l, tokB[len(store.TempPrefix):]) {
		t.Fatal("token in the log")
	}
}

func TestThrowawayAnonymousLimits(t *testing.T) {
	tw := throwawayDefaults()
	tw.MaxFiles, tw.MaxBytes, tw.MaxFileSize = 3, 100, 40
	tw.PushRate = 1 // burst 10
	tw.MaxViewers = 1
	te := newTEnv(t, tw, config.Limits{TrustedProxies: []string{"127.0.0.1/32", "::1/128"}})
	ip := func(a string) []string { return []string{"X-Forwarded-For", a} }

	// Concurrent per address: 1.
	id1, tok1 := te.anon(t, ip("203.0.113.1")...)
	code, out := te.doH("POST", "/api/v1/throwaway", "", map[string]string{}, ip("203.0.113.1")...)
	if code != 429 || out["_retry"] == "" || !strings.Contains(out["_raw"].(string), "already have") {
		t.Fatalf("concurrent per address: %d %v", code, out)
	}
	// Per address per hour: 3 (stop each before the next).
	te.do("DELETE", "/api/v1/sessions/"+id1, tok1, nil)
	for i := 0; i < 2; i++ {
		id, tok := te.anon(t, ip("203.0.113.1")...)
		te.do("DELETE", "/api/v1/sessions/"+id, tok, nil)
	}
	code, out = te.doH("POST", "/api/v1/throwaway", "", map[string]string{}, ip("203.0.113.1")...)
	if code != 429 || !strings.Contains(out["_raw"].(string), "last hour") {
		t.Fatalf("per hour: %d %v", code, out)
	}
	// Another address is not affected (X-Forwarded-For from a trusted proxy is honoured).
	id2, tok2 := te.anon(t, ip("203.0.113.2")...)

	// Project caps: file size (blob and manifest), file count, total bytes.
	big := bytes.Repeat([]byte("x"), 41)
	code, out = te.do("POST", "/api/v1/blobs", tok2, frames(big))
	if code != 422 || !strings.Contains(out["_raw"].(string), "larger than 40") {
		t.Fatalf("file size: %d %v", code, out)
	}
	small := [][]byte{[]byte("one 1"), []byte("two 22"), []byte("three 333"), []byte("four 4444")}
	if code, out := te.do("POST", "/api/v1/blobs", tok2, frames(small...)); code != 200 {
		t.Fatalf("small blobs: %d %v", code, out)
	}
	var four []snapshot.File
	for i, c := range small {
		four = append(four, file(string(rune('a'+i))+".txt", c))
	}
	if code, out := te.do("PUT", "/api/v1/sessions/"+id2+"/manifest", tok2, map[string]any{"files": four}); code != 413 || !strings.Contains(out["_raw"].(string), "too many files") {
		t.Fatalf("max files: %d %v", code, out)
	}
	mid := [][]byte{bytes.Repeat([]byte("a"), 40), bytes.Repeat([]byte("b"), 40), bytes.Repeat([]byte("c"), 30)}
	te.do("POST", "/api/v1/blobs", tok2, frames(mid...))
	if code, out := te.do("PUT", "/api/v1/sessions/"+id2+"/manifest", tok2, map[string]any{"files": []snapshot.File{file("a", mid[0]), file("b", mid[1]), file("c", mid[2])}}); code != 413 || !strings.Contains(out["_raw"].(string), "too large") {
		t.Fatalf("max bytes: %d %v", code, out)
	}
	// A keyed session on the same server keeps the normal limits.
	code, out = te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "k", "throwaway": true})
	kid := out["id"].(string)
	te.push(t, te.key, kid, map[string][]byte{"big.txt": big, "a": mid[0], "b": mid[1], "c": mid[2]})

	// Max viewers per anonymous session: 1 waiting viewer.
	h := te.push(t, tok2, id2, map[string][]byte{"a.txt": small[0]})
	_ = h
	got := make(chan int, 1)
	go func() {
		res, err := http.Get(te.ts.URL + "/live/" + id2 + "/live.json?after=999&wait=3")
		if err == nil {
			res.Body.Close()
			got <- res.StatusCode
		}
	}()
	time.Sleep(300 * time.Millisecond)
	res, err := http.Get(te.ts.URL + "/live/" + id2 + "/live.json?after=999&wait=1")
	if err != nil || res.StatusCode != 429 {
		t.Fatalf("second viewer: %v %v", err, res.StatusCode)
	}
	res.Body.Close()
	<-got

	// Push rate: burst 10 at 1/s, then 429.
	limited := false
	for i := 0; i < 30; i++ {
		code, _ := te.do("PUT", "/api/v1/sessions/"+id2+"/cursor", tok2, map[string]any{"file": "a.txt", "line": i + 1})
		if code == 429 {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("push rate not enforced")
	}
	// The keyed key is not throttled by it.
	if code, _ := te.do("PUT", "/api/v1/sessions/"+kid+"/cursor", te.key, map[string]any{"file": "a", "line": 1}); code != 200 {
		t.Fatalf("keyed push throttled: %d", code)
	}
}

func TestThrowawayGlobalCaps(t *testing.T) {
	tw := throwawayDefaults()
	tw.ConcurrentPerIP, tw.SessionsPerIPPerHour = -1, -1
	tw = (&config.Config{Throwaway: tw}).EffectiveThrowaway()
	tw.MaxSessions = 2
	tw.MaxTotalBytes = 50
	te := newTEnv(t, tw, config.Limits{})
	idA, tokA := te.anon(t)
	te.anon(t)
	code, out := te.do("POST", "/api/v1/throwaway", "", map[string]string{})
	if code != 503 || !strings.Contains(out["_raw"].(string), "no room") {
		t.Fatalf("max sessions: %d %v", code, out)
	}
	// Total bytes: uploads beyond the server-wide cap are refused.
	if code, out := te.do("POST", "/api/v1/blobs", tokA, frames(bytes.Repeat([]byte("q"), 30))); code != 200 {
		t.Fatalf("first upload: %d %v", code, out)
	}
	code, out = te.do("POST", "/api/v1/blobs", tokA, frames(bytes.Repeat([]byte("r"), 30)))
	if code != 413 || !strings.Contains(out["_raw"].(string), "space for throwaway sessions is full") {
		t.Fatalf("total bytes upload: %d %v", code, out)
	}
	// Ending one frees a slot; a full byte budget refuses new sessions too.
	te.do("DELETE", "/api/v1/sessions/"+idA, tokA, nil)
	te.srv.o.Throwaway.MaxTotalBytes = 1
	id3, tok3 := te.anon(t)
	te.do("POST", "/api/v1/blobs", tok3, frames([]byte("zz")))
	te.do("DELETE", "/api/v1/sessions/"+id3, tok3, nil)
	// With bytes held near the cap, new sessions are refused at creation.
	te.srv.o.Throwaway.MaxTotalBytes = 50
	id4, tok4 := te.anon(t)
	te.push(t, tok4, id4, map[string][]byte{"f.txt": bytes.Repeat([]byte("f"), 50)})
	code, out = te.do("POST", "/api/v1/throwaway", "", map[string]string{})
	if code != 503 || out["_retry"] == "" {
		t.Fatalf("byte cap full at creation: %d %v", code, out)
	}
}

// TestThrowawayReaper: idle and maximum-length expiry, decided from the database, across a
// server restart, plus the real background reaper with tiny durations.
func TestThrowawayReaper(t *testing.T) {
	now := time.Now()
	tw := throwawayDefaults()
	tw.ConcurrentPerIP, tw.SessionsPerIPPerHour = 0, 0
	tw.IdleTimeout.Duration = 10 * time.Second
	tw.MaxDuration.Duration = 60 * time.Second
	te := &tenv{dir: t.TempDir(), tw: tw, log: &syncBuf{}, clock: &now}
	te.start(t)
	te.st.EnsureAdmin(context.Background())
	te.key, _, _ = te.st.CreateKey(context.Background(), 1, "k", nil, nil)

	idleID, idleTok := te.anon(t)
	te.push(t, idleTok, idleID, map[string][]byte{"idle.txt": []byte("idle " + idleID)})
	busyID, busyTok := te.anon(t)
	_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "keyed", "throwaway": true})
	keyedID := out["id"].(string)
	_, out = te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "normal"})
	normalID := out["id"].(string)

	// Restart: the server goes away for 20 s of (fake) time.
	te.stop()
	now = now.Add(20 * time.Second)
	te.start(t)
	te.do("PUT", "/api/v1/sessions/"+busyID+"/cursor", busyTok, map[string]any{"file": "a", "line": 1})
	te.srv.reap(context.Background())
	for id, want := range map[string]int{idleID: 404, keyedID: 404, busyID: 200, normalID: 200} {
		if code, _, _ := te.get("/live/" + id + "/live.json"); code != want {
			t.Fatalf("after idle: %s = %d, want %d", id, code, want)
		}
	}
	// Keep pushing to busy; the maximum length still ends it.
	for i := 0; i < 7; i++ {
		now = now.Add(9 * time.Second)
		te.do("PUT", "/api/v1/sessions/"+busyID+"/cursor", busyTok, map[string]any{"file": "a", "line": i + 2})
		te.srv.reap(context.Background())
	}
	if code, _, _ := te.get("/live/" + busyID + "/live.json"); code != 404 {
		t.Fatalf("max duration: %d", code)
	}
	if code, _, _ := te.get("/live/" + normalID + "/live.json"); code != 200 {
		t.Fatal("the reaper touched a normal session")
	}

	// The real background reaper with real tiny durations.
	tw2 := throwawayDefaults()
	tw2.IdleTimeout.Duration = 1 * time.Second
	te2 := newTEnv(t, tw2, config.Limits{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go te2.srv.Background(ctx, 0)
	id, _ := te2.anon(t)
	deadline := time.Now().Add(6 * time.Second)
	for {
		if code, _, _ := te2.get("/live/" + id + "/live.json"); code == 404 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("background reaper did not delete the idle session")
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// walk lists every file under dir with its size.
func walk(t *testing.T, dir string) []string {
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			if !strings.HasPrefix(filepath.Base(p), "codeshow.db") { // the database is checked by rows
				out = append(out, rel)
			}
		}
		return nil
	})
	sort.Strings(out)
	return out
}

func rowCounts(t *testing.T, st *store.Store) map[string]int {
	out := map[string]int{}
	for _, tb := range []string{"accounts", "keys", "sessions", "manifests", "manifest_blobs", "blobs", "account_blobs", "anon_tokens"} {
		var n int
		if err := st.DB.QueryRow(`SELECT count(*) FROM ` + tb).Scan(&n); err != nil {
			t.Fatal(err)
		}
		out[tb] = n
	}
	return out
}

// TestThrowawayDeletionLeavesNothing: after a throwaway session ends, its rows, files and
// content are gone from the data directory (anonymous and keyed).
func TestThrowawayDeletionLeavesNothing(t *testing.T) {
	for _, kind := range []string{"anonymous", "keyed"} {
		t.Run(kind, func(t *testing.T) {
			te := newTEnv(t, throwawayDefaults(), config.Limits{})
			// A permanent snapshot exists before (it must survive untouched).
			_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "permanent"})
			pid := out["id"].(string)
			te.push(t, te.key, pid, map[string][]byte{"keep.txt": []byte("permanent content")})
			te.do("POST", "/api/v1/sessions/"+pid+"/end", te.key, nil)
			beforeFiles, beforeRows := walk(t, te.dir), rowCounts(t, te.st)

			var id, tok string
			if kind == "anonymous" {
				id, tok = te.anon(t)
			} else {
				_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "MARKER-TITLE-ZQX", "throwaway": true})
				id, tok = out["id"].(string), te.key
			}
			marker := "MARKER-CONTENT-QWZ-" + kind
			for i := 0; i < 3; i++ { // three versions: superseded manifests and blobs too
				te.push(t, tok, id, map[string][]byte{"secret/MARKER-PATH-ZZQ.txt": []byte(marker + strings.Repeat("!", i)), "b.txt": []byte(marker + " b")})
			}
			te.do("PUT", "/api/v1/sessions/"+id+"/cursor", tok, map[string]any{"file": "b.txt", "line": 1})
			if walk(t, te.dir)[0] == beforeFiles[0] && len(walk(t, te.dir)) == len(beforeFiles) {
				t.Fatal("pushing stored no files?")
			}
			if code, out := te.do("DELETE", "/api/v1/sessions/"+id, tok, nil); code != 200 {
				t.Fatalf("delete: %d %v", code, out)
			}
			afterFiles, afterRows := walk(t, te.dir), rowCounts(t, te.st)
			if strings.Join(afterFiles, ",") != strings.Join(beforeFiles, ",") {
				t.Fatalf("files left behind:\nbefore %v\nafter  %v", beforeFiles, afterFiles)
			}
			for k, v := range beforeRows {
				if afterRows[k] != v {
					t.Fatalf("rows left in %s: before %d after %d", k, v, afterRows[k])
				}
			}
			var live int
			te.st.DB.QueryRow(`SELECT count(*) FROM anon_creations WHERE session_id IS NOT NULL`).Scan(&live)
			if live != 0 {
				t.Fatal("address record still linked to the deleted session")
			}
			// No byte of it anywhere in the data directory (database and WAL included).
			te.stop()
			filepath.WalkDir(te.dir, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() {
					b, _ := os.ReadFile(p)
					for _, m := range []string{marker, "MARKER-PATH-ZZQ", "MARKER-TITLE-ZQX", id} {
						if bytes.Contains(b, []byte(m)) {
							t.Fatalf("%q still in %s", m, p)
						}
					}
				}
				return nil
			})
			te.start(t)
			if code, b, _ := te.get("/snapshots/" + snapshot.Hash([]byte("x")) + "/manifest.json"); code != 404 {
				t.Fatal(code, string(b))
			}
			list, _ := te.st.ListFinal(context.Background(), 0)
			if len(list) != 1 {
				t.Fatalf("snapshots: %d (a throwaway session must never be frozen)", len(list))
			}
		})
	}
}

// TestThrowawayDedupSafety: a blob shared by a throwaway session and a permanent snapshot
// survives the throwaway delete; a blob only the throwaway session used is gone.
func TestThrowawayDedupSafety(t *testing.T) {
	for _, kind := range []string{"anonymous", "keyed"} {
		t.Run(kind, func(t *testing.T) {
			te := newTEnv(t, throwawayDefaults(), config.Limits{})
			shared := []byte("shared content between a snapshot and a throwaway session")
			only := []byte("only the throwaway session has this " + kind)
			_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "permanent"})
			pid := out["id"].(string)
			te.push(t, te.key, pid, map[string][]byte{"shared.txt": shared})
			_, out = te.do("POST", "/api/v1/sessions/"+pid+"/end", te.key, nil)
			final := out["final"].(string)

			var id, tok string
			if kind == "anonymous" {
				id, tok = te.anon(t)
			} else {
				_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "t", "throwaway": true})
				id, tok = out["id"].(string), te.key
			}
			h := te.push(t, tok, id, map[string][]byte{"shared.txt": shared, "only.txt": only})
			if code, _, hdr := te.get("/snapshots/" + h + "/blobs/" + snapshot.Hash(only)); code != 200 || hdr.Get("Cache-Control") != "no-store" {
				t.Fatalf("throwaway blob while live: %d %q", code, hdr.Get("Cache-Control"))
			}
			if code, _, hdr := te.get("/snapshots/" + h + "/manifest.json"); code != 200 || hdr.Get("Cache-Control") != "no-store" || hdr.Get("ETag") != "" {
				t.Fatalf("throwaway manifest while live: %d %v", code, hdr)
			}
			te.do("DELETE", "/api/v1/sessions/"+id, tok, nil)

			if code, b, hdr := te.get("/snapshots/" + final + "/blobs/" + snapshot.Hash(shared)); code != 200 || !bytes.Equal(b, shared) || !strings.Contains(hdr.Get("Cache-Control"), "immutable") {
				t.Fatalf("shared blob of the permanent snapshot: %d", code)
			}
			if _, err := te.st.ReadBlob(snapshot.Hash(shared)); err != nil {
				t.Fatal("shared blob file removed")
			}
			if _, err := te.st.ReadBlob(snapshot.Hash(only)); err == nil {
				t.Fatal("throwaway-only blob file survived")
			}
			for _, p := range []string{"/snapshots/" + h + "/manifest.json", "/snapshots/" + h + "/blobs/" + snapshot.Hash(only), "/snapshots/" + h + "/blobs/" + snapshot.Hash(shared)} {
				if code, _, _ := te.get(p); code != 404 {
					t.Fatalf("%s after delete: %d", p, code)
				}
			}
			if kind == "keyed" {
				// The account still owns the shared blob (its snapshot uses it), not the other.
				if ok, _ := te.st.AccountHasBlob(context.Background(), 1, snapshot.Hash(shared)); !ok {
					t.Fatal("owner lost the shared blob")
				}
				if ok, _ := te.st.AccountHasBlob(context.Background(), 1, snapshot.Hash(only)); ok {
					t.Fatal("owner still owns the throwaway-only blob")
				}
			}
		})
	}
}

// TestThrowawayViewerEnd: the viewer API of a throwaway session while live and after it ends;
// a dead link answers exactly like one that never existed; nothing freezes it.
func TestThrowawayViewerEnd(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	id, tok := te.anon(t)
	h := te.push(t, tok, id, map[string][]byte{"a.txt": []byte("hello")})
	code, b, _ := te.get("/live/" + id + "/live.json")
	var st map[string]any
	json.Unmarshal(b, &st)
	if code != 200 || st["throwaway"] != true || st["manifest"] != h {
		t.Fatalf("live: %d %s", code, b)
	}
	// A waiting viewer is told it ended, with nothing else.
	type res struct {
		code int
		body string
	}
	waiting := make(chan res, 1)
	go func() {
		r, err := http.Get(te.ts.URL + "/live/" + id + "/live.json?after=" + jsonNum(st["seq"]) + "&wait=10")
		if err != nil {
			waiting <- res{0, err.Error()}
			return
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		waiting <- res{r.StatusCode, string(b)}
	}()
	time.Sleep(300 * time.Millisecond)
	if code, out := te.do("DELETE", "/api/v1/sessions/"+id, tok, nil); code != 200 {
		t.Fatal(code, out)
	}
	w := <-waiting
	var end map[string]any
	json.Unmarshal([]byte(w.body), &end)
	if w.code != 200 || end["ended"] != true || end["throwaway"] != true || end["final"] != nil || end["manifest"] != nil || end["title"] != "" || end["cursor"] != nil {
		t.Fatalf("waiting viewer: %d %s", w.code, w.body)
	}
	// Later requests: identical to a never-existing id.
	dead := "/live/" + id
	never := "/live/" + store.RandomID(16)
	for _, suffix := range []string{"/live.json", "/live.json?after=0&wait=1", "/events"} {
		c1, b1, h1 := te.get(dead + suffix)
		c2, b2, h2 := te.get(never + suffix)
		if c1 != 404 || c1 != c2 || string(b1) != string(b2) || h1.Get("Content-Type") != h2.Get("Content-Type") {
			t.Fatalf("%s: dead %d %q, never %d %q", suffix, c1, b1, c2, b2)
		}
	}
	if code, _, _ := te.get("/snapshots/" + h + "/manifest.json"); code != 404 {
		t.Fatalf("manifest after end: %d", code)
	}

	// Keyed throwaway: "end" deletes (no final), the operator's takedown deletes, the old
	// idle-ender never freezes it, and Server.EndSession (dashboard) deletes too.
	for _, how := range []string{"end", "takedown", "endsession", "endidle"} {
		_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": how, "throwaway": true})
		kid := out["id"].(string)
		te.push(t, te.key, kid, map[string][]byte{"k.txt": []byte(how)})
		switch how {
		case "end":
			code, out := te.do("POST", "/api/v1/sessions/"+kid+"/end", te.key, nil)
			if code != 200 || out["deleted"] != kid || out["final"] != nil || out["link"] != nil {
				t.Fatalf("end: %d %v", code, out)
			}
		case "takedown":
			ss, err := te.st.TakeDown(context.Background(), "https://example.test/#live="+kid, "bad")
			if err != nil || !ss.Deleted {
				t.Fatalf("takedown: %v %v", err, ss)
			}
			te.srv.SessionChanged(context.Background(), kid) // what the web UI does (the CLI: epoch poll)
		case "endsession":
			ss, err := te.srv.EndSession(context.Background(), kid)
			if err != nil || !ss.Deleted {
				t.Fatalf("EndSession: %v", err)
			}
		case "endidle":
			if _, err := te.st.EndIdle(context.Background(), -time.Hour); err != nil {
				t.Fatal(err)
			}
			if _, err := te.st.EndSession(context.Background(), kid); err != store.ErrThrowaway {
				t.Fatalf("store.EndSession on throwaway: %v", err)
			}
			ss, _ := te.st.GetSession(context.Background(), kid)
			if ss.Ended != nil || ss.Final != "" {
				t.Fatal("EndIdle froze a throwaway session")
			}
			te.st.DeleteSession(context.Background(), 1, kid)
			te.srv.SessionChanged(context.Background(), kid)
		}
		if code, _, _ := te.get("/live/" + kid + "/live.json"); code != 404 {
			t.Fatalf("%s: live.json %d", how, code)
		}
	}
	if list, _ := te.st.ListFinal(context.Background(), 0); len(list) != 0 {
		t.Fatalf("a throwaway session was frozen: %v", list)
	}
}

// TestThrowawayPushRacesDelete: pushes in flight while the session is deleted fail cleanly
// (404/401), never 500, and leave nothing behind.
func TestThrowawayPushRacesDelete(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	te.srv.o.Throwaway.PushRate = 0
	id, tok := te.anon(t)
	te.push(t, tok, id, map[string][]byte{"a.txt": []byte("a")})
	var wg sync.WaitGroup
	codes := make(chan int, 200)
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				c := []byte("v" + string(rune('a'+g)) + strings.Repeat("x", i))
				code, _ := te.do("POST", "/api/v1/blobs", tok, frames(c))
				codes <- code
				code, _ = te.do("PUT", "/api/v1/sessions/"+id+"/manifest", tok, map[string]any{"files": []snapshot.File{file("a.txt", c)}})
				codes <- code
			}
		}(g)
	}
	time.Sleep(20 * time.Millisecond)
	te.do("DELETE", "/api/v1/sessions/"+id, tok, nil)
	wg.Wait()
	close(codes)
	for c := range codes {
		if c >= 500 {
			t.Fatalf("a racing push got %d\n%s", c, te.log.String())
		}
	}
	// Whatever a racing upload stored after the delete is unowned and goes with the next prune.
	if err := te.st.PruneThrowaway(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if files := walk(t, te.dir); len(files) != 0 {
		t.Fatalf("files left: %v", files)
	}
}

func jsonNum(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
