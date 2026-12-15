package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/cliauth"
)

var formField = regexp.MustCompile(`name="(state|port|challenge|name)" value="([^"]*)"`)

// approveIn drives the browser through the approval page and returns where the server sent it.
func approveIn(t *testing.T, b *browser, authURL, action string) string {
	t.Helper()
	res, body := b.get(authURL)
	if res.StatusCode != 200 {
		t.Fatalf("authorize page: %d %s", res.StatusCode, loc(res))
	}
	if !strings.Contains(body, "Create a key for codeshow on testhost?") {
		t.Fatalf("approval page does not name the computer:\n%.600s", body)
	}
	if csp := res.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "form-action 'self' http://127.0.0.1:") {
		t.Fatalf("CSP does not allow the loopback redirect: %s", csp)
	}
	form := url.Values{"csrf": {csrfOf(t, body)}, "action": {action}}
	for _, m := range formField.FindAllStringSubmatch(body, -1) {
		form.Set(m[1], m[2])
	}
	res, _ = b.post("/cli/authorize", form)
	if res.StatusCode != 303 || !strings.HasPrefix(loc(res), "http://127.0.0.1:") {
		t.Fatalf("approve: %d %s", res.StatusCode, loc(res))
	}
	return loc(res)
}

// login runs cliauth.Login against the harness with a scripted browser.
func login(t *testing.T, h *harness, browse func(authURL string)) (*cliauth.Result, error) {
	t.Helper()
	return cliauth.Login(context.Background(), cliauth.Options{
		Server: h.ts.URL + "/", Name: "testhost", Timeout: 20 * time.Second,
		Open: func(u string) error { go browse(u); return nil },
	})
}

func follow(t *testing.T, u string) int {
	t.Helper()
	res, err := http.Get(u)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

func TestCLILoginSignedIn(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.githubSignIn("alice", 1001)
	var codeURL string
	res, err := login(t, h, func(u string) {
		codeURL = approveIn(t, b, u, "approve")
		follow(t, codeURL)
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.Key, "cs_live_") || res.Name != "codeshow on testhost" {
		t.Fatalf("result: prefix %q name %q", res.Prefix, res.Name)
	}
	if st, who := h.api("GET", "/api/v1/whoami", res.Key, nil); st != 200 {
		t.Fatalf("new key does not work: %d %v", st, who["_raw"])
	}
	// The key never went through the browser, and nothing secret is logged.
	if strings.Contains(codeURL, res.Key) {
		t.Fatal("key in the loopback redirect")
	}
	code := mustQuery(t, codeURL, "code")
	logs := h.logs.String()
	for what, secret := range map[string]string{"key": res.Key, "code": code} {
		if strings.Contains(logs, secret) {
			t.Fatalf("%s found in server logs", what)
		}
	}
	if !strings.Contains(b.dashboard(), "codeshow on testhost") {
		t.Fatal("key not listed in the dashboard")
	}
	// The code was single-use: replaying it (even with the right verifier, which an attacker
	// would not have) gets nothing.
	if st, _ := h.api("POST", "/cli/token", "", map[string]string{"code": code, "verifier": strings.Repeat("a", 43)}); st != 400 {
		t.Fatalf("replayed code: %d", st)
	}
}

func mustQuery(t *testing.T, u, k string) string {
	t.Helper()
	pu, err := url.Parse(u)
	if err != nil || pu.Query().Get(k) == "" {
		t.Fatalf("no %s in %s", k, u)
	}
	return pu.Query().Get(k)
}

func TestCLILoginSignsInFirstAndReturns(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	res, err := login(t, h, func(u string) {
		r, _ := b.get(u)
		if r.StatusCode != 303 || !strings.HasSuffix(loc(r), "/signin") {
			t.Errorf("signed out: want redirect to sign-in, got %d %s", r.StatusCode, loc(r))
			return
		}
		h.gh.mu.Lock()
		h.gh.next = githubUser{ID: 2002, Login: "bob"}
		h.gh.mu.Unlock()
		r, _ = b.get("/auth/github")
		r, _ = b.get(loc(r))
		r, _ = b.get(loc(r)) // callback: back to the approval page, not the dashboard
		if r.StatusCode != 303 || !strings.Contains(loc(r), "/cli/authorize?") {
			t.Errorf("after sign-in: %d %s", r.StatusCode, loc(r))
			return
		}
		follow(t, approveIn(t, b, loc(r), "approve"))
	})
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := h.api("GET", "/api/v1/whoami", res.Key, nil); st != 200 {
		t.Fatal("key does not work")
	}
}

func TestCLILoginDenied(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.githubSignIn("carol", 3003)
	_, err := login(t, h, func(u string) { follow(t, approveIn(t, b, u, "deny")) })
	if !errors.Is(err, cliauth.ErrDenied) {
		t.Fatalf("want ErrDenied, got %v", err)
	}
	if strings.Contains(b.dashboard(), "codeshow on testhost") {
		t.Fatal("a key was created although the person cancelled")
	}
}

func TestCLILoginWrongStateAndStolenCode(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.githubSignIn("dave", 4004)
	res, err := login(t, h, func(u string) {
		codeURL := approveIn(t, b, u, "approve")
		pu, _ := url.Parse(codeURL)
		q := pu.Query()
		// 1. Another local process guesses the port but not the state: refused, login keeps waiting.
		forged := *pu
		st := q.Get("state")
		first := "x"
		if st[0] == 'x' {
			first = "y" // never equal to the real state
		}
		fq := url.Values{"state": {first + st[1:]}, "code": {q.Get("code")}}
		forged.RawQuery = fq.Encode()
		if st := follow(t, forged.String()); st != 400 {
			t.Errorf("wrong state accepted: %d", st)
		}
		// 2. A DNS-rebinding page reaches the listener under another host name: refused.
		req, _ := http.NewRequest("GET", codeURL, nil)
		req.Host = "evil.example:" + pu.Port()
		if r, err := http.DefaultClient.Do(req); err == nil {
			r.Body.Close()
			if r.StatusCode == 200 {
				t.Errorf("foreign Host accepted")
			}
		}
		// 3. The real redirect completes the login.
		follow(t, codeURL)
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Key == "" {
		t.Fatal("no key")
	}

	// A stolen code without the verifier is useless, and it burns the code for good.
	var stolen string
	_, err = login(t, h, func(u string) {
		codeURL := approveIn(t, b, u, "approve")
		stolen = mustQuery(t, codeURL, "code")
		if st, _ := h.api("POST", "/cli/token", "", map[string]string{"code": stolen, "verifier": strings.Repeat("b", 43)}); st != 400 {
			t.Errorf("stolen code with a wrong verifier: %d", st)
		}
		follow(t, codeURL) // the real CLI now fails too: the code is burnt
	})
	if err == nil || !strings.Contains(err.Error(), "did not issue a key") {
		t.Fatalf("burnt code: want refusal, got %v", err)
	}
}

func TestCLIAuthorizeValidatesInput(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	b.githubSignIn("erin", 5005)
	good := url.Values{"state": {strings.Repeat("s", 43)}, "port": {"50123"}, "challenge": {strings.Repeat("c", 43)}, "name": {"host"}}
	for k, bad := range map[string]string{"state": "short", "port": "80", "challenge": "x"} {
		q := url.Values{}
		for kk, v := range good {
			q[kk] = v
		}
		q.Set(k, bad)
		if r, _ := b.get("/cli/authorize?" + q.Encode()); r.StatusCode != 400 {
			t.Errorf("bad %s accepted: %d", k, r.StatusCode)
		}
	}
	// The approval page shows a cleaned name (no bidi overrides / control characters).
	q := url.Values{}
	for kk, v := range good {
		q[kk] = v
	}
	q.Set("name", "my‮mac\x07")
	_, body := b.get("/cli/authorize?" + q.Encode())
	if !strings.Contains(body, "codeshow on mymac?") {
		t.Fatalf("name not cleaned: %.300s", body)
	}
	// Approving needs the session's CSRF token.
	form := url.Values{"action": {"approve"}}
	for kk, v := range good {
		form[kk] = v
	}
	if r, _ := b.post("/cli/authorize", form); r.StatusCode != 403 {
		t.Fatalf("approve without CSRF: %d", r.StatusCode)
	}
	// Approving from another site is refused.
	form.Set("csrf", csrfOf(t, b.dashboard()))
	if r, _ := b.post("/cli/authorize", form, "Origin", "https://evil.example"); r.StatusCode != 403 {
		t.Fatalf("cross-site approve: %d", r.StatusCode)
	}
}

// The fallback address shown in the terminal is short (a full authorize URL does not fit on one
// line, and a cut-off URL cannot be copied): it redirects to the authorize URL the browser got,
// only for exactly this loopback host, and is unguessable.
func TestCLILoginShortFallbackURL(t *testing.T) {
	h := newHarness(t, nil)
	ready := make(chan string, 1)
	opened := make(chan string, 1)
	go cliauth.Login(context.Background(), cliauth.Options{
		Server: h.ts.URL + "/", Name: "testhost", Timeout: 5 * time.Second,
		Ready: func(u string) { ready <- u },
		Open:  func(u string) error { opened <- u; return nil },
	})
	short, full := <-ready, <-opened
	if len(short) > 60 || !strings.HasPrefix(short, "http://127.0.0.1:") || !strings.Contains(short, "/go/") {
		t.Fatalf("short URL: %q", short)
	}
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noFollow.Get(short)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 302 || res.Header.Get("Location") != full {
		t.Fatalf("redirect: %d %q, want %q", res.StatusCode, res.Header.Get("Location"), full)
	}
	u, _ := url.Parse(short)
	req, _ := http.NewRequest("GET", short, nil)
	req.Host = "localhost:" + u.Port() // a DNS-rebinding style name
	if res, err := noFollow.Do(req); err == nil {
		res.Body.Close()
		if res.StatusCode == 302 {
			t.Fatal("redirect served for a foreign Host")
		}
	}
	if st := follow(t, "http://"+u.Host+"/go/guess"); st != 404 {
		t.Fatalf("guessed path: %d", st)
	}
}
