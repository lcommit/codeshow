package discord_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/discord"
	"github.com/lcommit/codeshow/internal/discord/discordtest"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

const (
	appID  = "100000000000000001"
	secret = "test-client-secret-value"
	bot    = "test-bot-token-value"
	alice  = "200000000000000001" // a streamer
	bob    = "200000000000000002" // a viewer
	carol  = "200000000000000003" // in another instance
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

type env struct {
	t      *testing.T
	fake   *discordtest.Fake
	fakeTS *httptest.Server
	st     *store.Store
	srv    *server.Server
	relay  *discord.Relay
	ts     *httptest.Server // the local listener (everything)
	pub    *httptest.Server // the public listener (Discord routes only)
	log    *syncBuf
	clock  *time.Time
	dc     config.Discord
}

func newEnv(t *testing.T, mod func(*config.Config)) *env {
	t.Helper()
	e := &env{t: t, log: &syncBuf{}}
	e.fake = discordtest.New(appID, secret, bot)
	for _, u := range []discordtest.User{{ID: alice, Username: "alice", Global: "Alice A."}, {ID: bob, Username: "bob"}, {ID: carol, Username: "carol"}} {
		e.fake.AddUser(u)
	}
	e.fakeTS = httptest.NewServer(e.fake)
	t.Cleanup(e.fakeTS.Close)

	var h http.Handler
	var hp http.Handler
	e.ts = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	e.pub = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hp.ServeHTTP(w, r) }))
	t.Cleanup(e.ts.Close)
	t.Cleanup(e.pub.Close)

	c := &config.Config{PublicURL: e.ts.URL + "/", Discord: config.Discord{
		Enabled: true, ApplicationID: appID, ClientSecret: secret, BotToken: bot,
		AuthorizeURL: e.fakeTS.URL + "/oauth2/authorize", APIURL: e.fakeTS.URL + "/api",
	}}
	if mod != nil {
		mod(c)
	}
	if err := c.CheckDiscord(); err != nil {
		t.Fatal(err)
	}
	e.dc = c.EffectiveDiscord()
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Now()
	e.clock = &now
	st.SetClock(func() time.Time { return *e.clock })
	if _, err := st.EnsureAdmin(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.st = st
	logger := slog.New(slog.NewTextHandler(e.log, nil))
	e.srv = server.New(server.Options{Store: st, PublicURL: c.PublicURL, Logger: logger, Mode: "single-user",
		Limits: c.EffectiveLimits(), Throwaway: c.EffectiveThrowaway(), Discord: e.dc})
	act := fstest.MapFS{"index.html": {Data: []byte("<!doctype html><title>activity</title>")}, "app-ABCDEFGH12.js": {Data: []byte("console.log(1)")}}
	e.relay = discord.New(discord.Options{Server: e.srv, Config: e.dc, PublicURL: c.PublicURL, Activity: act, Logger: logger, ClientIPs: e.srv.ClientIPs()})
	h = e.srv.Handler(false)
	hp = e.srv.Handler(true)
	return e
}

func (e *env) req(base, method, path, token string, body any) (int, map[string]any, http.Header) {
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
	r, _ := http.NewRequest(method, base+path, rd)
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	out["_raw"] = string(raw)
	return res.StatusCode, out, res.Header
}

func (e *env) do(method, path, token string, body any) (int, map[string]any) {
	e.t.Helper()
	c, out, _ := e.req(e.ts.URL, method, path, token, body)
	return c, out
}

// activity signs a Discord user into the Activity in an instance (the SDK's authorize, then the
// relay's token exchange) and returns the Activity token.
func (e *env) activity(user, instance string) string {
	e.t.Helper()
	code, out := e.do("POST", "/discord/api/token", "", map[string]string{"code": e.fake.ActivityCode(user), "instance_id": instance})
	if code != 200 {
		e.t.Fatalf("activity sign-in %s: %d %v", user, code, out)
	}
	return out["token"].(string)
}

// signIn runs the CLI sign-in (what `codeshow discord login` does) as a Discord user and
// returns the Discord-linked token.
func (e *env) signIn(user string) string {
	e.t.Helper()
	tok, err := e.cliFlow(user, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	return tok
}

type flowOpts struct {
	verifier   func(string) string // changes the verifier sent to /discord/token
	afterToken bool                // exchange the code twice
	jar        http.CookieJar
	deny       bool
}

func pkce() (string, string) {
	v := strings.Repeat("v", 20) + fmt.Sprint(time.Now().UnixNano()) + strings.Repeat("x", 20)
	sum := sha256.Sum256([]byte(v))
	return v, base64.RawURLEncoding.EncodeToString(sum[:])
}

func (e *env) cliFlow(user string, o *flowOpts) (string, error) {
	if o == nil {
		o = &flowOpts{}
	}
	e.fake.SignInAs(user, o.deny)
	got := make(chan url.Values, 1)
	lb := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.URL.Query():
		default:
		}
		io.WriteString(w, "ok")
	}))
	defer lb.Close()
	port := lb.Listener.Addr().(*net.TCPAddr).Port
	verifier, challenge := pkce()
	state := "state-" + strings.Repeat("s", 20)
	jar := o.jar
	if jar == nil {
		jar, _ = cookiejar.New(nil)
	}
	cl := &http.Client{Jar: jar}
	q := url.Values{"state": {state}, "port": {fmt.Sprint(port)}, "challenge": {challenge}, "name": {"laptop"}}
	res, err := cl.Get(e.ts.URL + "/discord/signin?" + q.Encode())
	if err != nil {
		return "", err
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	var back url.Values
	select {
	case back = <-got:
	default:
		return "", fmt.Errorf("the browser did not reach the loopback (HTTP %d: %s)", res.StatusCode, body)
	}
	if back.Get("state") != state {
		return "", fmt.Errorf("state mismatch: %v", back)
	}
	if back.Get("error") != "" {
		return "", fmt.Errorf("denied: %s", back.Get("error"))
	}
	if strings.Contains(back.Encode(), "cs_dsc_") {
		e.t.Fatal("a token in the loopback URL")
	}
	v := verifier
	if o.verifier != nil {
		v = o.verifier(verifier)
	}
	code, out := e.do("POST", "/discord/token", "", map[string]string{"code": back.Get("code"), "verifier": v})
	if o.afterToken {
		code2, out2 := e.do("POST", "/discord/token", "", map[string]string{"code": back.Get("code"), "verifier": verifier})
		if code2 != 400 {
			e.t.Fatalf("a code exchanged twice: %d %v", code2, out2)
		}
	}
	if code != 200 {
		return "", fmt.Errorf("token: %d %v", code, out)
	}
	return out["token"].(string), nil
}

func (e *env) startSession(tok, title string) string {
	e.t.Helper()
	code, out := e.do("POST", "/discord/api/v1/sessions", tok, map[string]any{"title": title})
	if code != 201 {
		e.t.Fatalf("start: %d %v", code, out)
	}
	return out["id"].(string)
}

func frames(blobs ...[]byte) []byte {
	var b bytes.Buffer
	for _, x := range blobs {
		fmt.Fprintf(&b, "%s %d\n", snapshot.Hash(x), len(x))
		b.Write(x)
	}
	return b.Bytes()
}

func (e *env) push(tok, id string, files map[string]string) string {
	e.t.Helper()
	var blobs [][]byte
	var list []snapshot.File
	for p, c := range files {
		blobs = append(blobs, []byte(c))
		list = append(list, snapshot.File{Path: p, SHA256: snapshot.Hash([]byte(c)), Size: int64(len(c))})
	}
	if code, out := e.do("POST", "/discord/api/v1/blobs", tok, frames(blobs...)); code != 200 {
		e.t.Fatalf("blobs: %d %v", code, out)
	}
	code, out := e.do("PUT", "/discord/api/v1/sessions/"+id+"/manifest", tok, map[string]any{"files": list})
	if code != 200 {
		e.t.Fatalf("manifest: %d %v", code, out)
	}
	return out["manifest"].(string)
}

func (e *env) state(act string) map[string]any {
	e.t.Helper()
	code, out := e.do("GET", "/discord/api/instance", act, nil)
	if code != 200 {
		e.t.Fatalf("instance: %d %v", code, out)
	}
	return out
}

func sessionIDs(st map[string]any) []string {
	var ids []string
	for _, s := range st["sessions"].([]any) {
		ids = append(ids, s.(map[string]any)["id"].(string))
	}
	return ids
}

// ---- tests ------------------------------------------------------------------------------------------

func TestActivityTokenExchange(t *testing.T) {
	e := newEnv(t, nil)
	e.fake.SetInstance("i-1", alice, bob)

	code, cfg := e.do("GET", "/discord/api/config", "", nil)
	if code != 200 || cfg["application_id"] != appID {
		t.Fatalf("config: %d %v", code, cfg)
	}
	if strings.Contains(cfg["_raw"].(string), secret) || strings.Contains(cfg["_raw"].(string), bot) {
		t.Fatal("a secret in api/config")
	}

	// A good code from a member: the Discord access token (for authenticate) and an Activity token.
	c := e.fake.ActivityCode(bob)
	code, out := e.do("POST", "/discord/api/token", "", map[string]string{"code": c, "instance_id": "i-1"})
	if code != 200 || !strings.HasPrefix(out["token"].(string), store.ActivityPrefix) || out["access_token"] == "" {
		t.Fatalf("exchange: %d %v", code, out)
	}
	if u := out["user"].(map[string]any); u["id"] != bob || u["name"] != "bob" {
		t.Fatalf("user: %v", u)
	}
	if n := out["expires_in"].(float64); n < 3000 || n > 3600 {
		t.Fatalf("expires_in %v", n)
	}
	// The same code again: Discord refuses it.
	if code, out := e.do("POST", "/discord/api/token", "", map[string]string{"code": c, "instance_id": "i-1"}); code != 401 {
		t.Fatalf("replayed code: %d %v", code, out)
	}
	// A made-up code.
	if code, _ := e.do("POST", "/discord/api/token", "", map[string]string{"code": "nope", "instance_id": "i-1"}); code != 401 {
		t.Fatalf("bad code: %d", code)
	}
	// Not in the instance (Discord says so): no token.
	if code, out := e.do("POST", "/discord/api/token", "", map[string]string{"code": e.fake.ActivityCode(carol), "instance_id": "i-1"}); code != 403 {
		t.Fatalf("non-member: %d %v", code, out)
	}
	// An instance that does not exist.
	if code, _ := e.do("POST", "/discord/api/token", "", map[string]string{"code": e.fake.ActivityCode(bob), "instance_id": "i-nope"}); code != 403 {
		t.Fatalf("unknown instance: %d", code)
	}
	// Malformed input.
	for _, body := range []any{map[string]string{"code": "x"}, map[string]string{"code": "x", "instance_id": "a/b"}, map[string]any{"code": "x", "instance_id": "i-1", "user_id": alice}, []byte("{")} {
		if code, _ := e.do("POST", "/discord/api/token", "", body); code != 400 {
			t.Fatalf("malformed %v: %d", body, code)
		}
	}
	// A grant without the identify scope is refused.
	e.fake.Scope.Store("guilds")
	if code, _ := e.do("POST", "/discord/api/token", "", map[string]string{"code": e.fake.ActivityCode(bob), "instance_id": "i-1"}); code != 401 {
		t.Fatalf("no identify scope: %d", code)
	}
	e.fake.Scope.Store("")
	if strings.Contains(e.log.String(), secret) || strings.Contains(e.log.String(), bot) {
		t.Fatal("a secret in the log")
	}

	// Refresh: a new token; the old one keeps working until it expires; membership is checked again.
	act := e.activity(bob, "i-1")
	code, out = e.do("POST", "/discord/api/refresh", act, map[string]any{})
	if code != 200 || out["token"] == act {
		t.Fatalf("refresh: %d %v", code, out)
	}
	if code, _ := e.do("GET", "/discord/api/instance", out["token"].(string), nil); code != 200 {
		t.Fatal("refreshed token refused")
	}
	// Expiry: two hours later the Activity token is refused.
	*e.clock = e.clock.Add(2 * time.Hour)
	if code, _ := e.do("GET", "/discord/api/instance", act, nil); code != 401 {
		t.Fatalf("expired activity token: %d", code)
	}
	if code, _ := e.do("GET", "/discord/api/instance", "", nil); code != 401 {
		t.Fatal("no token")
	}
}

func TestCLISignIn(t *testing.T) {
	e := newEnv(t, nil)
	tok := e.signIn(alice)
	if !strings.HasPrefix(tok, store.DiscordPrefix) {
		t.Fatalf("token %q", tok)
	}
	code, who := e.do("GET", "/discord/api/v1/whoami", tok, nil)
	if code != 200 || who["mode"] != "discord" || who["user"].(map[string]any)["id"] != alice || who["user"].(map[string]any)["name"] != "Alice A." {
		t.Fatalf("whoami: %d %v", code, who)
	}
	exp, _ := time.Parse(time.RFC3339, who["token"].(map[string]any)["expires"].(string))
	if d := time.Until(exp); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Fatalf("token lifetime %v", d)
	}
	// The token is stored hashed.
	var n int
	e.st.DB.QueryRow(`SELECT COUNT(*) FROM discord_tokens WHERE hash=?`, tok).Scan(&n)
	if n != 0 {
		t.Fatal("token stored in clear")
	}

	// A wrong PKCE verifier: refused, and the code is burnt.
	if _, err := e.cliFlow(alice, &flowOpts{verifier: func(v string) string { return v[:len(v)-1] + "Z" }, afterToken: true}); err == nil {
		t.Fatal("a wrong verifier was accepted")
	}
	// The code works once.
	if _, err := e.cliFlow(alice, &flowOpts{afterToken: true}); err != nil {
		t.Fatal(err)
	}
	// The user denies on Discord: the CLI hears access_denied, nothing is created.
	if _, err := e.cliFlow(alice, &flowOpts{deny: true}); err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("deny: %v", err)
	}

	// The callback in another browser (no flow cookie) is refused; a replayed state is refused.
	e.fake.SignInAs(bob, false)
	verifier, challenge := pkce()
	_ = verifier
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: noFollow.CheckRedirect}
	q := url.Values{"state": {strings.Repeat("a", 20)}, "port": {"40000"}, "challenge": {challenge}, "name": {"x"}}
	res, err := browser.Get(e.ts.URL + "/discord/signin?" + q.Encode())
	if err != nil || res.StatusCode != 302 {
		t.Fatalf("signin: %v %v", err, res)
	}
	authz, _ := url.Parse(res.Header.Get("Location"))
	if authz.Query().Get("code_challenge_method") != "S256" || authz.Query().Get("scope") != "identify" ||
		authz.Query().Get("redirect_uri") != e.ts.URL+"/discord/callback" || authz.Query().Get("code_challenge") == challenge {
		t.Fatalf("authorize URL: %s", authz)
	}
	res, _ = noFollow.Get(res.Header.Get("Location")) // the fake Discord approves
	cb := res.Header.Get("Location")
	if res, _ := noFollow.Get(cb); res.StatusCode != 400 {
		t.Fatalf("callback without the flow cookie: %d", res.StatusCode)
	}
	if res, _ := browser.Get(cb); res.StatusCode != 400 {
		t.Fatalf("callback after the flow was consumed: %d", res.StatusCode)
	}
	// Bad sign-in links.
	for _, bad := range []url.Values{{"state": {"x"}, "port": {"40000"}, "challenge": {challenge}}, {"state": {strings.Repeat("a", 20)}, "port": {"80"}, "challenge": {challenge}},
		{"state": {strings.Repeat("a", 20)}, "port": {"40000"}, "challenge": {"short"}}} {
		if res, _ := noFollow.Get(e.ts.URL + "/discord/signin?" + bad.Encode()); res.StatusCode != 400 {
			t.Fatalf("bad link %v: %d", bad, res.StatusCode)
		}
	}

	// Sign out: the token is revoked.
	code, out := e.do("POST", "/discord/signout", tok, nil)
	if code != 200 || out["revoked"] != true {
		t.Fatalf("signout: %d %v", code, out)
	}
	if code, _ := e.do("GET", "/discord/api/v1/whoami", tok, nil); code != 401 {
		t.Fatal("revoked token still works")
	}
	if strings.Contains(e.log.String(), tok) || strings.Contains(e.log.String(), secret) {
		t.Fatal("a secret in the log")
	}
}

func TestTokenScopeAndIsolation(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	dsc := e.signIn(alice)
	keyed, _, err := e.st.CreateKey(ctx, 1, "owner", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	e.fake.SetInstance("i-1", alice, bob)
	act := e.activity(bob, "i-1")

	// The Discord token works only on the relay's ingest, never on the server's own API.
	for _, p := range []string{"/api/v1/whoami", "/api/v1/sessions", "/api/v1/usage"} {
		if code, _ := e.do("GET", p, dsc, nil); code != 401 && code != 403 {
			t.Fatalf("discord token on %s: %d", p, code)
		}
	}
	if code, _ := e.do("POST", "/api/v1/sessions", dsc, map[string]any{"title": "x"}); code != 401 && code != 403 {
		t.Fatalf("discord token created a normal session: %d", code)
	}
	// Other tokens are refused by the relay's ingest.
	for _, tok := range []string{keyed, act, "cs_dsc_made_up_token_aaaaaaaaaaaaaaaaaaaaaa"} {
		if code, _ := e.do("POST", "/discord/api/v1/sessions", tok, map[string]any{"title": "x"}); code != 401 {
			t.Fatalf("token %s… on discord ingest: %d", tok[:8], code)
		}
	}
	// The Activity token reads nothing it is not bound to and cannot push.
	if code, _ := e.do("POST", "/discord/api/v1/blobs", act, frames([]byte("x"))); code != 401 {
		t.Fatal("activity token pushed")
	}

	// A Discord session: always throwaway, no public link.
	if code, out := e.do("POST", "/discord/api/v1/sessions", dsc, map[string]any{"title": "x", "throwaway": false}); code != 400 {
		t.Fatalf("non-throwaway discord session: %d %v", code, out)
	}
	code, out := e.do("POST", "/discord/api/v1/sessions", dsc, map[string]any{"title": "demo"})
	if code != 201 || out["throwaway"] != true || out["discord"] != true || out["link"] != nil || out["url"] != nil {
		t.Fatalf("start: %d %v", code, out)
	}
	id := out["id"].(string)
	m := e.push(dsc, id, map[string]string{"main.go": "package main // secret-ish " + id})

	// Never on the public read routes, on either listener, even with the id.
	for _, base := range []string{e.ts.URL, e.pub.URL} {
		for _, p := range []string{"/live/" + id + "/live.json", "/live/" + id + "/events", "/snapshots/" + m + "/manifest.json"} {
			if code, _, _ := e.req(base, "GET", p, "", nil); code != 404 {
				t.Fatalf("%s%s: %d", base, p, code)
			}
		}
	}
	// The owner's keyed token cannot touch it either.
	if code, _ := e.do("POST", "/api/v1/sessions/"+id+"/end", keyed, nil); code != 404 && code != 403 {
		t.Fatalf("keyed token ended a discord session: %d", code)
	}
	// Another streamer's Discord token cannot push to it or end it.
	other := e.signIn(carol)
	if code, _ := e.do("PUT", "/discord/api/v1/sessions/"+id+"/cursor", other, map[string]any{"file": "main.go", "line": 1}); code != 404 && code != 403 {
		t.Fatalf("another user's token pushed: %d", code)
	}
	if code, _ := e.do("POST", "/discord/api/v1/sessions/"+id+"/end", other, nil); code != 404 && code != 403 {
		t.Fatalf("another user's token ended it: %d", code)
	}
	// Not bound: the Activity cannot read it.
	if code, _ := e.do("GET", "/discord/live/"+id+"/live.json", act, nil); code != 404 {
		t.Fatalf("unbound read: %d", code)
	}
}

func TestBindOnlyByStreamer(t *testing.T) {
	e := newEnv(t, nil)
	dsc := e.signIn(alice)
	id := e.startSession(dsc, "alice's code")
	e.push(dsc, id, map[string]string{"a.go": "package a"})
	e.fake.SetInstance("i-1", alice, bob)
	actBob := e.activity(bob, "i-1")
	actAlice := e.activity(alice, "i-1")

	// Bob sees nothing yet; Alice is told she is a streamer with a live, unbound session.
	if ids := sessionIDs(e.state(actBob)); len(ids) != 0 {
		t.Fatalf("bob sees %v before binding", ids)
	}
	st := e.state(actAlice)
	you := st["you"].(map[string]any)
	if you["streamer"] != true || len(you["live"].([]any)) != 1 || len(you["bound"].([]any)) != 0 {
		t.Fatalf("alice's state: %v", st)
	}
	// Bob cannot bind Alice's session, whatever he sends.
	for _, body := range []any{map[string]any{}, map[string]any{"session": id}} {
		if code, out := e.do("POST", "/discord/api/bind", actBob, body); code != 409 {
			t.Fatalf("bob bound: %d %v", code, out)
		}
	}
	if code, _ := e.do("POST", "/discord/api/bind", actBob, map[string]any{"session": id, "user_id": alice}); code != 400 {
		t.Fatal("a client-supplied user id was accepted")
	}
	// Alice, no longer in the instance (Discord asked fresh): refused.
	e.fake.SetInstance("i-1", bob)
	if code, out := e.do("POST", "/discord/api/bind", actAlice, map[string]any{}); code != 403 {
		t.Fatalf("bind after leaving: %d %v", code, out)
	}
	e.fake.SetInstance("i-1", alice, bob)

	// Long-poll: Bob waits; Alice binds; Bob's request returns with the session.
	before := e.state(actBob)["etag"].(string)
	type res struct {
		code int
		out  map[string]any
	}
	got := make(chan res, 1)
	go func() {
		c, o, _ := e.req(e.ts.URL, "GET", "/discord/api/instance?after="+before+"&wait=10", actBob, nil)
		got <- res{c, o}
	}()
	time.Sleep(100 * time.Millisecond)
	if code, out := e.do("POST", "/discord/api/bind", actAlice, map[string]any{}); code != 200 || len(sessionIDs(out)) != 1 {
		t.Fatalf("alice binds: %d %v", code, out)
	}
	select {
	case r := <-got:
		if r.code != 200 || len(sessionIDs(r.out)) != 1 || sessionIDs(r.out)[0] != id {
			t.Fatalf("bob's long-poll: %d %v", r.code, r.out)
		}
		s := r.out["sessions"].([]any)[0].(map[string]any)
		if s["mine"] != false || s["user"].(map[string]any)["id"] != alice {
			t.Fatalf("session entry: %v", s)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the long-poll did not wake up")
	}
	// Bob reads it now.
	code, live := e.do("GET", "/discord/live/"+id+"/live.json", actBob, nil)
	if code != 200 || live["session"] != id {
		t.Fatalf("bob reads: %d %v", code, live)
	}
	mh := live["manifest"].(string)
	if code, _ := e.do("GET", "/discord/snapshots/"+mh+"/manifest.json", actBob, nil); code != 200 {
		t.Fatal("bob reads the manifest")
	}
	if code, _ := e.do("GET", "/discord/snapshots/"+mh+"/blobs/"+snapshot.Hash([]byte("package a")), actBob, nil); code != 200 {
		t.Fatal("bob reads the blob")
	}
	// Without the token: nothing.
	if code, _ := e.do("GET", "/discord/live/"+id+"/live.json", "", nil); code != 401 {
		t.Fatal("unauthenticated read")
	}
	// Bob cannot unbind it; Alice can.
	if code, _ := e.do("POST", "/discord/api/unbind", actBob, map[string]any{"session": id}); code != 404 {
		t.Fatal("bob unbound alice's session")
	}
	if code, out := e.do("POST", "/discord/api/unbind", actAlice, map[string]any{"session": id}); code != 200 || len(sessionIDs(out)) != 0 {
		t.Fatalf("alice unbinds: %d %v", code, out)
	}
	if code, _ := e.do("GET", "/discord/live/"+id+"/live.json", actBob, nil); code != 404 {
		t.Fatal("read after unbind")
	}
	// Report: only about a session shown here.
	if code, _ := e.do("POST", "/discord/api/report", actBob, map[string]any{"session": id, "reason": "secrets"}); code != 404 {
		t.Fatal("report about an unbound session")
	}
	e.do("POST", "/discord/api/bind", actAlice, map[string]any{})
	if code, out := e.do("POST", "/discord/api/report", actBob, map[string]any{"session": id, "reason": "secrets", "details": "an API key on line 3"}); code != 200 {
		t.Fatalf("report: %d %v", code, out)
	}
	reports, _ := e.st.ListReports(context.Background(), false)
	if len(reports) != 1 || reports[0].Target != "#live="+id || !strings.Contains(reports[0].Contact, bob) {
		t.Fatalf("reports: %+v", reports)
	}
}

func TestInstanceIsolation(t *testing.T) {
	e := newEnv(t, nil)
	dscA, dscC := e.signIn(alice), e.signIn(carol)
	idA := e.startSession(dscA, "a")
	idC := e.startSession(dscC, "c")
	e.push(dscA, idA, map[string]string{"a.go": "A"})
	e.push(dscC, idC, map[string]string{"c.go": "C"})
	e.fake.SetInstance("i-1", alice, bob)
	e.fake.SetInstance("i-2", carol)
	actA, actB, actC := e.activity(alice, "i-1"), e.activity(bob, "i-1"), e.activity(carol, "i-2")
	e.do("POST", "/discord/api/bind", actA, map[string]any{})
	e.do("POST", "/discord/api/bind", actC, map[string]any{})

	if ids := sessionIDs(e.state(actB)); len(ids) != 1 || ids[0] != idA {
		t.Fatalf("i-1 sees %v", ids)
	}
	if ids := sessionIDs(e.state(actC)); len(ids) != 1 || ids[0] != idC {
		t.Fatalf("i-2 sees %v", ids)
	}
	// Cross reads are 404, like an id that never existed.
	if code, _ := e.do("GET", "/discord/live/"+idC+"/live.json", actB, nil); code != 404 {
		t.Fatal("i-1 read i-2's session")
	}
	_, lc := e.do("GET", "/discord/live/"+idC+"/live.json", actC, nil)
	if code, _ := e.do("GET", "/discord/snapshots/"+lc["manifest"].(string)+"/manifest.json", actB, nil); code != 404 {
		t.Fatal("i-1 read i-2's manifest")
	}
	// Bob's token is bound to i-1: a second instance needs a new sign-in there (and membership).
	if code, _ := e.do("POST", "/discord/api/token", "", map[string]string{"code": e.fake.ActivityCode(bob), "instance_id": "i-2"}); code != 403 {
		t.Fatal("bob got a token for an instance he is not in")
	}
	// A streamer in two instances shows the same session in both.
	e.fake.SetInstance("i-2", carol, alice)
	actA2 := e.activity(alice, "i-2")
	e.do("POST", "/discord/api/bind", actA2, map[string]any{})
	if ids := sessionIDs(e.state(actC)); len(ids) != 2 {
		t.Fatalf("i-2 after alice joined: %v", ids)
	}
	// Two streamers in one instance: both listed (the Activity shows a picker).
	e.fake.SetInstance("i-1", alice, bob, carol)
	actC1 := e.activity(carol, "i-1")
	e.do("POST", "/discord/api/bind", actC1, map[string]any{})
	if ids := sessionIDs(e.state(actB)); len(ids) != 2 {
		t.Fatalf("picker: %v", ids)
	}
}

func TestLimits(t *testing.T) {
	e := newEnv(t, func(c *config.Config) {
		c.Discord.SessionsPerUserPerHour = 3
		c.Discord.SessionsPerIPPerHour = 4
	})
	dsc := e.signIn(alice)
	id := e.startSession(dsc, "one")
	// One live session per user (default).
	if code, out := e.do("POST", "/discord/api/v1/sessions", dsc, map[string]any{"title": "two"}); code != 429 {
		t.Fatalf("second concurrent: %d %v", code, out)
	}
	e.do("POST", "/discord/api/v1/sessions/"+id+"/end", dsc, nil)
	e.startSession(dsc, "two")
	// Per user per hour: 3.
	_, out := e.do("GET", "/discord/api/v1/whoami", dsc, nil)
	_ = out
	for _, s := range e.listLive(alice) {
		e.do("POST", "/discord/api/v1/sessions/"+s+"/end", dsc, nil)
	}
	e.startSession(dsc, "three")
	for _, s := range e.listLive(alice) {
		e.do("POST", "/discord/api/v1/sessions/"+s+"/end", dsc, nil)
	}
	if code, out := e.do("POST", "/discord/api/v1/sessions", dsc, map[string]any{"title": "four"}); code != 429 || !strings.Contains(out["error"].(string), "hour") {
		t.Fatalf("per-user hourly: %d %v", code, out)
	}
	// Per address per hour: 4 (bob, same address, gets one more).
	dscB := e.signIn(bob)
	e.startSession(dscB, "b1")
	for _, s := range e.listLive(bob) {
		e.do("POST", "/discord/api/v1/sessions/"+s+"/end", dscB, nil)
	}
	if code, out := e.do("POST", "/discord/api/v1/sessions", dscB, map[string]any{"title": "b2"}); code != 429 || !strings.Contains(out["error"].(string), "address") {
		t.Fatalf("per-address hourly: %d %v", code, out)
	}
	// An hour later it works again.
	*e.clock = e.clock.Add(61 * time.Minute)
	e.startSession(dscB, "b3")

	// Activity API rate limit per Discord user.
	e.fake.SetInstance("i-1", bob)
	act := e.activity(bob, "i-1")
	limited := false
	for i := 0; i < 400; i++ {
		if code, _ := e.do("GET", "/discord/api/instance", act, nil); code == 429 {
			limited = true
			break
		}
	}
	if !limited {
		t.Fatal("no per-user rate limit on the Activity API")
	}
}

func (e *env) listLive(user string) []string {
	e.t.Helper()
	a, err := e.st.DiscordAccount(context.Background(), user)
	if err != nil {
		e.t.Fatal(err)
	}
	ss, err := e.st.LiveDiscordSessions(context.Background(), a.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	var ids []string
	for _, s := range ss {
		ids = append(ids, s.ID)
	}
	return ids
}

func TestExpiryAndDeletion(t *testing.T) {
	e := newEnv(t, func(c *config.Config) { c.Discord.SessionTTL.Duration = 2 * time.Hour })
	ctx := context.Background()
	dsc := e.signIn(alice)
	id := e.startSession(dsc, "x")
	e.push(dsc, id, map[string]string{"a.go": "unique content " + id})
	e.fake.SetInstance("i-1", alice, bob)
	actA := e.activity(alice, "i-1")
	e.do("POST", "/discord/api/bind", actA, map[string]any{})

	// Keep it busy (no idle end), but the session lifetime still ends it.
	for i := 0; i < 5; i++ {
		*e.clock = e.clock.Add(25 * time.Minute)
		e.do("PUT", "/discord/api/v1/sessions/"+id+"/cursor", dsc, map[string]any{"file": "a.go", "line": i + 1})
		e.srv.ReapNow(ctx)
	}
	if _, err := e.st.GetSession(ctx, id); err == nil {
		t.Fatal("the session outlived its lifetime")
	}
	var n int
	e.st.DB.QueryRow(`SELECT COUNT(*) FROM discord_bindings`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d bindings left", n)
	}
	e.st.DB.QueryRow(`SELECT COUNT(*) FROM blobs`).Scan(&n)
	if n != 0 {
		t.Fatalf("%d blobs left", n)
	}
	// The session lifetime can never exceed 24 h.
	c := &config.Config{Discord: config.Discord{SessionTTL: config.Duration{Duration: 72 * time.Hour}}}
	if d := c.EffectiveDiscord().SessionTTL.Duration; d > 24*time.Hour {
		t.Fatalf("session ttl %v", d)
	}

	// The Discord account is forgotten once its token is revoked and nothing is left.
	e.do("POST", "/discord/signout", dsc, nil)
	*e.clock = e.clock.Add(2 * time.Hour)
	e.srv.ReapNow(ctx)
	if _, err := e.st.DiscordAccount(ctx, alice); err == nil {
		t.Fatal("the Discord account is still there")
	}
	for _, tbl := range []string{"discord_tokens", "discord_grants", "discord_flows", "activity_tokens"} {
		e.st.DB.QueryRow(`SELECT COUNT(*) FROM ` + tbl).Scan(&n)
		if n != 0 {
			t.Fatalf("%s: %d rows left", tbl, n)
		}
	}
	// A Discord-linked token expires after token_ttl.
	dsc2 := e.signIn(bob)
	*e.clock = e.clock.Add(31 * 24 * time.Hour)
	if code, _ := e.do("GET", "/discord/api/v1/whoami", dsc2, nil); code != 401 {
		t.Fatal("expired Discord token still works")
	}
}

func TestPublicListenerAllowlist(t *testing.T) {
	e := newEnv(t, nil)
	dsc := e.signIn(alice)
	keyed, _, _ := e.st.CreateKey(context.Background(), 1, "owner", nil, nil)
	allowed := map[string]int{
		"GET /discord/api/config":        200,
		"GET /discord/":                  200,
		"GET /discord/app-ABCDEFGH12.js": 200,
		"GET /healthz":                   200,
		"GET /discord/api/v1/whoami":     200, // with the Discord token
	}
	for k, want := range allowed {
		m, p, _ := strings.Cut(k, " ")
		tok := ""
		if strings.Contains(p, "/api/v1/") {
			tok = dsc
		}
		if code, _, _ := e.req(e.pub.URL, m, p, tok, nil); code != want {
			t.Fatalf("public %s: %d, want %d", k, code, want)
		}
	}
	for _, k := range []string{"GET /", "GET /index.html", "GET /site.json", "GET /api/v1/whoami", "POST /api/v1/sessions", "POST /api/v1/throwaway",
		"GET /cli/authorize", "POST /cli/token", "GET /admin", "GET /dashboard", "GET /abuse", "GET /live/abcdefghijklmnopqrstuvwxyz/live.json",
		"GET /snapshots/" + strings.Repeat("a", 64) + "/manifest.json", "GET /favicon.svg", "GET /terms"} {
		m, p, _ := strings.Cut(k, " ")
		if code, _, _ := e.req(e.pub.URL, m, p, keyed, nil); code != 404 {
			t.Fatalf("public %s: %d, want 404", k, code)
		}
	}
	// The Activity's files carry its CSP.
	_, _, h := e.req(e.pub.URL, "GET", "/discord/", "", nil)
	if h.Get("Content-Security-Policy") != discord.ActivityCSP || strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors") {
		t.Fatalf("CSP %q", h.Get("Content-Security-Policy"))
	}
	// public_only = false: the read-only viewer routes are public too, the owner's API still is not.
	e2 := newEnv(t, func(c *config.Config) { f := false; c.Discord.PublicOnly = &f })
	if code, _, _ := e2.req(e2.pub.URL, "GET", "/site.json", "", nil); code != 200 {
		t.Fatal("public_only=false: /site.json")
	}
	if code, _, _ := e2.req(e2.pub.URL, "GET", "/api/v1/whoami", "", nil); code != 404 {
		t.Fatal("public_only=false: the API is public")
	}
	// The local listener serves everything, and the web viewer never serves the Activity's folder.
	if code, _, _ := e.req(e.ts.URL, "GET", "/site.json", "", nil); code != 200 {
		t.Fatal("local /site.json")
	}
}

func TestDiscordUnreachable(t *testing.T) {
	e := newEnv(t, nil)
	e.fakeTS.Close()
	code, out := e.do("POST", "/discord/api/token", "", map[string]string{"code": "c", "instance_id": "i-1"})
	if code != 502 {
		t.Fatalf("discord down: %d %v", code, out)
	}
}

// TestBan: revoking a token does not stop a Discord user from signing in again; a ban does. A
// banned user's tokens stop working at once, their sessions go, new sign-ins (CLI) are refused,
// and the ban survives the pruning that forgets idle Discord accounts. Unban lifts it.
func TestBan(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	e.fake.SetInstance("i-1", alice, bob)
	dsc := e.signIn(alice)
	id := e.startSession(dsc, "x")
	e.push(dsc, id, map[string]string{"a.go": "ban me " + id})
	actA := e.activity(alice, "i-1")
	if code, out := e.do("POST", "/discord/api/bind", actA, map[string]any{}); code != 200 {
		t.Fatalf("bind: %d %v", code, out)
	}

	ids, err := e.st.BanDiscordUser(ctx, alice)
	if err != nil || len(ids) != 1 || ids[0] != id {
		t.Fatalf("ban: %v %v", ids, err)
	}
	for _, sid := range ids {
		if err := e.srv.EndDiscordSession(ctx, sid); err != nil {
			t.Fatal(err)
		}
	}
	if code, _ := e.do("GET", "/discord/api/v1/whoami", dsc, nil); code != 401 {
		t.Fatalf("a banned user's token still works: %d", code)
	}
	if _, err := e.cliFlow(alice, nil); err == nil {
		t.Fatal("a banned user signed in again")
	}
	if code, _ := e.do("POST", "/discord/api/bind", actA, map[string]any{}); code != 403 {
		t.Fatalf("a banned user can bind: %d", code)
	}
	if st := e.state(actA); len(sessionIDs(st)) != 0 {
		t.Fatalf("the banned user's session is still shown: %v", st)
	}
	// The ban outlives every token and the reaper's forgetting of idle accounts.
	*e.clock = e.clock.Add(40 * 24 * time.Hour)
	e.srv.ReapNow(ctx)
	if a, err := e.st.DiscordAccount(ctx, alice); err != nil || !a.Suspended {
		t.Fatalf("the ban was forgotten: %v %v", a, err)
	}
	if _, err := e.cliFlow(alice, nil); err == nil {
		t.Fatal("a banned user signed in after the reaper ran")
	}
	// A user who never signed in can be banned too.
	if _, err := e.st.BanDiscordUser(ctx, carol); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cliFlow(carol, nil); err == nil {
		t.Fatal("a pre-emptively banned user signed in")
	}
	if _, err := e.st.BanDiscordUser(ctx, "not-an-id"); err == nil {
		t.Fatal("banned a non-snowflake")
	}
	if err := e.st.UnbanDiscordUser(ctx, alice); err != nil {
		t.Fatal(err)
	}
	tok := e.signIn(alice)
	if code, _ := e.do("GET", "/discord/api/v1/whoami", tok, nil); code != 200 {
		t.Fatalf("unbanned user's new token: %d", code)
	}
}
