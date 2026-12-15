package web

// "Sign in with your browser" for `codeshow setup` / `codeshow login` (loopback flow, like gh
// and gcloud, with PKCE):
//
//  1. The CLI listens on 127.0.0.1:<random port>, makes a random state and a random verifier,
//     and opens /cli/authorize?state=…&port=…&challenge=base64url(sha256(verifier))&name=<host>.
//  2. The signed-in user sees "Create a key for codeshow on <host>?" and approves (a POST with
//     the session's CSRF token).
//  3. The server stores a one-time code (hashed, 5 minutes) bound to the account and the
//     challenge, and redirects the browser to http://127.0.0.1:<port>/callback?state=…&code=….
//  4. The CLI checks state, then POSTs code + verifier to /cli/token and receives the key.
//
// The key itself never travels through the browser: not in a URL, not in history, not on a
// page. A stolen redirect (code) is useless without the verifier, and the code burns on its first
// use whatever the outcome.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/lcommit/codeshow/internal/store"
)

const cliGrantTTL = 5 * time.Minute

var (
	cliStateRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	cliChallengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	cliVerifierRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
)

type cliRequest struct {
	State, Challenge, Name string
	Port                   int
}

// cleanName keeps a host name displayable: printable, no bidi controls, at most 60 runes.
func cleanName(s string) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.TrimSpace(s) {
		if !unicode.IsPrint(r) || unicode.Is(unicode.Bidi_Control, r) {
			continue
		}
		if n == 60 {
			break
		}
		b.WriteRune(r)
		n++
	}
	if b.Len() == 0 {
		return "this computer"
	}
	return b.String()
}

func parseCLIRequest(get func(string) string) (*cliRequest, error) {
	q := &cliRequest{State: get("state"), Challenge: get("challenge"), Name: cleanName(get("name"))}
	if !cliStateRe.MatchString(q.State) {
		return nil, errors.New("bad state")
	}
	if !cliChallengeRe.MatchString(q.Challenge) {
		return nil, errors.New("bad challenge")
	}
	p, err := strconv.Atoi(get("port"))
	if err != nil || p < 1024 || p > 65535 {
		return nil, errors.New("bad port")
	}
	q.Port = p
	return q, nil
}

func (q *cliRequest) loopback(params url.Values) string {
	return fmt.Sprintf("http://127.0.0.1:%d/callback?%s", q.Port, params.Encode())
}

func (q *cliRequest) query() string {
	v := url.Values{"state": {q.State}, "port": {strconv.Itoa(q.Port)}, "challenge": {q.Challenge}, "name": {q.Name}}
	return "cli/authorize?" + v.Encode()
}

// nextCookie remembers where to return after sign-in (only ever a cli/authorize URL we built).
func (w *Web) nextCookie() string { return w.cookie + "-next" }

func (w *Web) cliAuthorizeForm(rw http.ResponseWriter, r *http.Request) {
	q, err := parseCLIRequest(r.URL.Query().Get)
	if err != nil {
		w.fail(rw, r, 400, "This sign-in link from the codeshow command is incomplete ("+err.Error()+"). Run the command again.")
		return
	}
	a, ws := w.current(r)
	if a == nil {
		// Come back here after signing in. Strict: only our own cli/authorize path is stored.
		w.setCookie(rw, w.nextCookie(), base64.RawURLEncoding.EncodeToString([]byte(q.query())), 900, w.base, true)
		w.redirect(rw, r, "signin")
		return
	}
	// The approve form's redirect goes to the CLI's loopback listener; browsers apply
	// form-action to redirects after a form submission, so allow exactly that origin.
	rw.Header().Set("Content-Security-Policy", fmt.Sprintf("default-src 'none'; style-src %s; img-src 'self' data:; form-action 'self' http://127.0.0.1:%d; frame-ancestors 'none'; base-uri 'none'", w.styleCSP, q.Port))
	w.render(rw, r, 200, "cli-authorize", page{Title: "Create a key for codeshow", User: a, CSRF: ws.CSRF, Data: q})
}

func (w *Web) cliAuthorize(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
	q, err := parseCLIRequest(r.PostFormValue)
	if err != nil {
		w.fail(rw, r, 400, "This request from the codeshow command is incomplete. Run the command again.")
		return
	}
	if r.PostFormValue("action") != "approve" {
		http.Redirect(rw, r, q.loopback(url.Values{"state": {q.State}, "error": {"access_denied"}}), http.StatusSeeOther)
		return
	}
	if lim := w.accountLimits(a).Keys; lim > 0 && int64(a.Keys) >= lim {
		w.fail(rw, r, 409, fmt.Sprintf("You already have %d active keys (the limit). Revoke one in the dashboard, then run the command again.", a.Keys))
		return
	}
	code, err := w.st.CreateCLIGrant(r.Context(), a.ID, q.Challenge, "codeshow on "+q.Name, cliGrantTTL)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	w.o.Logger.Info("cli key approved", "account", a.ID)
	http.Redirect(rw, r, q.loopback(url.Values{"state": {q.State}, "code": {code}}), http.StatusSeeOther)
}

// cliToken exchanges code + verifier for a key (JSON; called by the CLI, not a browser).
func (w *Web) cliToken(rw http.ResponseWriter, r *http.Request) {
	reply := func(status int, v any) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(status)
		_ = json.NewEncoder(rw).Encode(v)
	}
	if ok, _ := w.authRL.Allow("auth:" + w.ip(r)); !ok {
		rw.Header().Set("Retry-After", "600")
		reply(429, map[string]string{"error": "too many attempts; try again later"})
		return
	}
	var req struct {
		Code     string `json:"code"`
		Verifier string `json:"verifier"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(rw, r.Body, 4<<10)).Decode(&req); err != nil {
		reply(400, map[string]string{"error": "bad request"})
		return
	}
	if !cliVerifierRe.MatchString(req.Verifier) {
		req.Verifier = "" // still burn the code below
	}
	sum := sha256.Sum256([]byte(req.Verifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	token, k, err := w.st.ExchangeCLIGrant(r.Context(), req.Code, func(challenge string) bool {
		return req.Verifier != "" && subtle.ConstantTimeCompare([]byte(challenge), []byte(want)) == 1
	})
	if errors.Is(err, store.ErrBadGrant) {
		w.o.Logger.Warn("cli token refused")
		reply(400, map[string]string{"error": err.Error()})
		return
	}
	if err != nil {
		w.o.Logger.Error("cli token", "err", err)
		reply(500, map[string]string{"error": "internal error"})
		return
	}
	w.o.Logger.Info("cli key created", "account", k.AccountID, "key", k.Prefix)
	reply(200, map[string]any{"key": token, "prefix": k.Prefix, "name": k.Name})
}

// returnAfterSignIn is the page to go to after a successful sign-in ("" = dashboard).
func (w *Web) returnAfterSignIn(rw http.ResponseWriter, r *http.Request) string {
	c, err := r.Cookie(w.nextCookie())
	if err != nil {
		return ""
	}
	w.setCookie(rw, w.nextCookie(), "", -1, w.base, true)
	b, err := base64.RawURLEncoding.DecodeString(c.Value)
	if err != nil {
		return ""
	}
	next := string(b)
	u, err := url.Parse(next)
	if err != nil || u.Path != "cli/authorize" || u.Host != "" || u.Scheme != "" {
		return ""
	}
	if _, err := parseCLIRequest(u.Query().Get); err != nil {
		return ""
	}
	return "cli/authorize?" + u.Query().Encode()
}
