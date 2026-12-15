package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

// ---- fake GitHub OAuth provider ---------------------------------------------------------------------

type fakeGitHub struct {
	*httptest.Server
	mu     sync.Mutex
	next   githubUser            // who "authorizes" on the next authorize request
	codes  map[string]githubUser // code -> user (single use)
	tokens map[string]githubUser
	calls  []string
}

func newFakeGitHub(t *testing.T) *fakeGitHub {
	g := &fakeGitHub{codes: map[string]githubUser{}, tokens: map[string]githubUser{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /login/oauth/authorize", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		g.mu.Lock()
		defer g.mu.Unlock()
		g.calls = append(g.calls, "authorize")
		if q.Get("client_id") != "test-client" || q.Get("state") == "" || !strings.HasSuffix(q.Get("redirect_uri"), "/auth/github/callback") {
			http.Error(w, "bad authorize request", 400)
			return
		}
		code := store.RandomID(10)
		g.codes[code] = g.next
		http.Redirect(w, r, q.Get("redirect_uri")+"?code="+code+"&state="+url.QueryEscape(q.Get("state")), http.StatusFound)
	})
	mux.HandleFunc("POST /login/oauth/access_token", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.calls = append(g.calls, "token")
		u, ok := g.codes[r.PostFormValue("code")]
		delete(g.codes, r.PostFormValue("code"))
		if !ok || r.PostFormValue("client_secret") != "test-secret" || r.PostFormValue("client_id") != "test-client" {
			json.NewEncoder(w).Encode(map[string]string{"error": "bad_verification_code"})
			return
		}
		tok := "gho_" + store.RandomID(10)
		g.tokens[tok] = u
		json.NewEncoder(w).Encode(map[string]string{"access_token": tok, "token_type": "bearer"})
	})
	mux.HandleFunc("GET /user", func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		u, ok := g.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
		if !ok {
			http.Error(w, `{"message":"Bad credentials"}`, 401)
			return
		}
		json.NewEncoder(w).Encode(u)
	})
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

// ---- harness ------------------------------------------------------------------------------------------

type harness struct {
	t     *testing.T
	st    *store.Store
	srv   *server.Server
	web   *Web
	ts    *httptest.Server
	gh    *fakeGitHub
	mail  string
	cfg   *config.Config
	clock *time.Time
	logs  *bytes.Buffer
}

func newHarness(t *testing.T, mutate func(*config.Config)) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now()
	h := &harness{t: t, st: st, gh: newFakeGitHub(t), mail: filepath.Join(dir, "mail"), clock: &now, logs: &bytes.Buffer{}}
	st.SetClock(func() time.Time { return *h.clock })
	if _, err := st.EnsureAdmin(context.Background()); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c := config.Defaults()
	c.Hosted = true
	c.DataDir = filepath.Join(dir, "data")
	c.PublicURL = "http://" + ln.Addr().String() + "/"
	c.Auth.GitHub = config.GitHubAuth{ClientID: "test-client", ClientSecret: "test-secret",
		AuthorizeURL: h.gh.URL + "/login/oauth/authorize", TokenURL: h.gh.URL + "/login/oauth/access_token", APIURL: h.gh.URL}
	c.Auth.Email = config.EmailAuth{From: "codeshow <noreply@example.test>", CaptureDir: h.mail}
	c.Limits.KeyRate, c.Limits.IPRate = 1000, 1000
	if mutate != nil {
		mutate(c)
	}
	c.Finish()
	h.cfg = c
	log := slog.New(slog.NewTextHandler(h.logs, nil))
	h.srv = server.New(server.Options{Store: st, PublicURL: c.PublicURL, Logger: log, Mode: "hosted", Limits: c.EffectiveLimits(),
		MaxFiles: c.MaxFiles, MaxBytes: c.MaxBytes, Throwaway: c.EffectiveThrowaway()})
	h.web, err = New(Options{Store: st, Server: h.srv, Config: c, Logger: log, Now: func() time.Time { return *h.clock }})
	if err != nil {
		t.Fatal(err)
	}
	h.srv.SetWeb(h.web, h.web.Paths(), h.web.Site())
	h.ts = &httptest.Server{Listener: ln, Config: &http.Server{Handler: h.srv.Handler(false)}}
	h.ts.Start()
	t.Cleanup(h.ts.Close)
	return h
}

// browser is a cookie-keeping client that does not follow redirects.
type browser struct {
	h  *harness
	c  *http.Client
	ip string
}

func (h *harness) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{h: h, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) do(req *http.Request) (*http.Response, string) {
	b.h.t.Helper()
	res, err := b.c.Do(req)
	if err != nil {
		b.h.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func (b *browser) get(u string) (*http.Response, string) {
	if strings.HasPrefix(u, "/") {
		u = b.h.ts.URL + u
	}
	req, _ := http.NewRequest("GET", u, nil)
	return b.do(req)
}

func (b *browser) post(p string, form url.Values, hdr ...string) (*http.Response, string) {
	req, _ := http.NewRequest("POST", b.h.ts.URL+p, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	return b.do(req)
}

var csrfRe = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func csrfOf(t *testing.T, html string) string {
	t.Helper()
	m := csrfRe.FindStringSubmatch(html)
	if m == nil {
		t.Fatalf("no csrf token in page:\n%.400s", html)
	}
	return m[1]
}

func loc(res *http.Response) string { return res.Header.Get("Location") }

// githubSignIn runs the whole OAuth round trip through the fake provider.
func (b *browser) githubSignIn(login string, id int64) {
	t := b.h.t
	t.Helper()
	b.h.gh.mu.Lock()
	b.h.gh.next = githubUser{ID: id, Login: login}
	b.h.gh.mu.Unlock()
	res, _ := b.get("/auth/github")
	if res.StatusCode != 302 || !strings.HasPrefix(loc(res), b.h.gh.URL) {
		t.Fatalf("auth/github: %d %s", res.StatusCode, loc(res))
	}
	res, _ = b.get(loc(res)) // provider → callback
	res, _ = b.get(loc(res)) // callback → dashboard
	if res.StatusCode != 303 || !strings.HasSuffix(loc(res), "/dashboard") {
		t.Fatalf("callback: %d %s", res.StatusCode, loc(res))
	}
}

func (b *browser) dashboard() string {
	b.h.t.Helper()
	res, body := b.get("/dashboard")
	if res.StatusCode != 200 {
		b.h.t.Fatalf("dashboard: %d", res.StatusCode)
	}
	return body
}

var tokenRe = regexp.MustCompile(`id="new-key-token">(cs_live_[a-z2-7]+)<`)

func (b *browser) createKey(name, expires string, scopes ...string) string {
	t := b.h.t
	t.Helper()
	form := url.Values{"csrf": {csrfOf(t, b.dashboard())}, "name": {name}, "expires": {expires}, "scope": scopes}
	res, body := b.post("/dashboard/keys", form)
	m := tokenRe.FindStringSubmatch(body)
	if res.StatusCode != 200 || m == nil {
		t.Fatalf("create key: %d %.300s", res.StatusCode, body)
	}
	return m[1]
}

func keyID(t *testing.T, dash, prefix string) string {
	t.Helper()
	re := regexp.MustCompile(`data-key="` + regexp.QuoteMeta(prefix) + `"[\s\S]*?dashboard/keys/(\d+)/revoke`)
	m := re.FindStringSubmatch(dash)
	if m == nil {
		t.Fatalf("key %s not in dashboard", prefix)
	}
	return m[1]
}

// api calls the ingest API with a key.
func (h *harness) api(method, p, key string, body any) (int, map[string]any) {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, h.ts.URL+p, rd)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	out["_retry"] = res.Header.Get("Retry-After")
	return res.StatusCode, out
}

func frames(contents ...string) []byte {
	var b bytes.Buffer
	for _, c := range contents {
		fmt.Fprintf(&b, "%s %d\n%s", snapshot.Hash([]byte(c)), len(c), c)
	}
	return b.Bytes()
}

func fileOf(path, content string) map[string]any {
	return map[string]any{"path": path, "sha256": snapshot.Hash([]byte(content)), "size": len(content)}
}

// share starts a session, uploads files and sets the manifest. Returns the session id.
func (h *harness) share(key string, files map[string]string) string {
	h.t.Helper()
	code, s := h.api("POST", "/api/v1/sessions", key, map[string]string{"title": "t"})
	if code != 201 {
		h.t.Fatalf("create session: %d %v", code, s["_raw"])
	}
	id := s["id"].(string)
	var cs []string
	var list []map[string]any
	for p, c := range files {
		cs = append(cs, c)
		list = append(list, fileOf(p, c))
	}
	if code, r := h.api("POST", "/api/v1/blobs", key, frames(cs...)); code != 200 {
		h.t.Fatalf("blobs: %d %v", code, r["_raw"])
	}
	if code, r := h.api("PUT", "/api/v1/sessions/"+id+"/manifest", key, map[string]any{"files": list}); code != 200 {
		h.t.Fatalf("manifest: %d %v", code, r["_raw"])
	}
	return id
}

func (h *harness) mails() []string {
	ents, _ := os.ReadDir(h.mail)
	var out []string
	for _, e := range ents {
		b, _ := os.ReadFile(filepath.Join(h.mail, e.Name()))
		out = append(out, string(b))
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ---- tests ----------------------------------------------------------------------------------------------

func TestGitHubSignupKeysLifecycle(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.githubSignIn("octo", 101)
	dash := b.dashboard()
	if !strings.Contains(dash, "octo") || !strings.Contains(dash, "No keys yet") {
		t.Fatalf("dashboard does not show the new account:\n%.500s", dash)
	}
	// Signing in again maps to the same account (GitHub id is the identity).
	b2 := h.browser()
	b2.githubSignIn("octo-renamed", 101)
	if n, _ := h.st.ListAccounts(context.Background()); len(n) != 2 { // admin + octo
		t.Fatalf("want 2 accounts, have %d", len(n))
	}

	key := b.createKey("laptop", "90", "push-live")
	// Stored only as a hash: the token's bytes are nowhere in the database files.
	for _, f := range []string{"codeshow.db", "codeshow.db-wal"} {
		raw, _ := os.ReadFile(filepath.Join(h.cfg.DataDir, f))
		if bytes.Contains(raw, []byte(key)) || bytes.Contains(raw, []byte(key[8:])) {
			t.Fatalf("key secret found in %s", f)
		}
	}
	if code, w := h.api("GET", "/api/v1/whoami", key, nil); code != 200 || w["mode"] != "hosted" {
		t.Fatalf("whoami: %d %v", code, w["_raw"])
	}
	dash = b.dashboard()
	if strings.Contains(dash, key) {
		t.Fatal("dashboard shows the full key after creation")
	}
	prefix := key[:14]
	if !strings.Contains(dash, prefix+"…") || !strings.Contains(dash, "push-live") {
		t.Fatal("dashboard does not list the key by prefix")
	}
	// last used is recorded
	if !regexp.MustCompile(`data-key="` + prefix + `"[\s\S]*?UTC</td><td>\d{4}-`).MatchString(dash) {
		t.Fatal("last-used not shown")
	}

	// Rotate: new token works, old one is revoked.
	id := keyID(t, dash, prefix)
	res, body := b.post("/dashboard/keys/"+id+"/rotate", url.Values{"csrf": {csrfOf(t, dash)}})
	m := tokenRe.FindStringSubmatch(body)
	if res.StatusCode != 200 || m == nil {
		t.Fatalf("rotate: %d", res.StatusCode)
	}
	newKey := m[1]
	if code, r := h.api("GET", "/api/v1/whoami", key, nil); code != 401 || r["error"] != "key has been revoked" {
		t.Fatalf("old key after rotate: %d %v", code, r["_raw"])
	}
	if code, _ := h.api("GET", "/api/v1/whoami", newKey, nil); code != 200 {
		t.Fatalf("rotated key: %d", code)
	}
	// Revoke.
	dash = b.dashboard()
	id = keyID(t, dash, newKey[:14])
	res, _ = b.post("/dashboard/keys/"+id+"/revoke", url.Values{"csrf": {csrfOf(t, dash)}})
	if res.StatusCode != 303 {
		t.Fatalf("revoke: %d", res.StatusCode)
	}
	if code, r := h.api("POST", "/api/v1/sessions", newKey, map[string]string{}); code != 401 || r["error"] != "key has been revoked" {
		t.Fatalf("revoked key: %d %v", code, r["_raw"])
	}

	// Expiry: a 7-day key stops working after 7 days.
	short := b.createKey("short", "7", "push-live")
	if code, _ := h.api("GET", "/api/v1/whoami", short, nil); code != 200 {
		t.Fatal("fresh key refused")
	}
	later := h.clock.Add(7*24*time.Hour + time.Second)
	h.clock = &later
	if code, r := h.api("GET", "/api/v1/whoami", short, nil); code != 401 || r["error"] != "key has expired" {
		t.Fatalf("expired key: %d %v", code, r["_raw"])
	}
	// Keys never reach the log.
	if strings.Contains(h.logs.String(), key) || strings.Contains(h.logs.String(), newKey) {
		t.Fatal("key in server log")
	}
}

func TestOAuthStateIsBoundAndSingleUse(t *testing.T) {
	h := newHarness(t, nil)
	h.gh.next = githubUser{ID: 7, Login: "mallory"}
	// Attacker starts a flow and captures the callback URL…
	att := h.browser()
	res, _ := att.get("/auth/github")
	res, _ = att.get(loc(res))
	callback := loc(res)
	// …and makes the victim's browser open it (login CSRF): no state cookie → refused.
	victim := h.browser()
	res, _ = victim.get(callback)
	if !strings.Contains(loc(res), "e=state") {
		t.Fatalf("callback without the state cookie was accepted: %s", loc(res))
	}
	// The stored state was consumed by that attempt, so even the attacker cannot use it now.
	res, _ = att.get(callback)
	if !strings.Contains(loc(res), "e=state") {
		t.Fatalf("replayed state accepted: %s", loc(res))
	}
	// A forged state never issued by the server.
	res, _ = att.get("/auth/github/callback?code=x&state=forged")
	if !strings.Contains(loc(res), "e=state") {
		t.Fatalf("forged state accepted: %s", loc(res))
	}
	// Provider denies → error page, not an account.
	b := h.browser()
	res, _ = b.get("/auth/github")
	state := regexp.MustCompile(`state=([^&]+)`).FindStringSubmatch(loc(res))[1]
	res, _ = b.get("/auth/github/callback?error=access_denied&state=" + state)
	if !strings.Contains(loc(res), "e=github") {
		t.Fatalf("denied flow: %s", loc(res))
	}
	if n, _ := h.st.ListAccounts(context.Background()); len(n) != 1 {
		t.Fatalf("accounts were created by failed flows: %d", len(n))
	}
}

func TestEmailMagicLink(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	_, page := b.get("/signin")
	csrf := csrfOf(t, page)
	res, _ := b.post("/auth/email", url.Values{"csrf": {csrf}, "email": {"Dev@Example.test"}})
	if res.StatusCode != 303 || !strings.HasSuffix(loc(res), "auth/email/sent") {
		t.Fatalf("email start: %d %s", res.StatusCode, loc(res))
	}
	waitFor(t, "captured mail", func() bool { return len(h.mails()) == 1 })
	mail := h.mails()[0]
	link := regexp.MustCompile(`http://\S+/auth/email/verify\?token=([a-z2-7]+)`).FindStringSubmatch(mail)
	if link == nil || !strings.Contains(mail, "To: dev@example.test") {
		t.Fatalf("mail:\n%s", mail)
	}
	// Opening the link (GET) does not use it; a mail scanner's prefetch is harmless.
	for i := 0; i < 2; i++ {
		res, body := b.get(link[0])
		if res.StatusCode != 200 || !strings.Contains(body, "dev@example.test") {
			t.Fatalf("verify page: %d", res.StatusCode)
		}
	}
	_, body := b.get(link[0])
	res, _ = b.post("/auth/email/verify", url.Values{"csrf": {csrfOf(t, body)}, "token": {link[1]}})
	if res.StatusCode != 303 || !strings.HasSuffix(loc(res), "/dashboard") {
		t.Fatalf("verify: %d %s", res.StatusCode, loc(res))
	}
	if !strings.Contains(b.dashboard(), "dev@example.test") {
		t.Fatal("not signed in")
	}
	// Single use.
	other := h.browser()
	_, body = other.get("/signin")
	res, _ = other.post("/auth/email/verify", url.Values{"csrf": {csrfOf(t, body)}, "token": {link[1]}})
	if !strings.Contains(loc(res), "e=link") {
		t.Fatalf("replayed link: %s", loc(res))
	}
	// Expiry.
	res, _ = other.post("/auth/email", url.Values{"csrf": {csrfOf(t, body)}, "email": {"dev@example.test"}})
	waitFor(t, "second mail", func() bool { return len(h.mails()) == 2 })
	tok2 := regexp.MustCompile(`token=([a-z2-7]+)`).FindAllStringSubmatch(strings.Join(h.mails(), "\n"), -1)
	later := h.clock.Add(16 * time.Minute)
	h.clock = &later
	for _, m := range tok2 {
		if m[1] == link[1] {
			continue
		}
		res, _ = other.post("/auth/email/verify", url.Values{"csrf": {csrfOf(t, body)}, "token": {m[1]}})
		if !strings.Contains(loc(res), "e=link") {
			t.Fatalf("expired link accepted: %s", loc(res))
		}
	}
	// Header injection and junk are refused.
	res, _ = other.post("/auth/email", url.Values{"csrf": {csrfOf(t, body)}, "email": {"a@b.test\r\nBcc: x@y.test"}})
	if !strings.Contains(loc(res), "e=email") {
		t.Fatalf("injected address accepted: %s", loc(res))
	}
	if strings.Contains(h.logs.String(), link[1]) {
		t.Fatal("magic-link token in the log")
	}
}

func TestSignupClosedNoEnumeration(t *testing.T) {
	no := false
	h := newHarness(t, func(c *config.Config) { c.Auth.Signup = &no })
	ctx := context.Background()
	if _, err := h.st.CreateAccount(ctx, store.NewAccount{Name: "known", Email: "known@example.test"}); err != nil {
		t.Fatal(err)
	}
	b := h.browser()
	_, page := b.get("/signin")
	csrf := csrfOf(t, page)
	r1, _ := b.post("/auth/email", url.Values{"csrf": {csrf}, "email": {"stranger@example.test"}})
	r2, _ := b.post("/auth/email", url.Values{"csrf": {csrf}, "email": {"known@example.test"}})
	if loc(r1) != loc(r2) || r1.StatusCode != r2.StatusCode {
		t.Fatalf("responses differ (enumeration): %s vs %s", loc(r1), loc(r2))
	}
	waitFor(t, "one mail", func() bool { return len(h.mails()) == 1 })
	time.Sleep(50 * time.Millisecond)
	if ms := h.mails(); len(ms) != 1 || !strings.Contains(ms[0], "known@example.test") {
		t.Fatalf("mails: %v", ms)
	}
	// GitHub sign-in of an unknown user cannot create an account.
	h.gh.next = githubUser{ID: 9, Login: "newbie"}
	res, _ := b.get("/auth/github")
	res, _ = b.get(loc(res))
	res, _ = b.get(loc(res))
	if !strings.Contains(loc(res), "e=closed") {
		t.Fatalf("closed signup: %s", loc(res))
	}
}

func TestCSRFAndOrigin(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.githubSignIn("alice", 1)
	dash := b.dashboard()
	good := csrfOf(t, dash)
	form := func(tok string) url.Values {
		return url.Values{"csrf": {tok}, "name": {"x"}, "expires": {"0"}, "scope": {"push-live"}}
	}
	for name, tc := range map[string]struct {
		tok string
		hdr []string
	}{
		"missing token":       {"", nil},
		"wrong token":         {"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", nil},
		"cross-origin Origin": {good, []string{"Origin", "https://evil.example"}},
		"cross-site fetch":    {good, []string{"Sec-Fetch-Site", "cross-site"}},
	} {
		res, _ := b.post("/dashboard/keys", form(tc.tok), tc.hdr...)
		if res.StatusCode != 403 {
			t.Errorf("%s: got %d, want 403", name, res.StatusCode)
		}
	}
	if keys, _ := h.st.ListKeys(context.Background(), 2); len(keys) != 0 {
		t.Fatalf("a refused form created %d keys", len(keys))
	}
	// Another user's CSRF token does not work for this session.
	other := h.browser()
	other.githubSignIn("bob", 2)
	res, _ := b.post("/dashboard/keys", form(csrfOf(t, other.dashboard())))
	if res.StatusCode != 403 {
		t.Fatalf("foreign csrf: %d", res.StatusCode)
	}
	// Same-origin with the right token works.
	res, _ = b.post("/dashboard/keys", form(good), "Origin", strings.TrimSuffix(h.cfg.PublicURL, "/"), "Sec-Fetch-Site", "same-origin")
	if res.StatusCode != 200 {
		t.Fatalf("good form: %d", res.StatusCode)
	}
	// Security headers and cookie flags.
	res, _ = b.get("/dashboard")
	for _, hd := range []string{"Content-Security-Policy", "X-Frame-Options"} {
		if res.Header.Get(hd) == "" {
			t.Errorf("missing %s", hd)
		}
	}
	if !strings.Contains(res.Header.Get("Cache-Control"), "no-store") {
		t.Error("dashboard is cacheable")
	}
	res, _ = b.get("/auth/github") // fresh cookies
	b2 := h.browser()
	b2.githubSignIn("carol", 3)
	u, _ := url.Parse(h.ts.URL)
	for _, ck := range b2.c.Jar.Cookies(u) {
		if ck.Name == "codeshow_session" && len(ck.Value) < 40 {
			t.Error("session cookie too short")
		}
	}
	// Sign out invalidates the server-side session (an old cookie copy stops working).
	cookies := b2.c.Jar.Cookies(u)
	_, d := b2.get("/dashboard")
	b2.post("/signout", url.Values{"csrf": {csrfOf(t, d)}})
	b3 := h.browser()
	b3.c.Jar.SetCookies(u, cookies)
	if res, _ := b3.get("/dashboard"); res.StatusCode != 303 {
		t.Fatalf("old cookie after sign-out: %d", res.StatusCode)
	}
}

func TestTenantIsolation(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	alice, bob := h.browser(), h.browser()
	alice.githubSignIn("alice", 11)
	bob.githubSignIn("bob", 22)
	ka := alice.createKey("a", "0", "push-live")
	kb := bob.createKey("b", "0", "push-live")
	secretA := "package a // ALICE-ONLY-CONTENT\n"
	shared := "# same readme in both projects\n"
	sa := h.share(ka, map[string]string{"a.go": secretA, "README.md": shared})
	sb := h.share(kb, map[string]string{"README.md": shared})

	// B can't touch A's session through the API (404, as if it did not exist).
	for _, c := range []struct{ m, p string }{
		{"PUT", "/api/v1/sessions/" + sa + "/manifest"},
		{"PATCH", "/api/v1/sessions/" + sa + "/manifest"},
		{"PUT", "/api/v1/sessions/" + sa + "/cursor"},
		{"POST", "/api/v1/sessions/" + sa + "/end"},
	} {
		if code, _ := h.api(c.m, c.p, kb, map[string]any{"files": []any{}, "base": "x"}); code != 404 {
			t.Errorf("B %s %s: %d, want 404", c.m, c.p, code)
		}
	}
	_, list := h.api("GET", "/api/v1/sessions", kb, nil)
	if strings.Contains(list["_raw"].(string), sa) {
		t.Fatal("B's session list shows A's session")
	}
	// No dedup oracle: B is told A's blob is missing, and cannot reference it without uploading it.
	hashA := snapshot.Hash([]byte(secretA))
	_, miss := h.api("POST", "/api/v1/blobs/missing", kb, map[string]any{"hashes": []string{hashA}})
	if !strings.Contains(miss["_raw"].(string), hashA) {
		t.Fatal("missing-blobs reveals that another account stored the content")
	}
	code, r := h.api("PUT", "/api/v1/sessions/"+sb+"/manifest", kb, map[string]any{"files": []any{fileOf("stolen.go", secretA)}})
	if code != 409 || !strings.Contains(r["_raw"].(string), hashA) {
		t.Fatalf("B referenced A's blob without uploading it: %d %v", code, r["_raw"])
	}
	// B's web pages: A's session and key are not listed, and acting on them by id is a 404.
	bd := bob.dashboard()
	if strings.Contains(bd, sa) || strings.Contains(bd, ka[:14]) {
		t.Fatal("B's dashboard shows A's data")
	}
	ad := alice.dashboard()
	aKeyID := keyID(t, ad, ka[:14])
	for _, p := range []string{"/dashboard/keys/" + aKeyID + "/revoke", "/dashboard/keys/" + aKeyID + "/rotate", "/dashboard/sessions/" + sa + "/end", "/dashboard/sessions/" + sa + "/delete"} {
		if res, _ := bob.post(p, url.Values{"csrf": {csrfOf(t, bd)}}); res.StatusCode != 404 {
			t.Errorf("B POST %s: %d, want 404", p, res.StatusCode)
		}
	}
	if code, _ := h.api("GET", "/api/v1/whoami", ka, nil); code != 200 {
		t.Fatal("A's key was affected by B")
	}
	if ss, _ := h.st.GetSession(ctx, sa); ss == nil || ss.Ended != nil {
		t.Fatal("A's session was affected by B")
	}
	// Non-admins don't see the admin pages.
	if res, _ := bob.get("/admin"); res.StatusCode != 404 {
		t.Fatalf("non-admin /admin: %d", res.StatusCode)
	}

	// B deletes the account: everything of B goes, A keeps its data (including the shared blob).
	_, form := bob.get("/dashboard/delete-account")
	res, _ := bob.post("/dashboard/delete-account", url.Values{"csrf": {csrfOf(t, form)}, "confirm": {"wrong"}})
	if res.StatusCode != 400 {
		t.Fatalf("delete without confirmation: %d", res.StatusCode)
	}
	res, _ = bob.post("/dashboard/delete-account", url.Values{"csrf": {csrfOf(t, form)}, "confirm": {"bob"}})
	if res.StatusCode != 303 {
		t.Fatalf("delete account: %d", res.StatusCode)
	}
	if code, _ := h.api("GET", "/api/v1/whoami", kb, nil); code != 401 {
		t.Fatal("B's key still works after account deletion")
	}
	if _, err := h.st.GetSession(ctx, sb); err == nil {
		t.Fatal("B's session survived account deletion")
	}
	if code, _ := h.api("GET", "/live/"+sb+"/live.json", "", nil); code != 404 {
		t.Fatalf("B's live link after deletion: %d", code)
	}
	if res, _ := bob.get("/dashboard"); res.StatusCode != 303 {
		t.Fatal("B is still signed in")
	}
	_, live := h.api("GET", "/live/"+sa+"/live.json", "", nil)
	man := live["manifest"].(string)
	resp, err := http.Get(h.ts.URL + "/snapshots/" + man + "/blobs/" + snapshot.Hash([]byte(shared)))
	if err != nil || resp.StatusCode != 200 {
		t.Fatal("A lost the shared blob when B was deleted")
	}
	resp.Body.Close()
	if gs, err := h.st.GC(ctx, 0); err != nil || gs.Files != 0 {
		t.Fatalf("GC removed files still owned by A: %+v %v", gs, err)
	}
}

func TestDeleteSessionReclaimsStorage(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	b := h.browser()
	b.githubSignIn("dana", 5)
	k := b.createKey("k", "0", "push-live")
	only := "unique content of dana\n"
	sid := h.share(k, map[string]string{"x.txt": only})
	h.api("POST", "/api/v1/sessions/"+sid+"/end", k, nil)
	a, _ := h.st.AccountByGitHub(ctx, 5)
	if a.Storage == 0 {
		t.Fatal("storage not accounted")
	}
	d := b.dashboard()
	if res, _ := b.post("/dashboard/sessions/"+sid+"/delete", url.Values{"csrf": {csrfOf(t, d)}}); res.StatusCode != 303 {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	later := h.clock.Add(time.Hour)
	h.clock = &later
	gs, err := h.st.GC(ctx, 5*time.Minute)
	if err != nil || gs.Files != 1 {
		t.Fatalf("gc: %+v %v", gs, err)
	}
	a, _ = h.st.AccountByGitHub(ctx, 5)
	if a.Storage != 0 {
		t.Fatalf("storage after delete+gc: %d", a.Storage)
	}
	if _, err := h.st.ReadBlob(snapshot.Hash([]byte(only))); err == nil {
		t.Fatal("blob file still on disk")
	}
}

func TestQuotasAndRateLimits(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Limits.StoragePerAccount = 100
		c.Limits.LiveSessions = 1
		c.Limits.KeysPerAccount = 2
		c.Limits.KeyRate = 1 // burst 10
	})
	b := h.browser()
	b.githubSignIn("erin", 3)
	k := b.createKey("k1", "0", "push-live")
	b.createKey("k2", "0", "push-live")
	_, d := b.get("/dashboard")
	res, body := b.post("/dashboard/keys", url.Values{"csrf": {csrfOf(t, d)}, "name": {"k3"}, "expires": {"0"}, "scope": {"push-live"}})
	if res.StatusCode != 409 || !strings.Contains(body, "limit") {
		t.Fatalf("third key: %d", res.StatusCode)
	}
	code, s := h.api("POST", "/api/v1/sessions", k, map[string]string{"title": "one"})
	if code != 201 {
		t.Fatalf("session: %d", code)
	}
	if code, r := h.api("POST", "/api/v1/sessions", k, map[string]string{"title": "two"}); code != 409 || !strings.Contains(r["error"].(string), "too many live sessions") {
		t.Fatalf("second live session: %d %v", code, r["_raw"])
	}
	big := strings.Repeat("x", 120) + "\n"
	if code, r := h.api("POST", "/api/v1/blobs", k, frames(big)); code != 413 || !strings.Contains(r["error"].(string), "storage quota") {
		t.Fatalf("over quota: %d %v", code, r["_raw"])
	}
	// Admin override lifts it.
	a, _ := h.st.AccountByGitHub(context.Background(), 3)
	h.st.SetQuota(context.Background(), a.ID, store.Quota{Storage: 1 << 20})
	if code, _ := h.api("POST", "/api/v1/blobs", k, frames(big)); code != 200 {
		t.Fatalf("after quota raise: %d", code)
	}
	_ = s
	// Per-key rate limit: burst of 10, then 429 with Retry-After.
	var limited bool
	for i := 0; i < 30; i++ {
		code, r := h.api("GET", "/api/v1/whoami", k, nil)
		if code == 429 {
			limited = r["_retry"] != ""
			break
		}
	}
	if !limited {
		t.Fatal("per-key rate limit never applied (or no Retry-After)")
	}
}

func TestIPRateLimitAndSignupCap(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Limits.IPRate = 1 // burst 20
		c.Limits.SignupsPerHour = 2
		c.Limits.AuthPerHour = 100
	})
	var got429 bool
	for i := 0; i < 40; i++ {
		if code, _ := h.api("GET", "/live/aaaaaaaaaaaaaaaaaaaaaaaaaa/live.json", "", nil); code == 429 {
			got429 = true
			break
		}
	}
	if !got429 {
		t.Fatal("per-IP limit never applied")
	}
	for i, login := range []string{"u1", "u2"} {
		h.browser().githubSignIn(login, int64(100+i))
	}
	b := h.browser()
	h.gh.next = githubUser{ID: 999, Login: "u3"}
	res, _ := b.get("/auth/github")
	res, _ = b.get(loc(res))
	res, _ = b.get(loc(res))
	if !strings.Contains(loc(res), "e=signup-cap") {
		t.Fatalf("third signup in an hour: %s", loc(res))
	}
}

func TestAuthRateLimit(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Limits.AuthPerHour = 3 })
	b := h.browser()
	_, p := b.get("/signin")
	csrf := csrfOf(t, p)
	var last int
	for i := 0; i < 5; i++ {
		res, _ := b.post("/auth/email", url.Values{"csrf": {csrf}, "email": {fmt.Sprintf("x%d@example.test", i)}})
		last = res.StatusCode
	}
	if last != 429 {
		t.Fatalf("sign-in attempts were not rate limited: %d", last)
	}
}

func TestTakedownAbuseAndAdmin(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Auth.Admins = []string{"github-id:1"} })
	ctx := context.Background()
	owner := h.browser()
	owner.githubSignIn("streamer", 50)
	k := owner.createKey("k", "0", "push-live")
	content := "leaked: not really\n"
	sid := h.share(k, map[string]string{"x.txt": content})
	_, live := h.api("GET", "/live/"+sid+"/live.json", "", nil)
	man := live["manifest"].(string)

	// Anyone can report (form with double-submit CSRF).
	anon := h.browser()
	res, form := anon.get("/abuse?live=" + sid)
	if res.StatusCode != 200 || !strings.Contains(form, "#live="+sid) {
		t.Fatalf("abuse form: %d", res.StatusCode)
	}
	res, _ = anon.post("/abuse", url.Values{"csrf": {"wrong-wrong-wrong-wrong"}, "target": {"x"}, "reason": {"secrets"}})
	if res.StatusCode != 403 {
		t.Fatalf("report without csrf: %d", res.StatusCode)
	}
	res, _ = anon.post("/abuse", url.Values{"csrf": {csrfOf(t, form)}, "target": {h.cfg.PublicURL + "#live=" + sid}, "reason": {"secrets"}, "details": {"api key in x.txt"}})
	if res.StatusCode != 303 {
		t.Fatalf("report: %d", res.StatusCode)
	}

	// The configured admin identity gets the admin role at sign-in and sees the report.
	admin := h.browser()
	admin.githubSignIn("root", 1)
	res, page := admin.get("/admin")
	if res.StatusCode != 200 || !strings.Contains(page, "api key in x.txt") {
		t.Fatalf("admin page: %d", res.StatusCode)
	}
	// Viewer waiting on the live session is told at once.
	waitDone := make(chan int, 1)
	go func() {
		code, _ := h.api("GET", fmt.Sprintf("/live/%s/live.json?after=%v&wait=20", sid, live["seq"]), "", nil)
		waitDone <- code
	}()
	time.Sleep(100 * time.Millisecond)
	res, _ = admin.post("/admin/takedown", url.Values{"csrf": {csrfOf(t, page)}, "target": {h.cfg.PublicURL + "#live=" + sid}, "reason": {"leaked secret"}})
	if res.StatusCode != 303 {
		t.Fatalf("takedown: %d", res.StatusCode)
	}
	select {
	case code := <-waitDone:
		if code != 451 {
			t.Fatalf("waiting viewer got %d, want 451", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting viewer was not woken by the takedown")
	}
	ss, _ := h.st.GetSession(ctx, sid)
	for _, p := range []string{"/live/" + sid + "/live.json", "/snapshots/" + ss.Final + "/manifest.json", "/snapshots/" + ss.Final + "/blobs/" + snapshot.Hash([]byte(content))} {
		if code, _ := h.api("GET", p, "", nil); code != 451 {
			t.Errorf("GET %s after takedown: %d, want 451", p, code)
		}
	}
	_ = man
	if code, _ := h.api("PUT", "/api/v1/sessions/"+sid+"/cursor", k, map[string]any{"file": "x.txt", "line": 1}); code != 451 {
		t.Errorf("push to a taken-down session: %d", code)
	}
	if !strings.Contains(owner.dashboard(), "taken down") {
		t.Error("owner's dashboard does not say the session was taken down")
	}
	reports, _ := h.st.ListReports(ctx, false)
	if len(reports) != 0 {
		t.Error("report not resolved by the takedown")
	}
	// Restore.
	_, page = admin.get("/admin")
	admin.post("/admin/restore", url.Values{"csrf": {csrfOf(t, page)}, "target": {sid}})
	if code, _ := h.api("GET", "/snapshots/"+ss.Final+"/manifest.json", "", nil); code != 200 {
		t.Errorf("after restore: %d", code)
	}

	// Suspend from the admin web: keys stop, browser sessions end.
	_, page = admin.get("/admin")
	a, _ := h.st.AccountByGitHub(ctx, 50)
	res, _ = admin.post(fmt.Sprintf("/admin/users/%d/suspend", a.ID), url.Values{"csrf": {csrfOf(t, page)}})
	if res.StatusCode != 303 {
		t.Fatalf("suspend: %d", res.StatusCode)
	}
	if code, r := h.api("GET", "/api/v1/whoami", k, nil); code != 401 || r["error"] != "account is suspended" {
		t.Fatalf("suspended key: %d %v", code, r["_raw"])
	}
	if res, _ := owner.get("/dashboard"); res.StatusCode != 303 {
		t.Fatal("suspended user still signed in")
	}
	h.gh.next = githubUser{ID: 50, Login: "streamer"}
	res, _ = owner.get("/auth/github")
	res, _ = owner.get(loc(res))
	res, _ = owner.get(loc(res))
	if !strings.Contains(loc(res), "e=suspended") {
		t.Fatalf("suspended sign-in: %s", loc(res))
	}
}

func TestTakedownFromAnotherProcessReachesViewers(t *testing.T) {
	h := newHarness(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go h.srv.Background(ctx, 0)
	b := h.browser()
	b.githubSignIn("s", 1)
	k := b.createKey("k", "0", "push-live")
	sid := h.share(k, map[string]string{"a.txt": "a\n"})
	_, live := h.api("GET", "/live/"+sid+"/live.json", "", nil)
	done := make(chan int, 1)
	go func() {
		code, _ := h.api("GET", fmt.Sprintf("/live/%s/live.json?after=%v&wait=25", sid, live["seq"]), "", nil)
		done <- code
	}()
	time.Sleep(100 * time.Millisecond)
	// Like `codeshow admin takedown`: a second Store on the same data dir, no server involved.
	other, err := store.Open(h.cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := other.TakeDown(context.Background(), sid, "cli"); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-done:
		if code != 451 {
			t.Fatalf("viewer got %d", code)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("CLI takedown did not reach the waiting viewer")
	}
}

func TestReadPrivateScope(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.githubSignIn("r", 1)
	push := b.createKey("push", "0", "push-live")
	read := b.createKey("read", "0", "read-private")
	h.share(push, map[string]string{"a.txt": "a\n"})
	if code, r := h.api("GET", "/api/v1/sessions", read, nil); code != 200 || !strings.Contains(r["_raw"].(string), `"title":"t"`) {
		t.Fatalf("read-private list: %d", code)
	}
	if code, _ := h.api("GET", "/api/v1/usage", read, nil); code != 200 {
		t.Fatalf("read-private usage: %d", code)
	}
	if code, r := h.api("POST", "/api/v1/sessions", read, map[string]string{}); code != 403 || !strings.Contains(r["error"].(string), "push-live") {
		t.Fatalf("read-private push: %d", code)
	}
}

func TestViewerCap(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Limits.ViewersPerSession = 1 })
	b := h.browser()
	b.githubSignIn("v", 1)
	k := b.createKey("k", "0", "push-live")
	sid := h.share(k, map[string]string{"a.txt": "a\n"})
	_, live := h.api("GET", "/live/"+sid+"/live.json", "", nil)
	u := fmt.Sprintf("/live/%s/live.json?after=%v&wait=3", sid, live["seq"])
	first := make(chan int, 1)
	go func() { c, _ := h.api("GET", u, "", nil); first <- c }()
	time.Sleep(150 * time.Millisecond)
	if code, _ := h.api("GET", u, "", nil); code != 429 {
		t.Fatalf("second waiting viewer: %d, want 429", code)
	}
	if c := <-first; c != 200 {
		t.Fatalf("first viewer: %d", c)
	}
}

func TestAdminLoginLinkAndSiteJSON(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	token, err := h.st.CreateLoginToken(ctx, "account-1@login-link.invalid", 1, 15*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b := h.browser()
	_, page := b.get("/auth/email/verify?token=" + token)
	res, _ := b.post("/auth/email/verify", url.Values{"csrf": {csrfOf(t, page)}, "token": {token}})
	if !strings.HasSuffix(loc(res), "/dashboard") {
		t.Fatalf("login link: %s", loc(res))
	}
	if res, _ := b.get("/admin"); res.StatusCode != 200 {
		t.Fatalf("admin via login link: %d", res.StatusCode)
	}
	_, site := h.api("GET", "/site.json", "", nil)
	if site["mode"] != "hosted" || site["report"] != "abuse" || site["home"] != "home" {
		t.Fatalf("site.json: %v", site["_raw"])
	}
}

func TestSubPathCookiesAndLinks(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.PublicURL = strings.TrimSuffix(c.PublicURL, "/") + "/codeshow/" })
	b := h.browser()
	res, _ := b.get("/auth/github")
	if !strings.Contains(loc(res), url.QueryEscape("/codeshow/auth/github/callback")) {
		t.Fatalf("redirect_uri is not under the sub-path: %s", loc(res))
	}
	for _, ck := range res.Cookies() {
		if ck.Path != "/codeshow/auth/github" {
			t.Errorf("oauth cookie path %q", ck.Path)
		}
	}
	_, home := b.get("/home")
	if !strings.Contains(home, `href="/codeshow/signin"`) {
		t.Fatal("links are not under the sub-path")
	}
}

func TestMailHeaderInjection(t *testing.T) {
	if _, err := message("a <a@x.test>", "b@x.test\r\nBcc: c@x.test", "s", "b"); err == nil {
		t.Fatal("header injection accepted")
	}
}
