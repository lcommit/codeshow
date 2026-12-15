package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/store"
)

func (w *Web) signin(rw http.ResponseWriter, r *http.Request) {
	if a, _ := w.current(r); a != nil {
		w.redirect(rw, r, "dashboard")
		return
	}
	w.render(rw, r, 200, "signin", page{Title: "Sign in", CSRF: w.anonCSRF(rw, r), Data: map[string]any{
		"GitHub": w.auth.GitHub.Enabled(), "Email": w.auth.Email.Enabled(), "Signup": w.auth.SignupOpen(),
	}})
}

// findOrCreate returns the account for an identity, creating it when signup is open.
// errCode is a key of errorsByCode when the account cannot be used.
func (w *Web) findOrCreate(r *http.Request, find func() (*store.AccountInfo, error), n store.NewAccount, identity string) (*store.AccountInfo, string, error) {
	ctx := r.Context()
	a, err := find()
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		if !w.auth.SignupOpen() {
			return nil, "closed", nil
		}
		if ok, _ := w.signupRL.Allow("signup"); !ok {
			return nil, "signup-cap", nil
		}
		if w.isConfiguredAdmin(identity) {
			n.Role = "admin"
		}
		a, err = w.st.CreateAccount(ctx, n)
		if err != nil {
			return nil, "", err
		}
		w.o.Logger.Info("account created", "account", a.ID, "via", strings.SplitN(identity, ":", 2)[0])
	default:
		return nil, "", err
	}
	if a.Suspended {
		return nil, "suspended", nil
	}
	if a.Role != "admin" && w.isConfiguredAdmin(identity) {
		if err := w.st.SetRole(ctx, a.ID, "admin"); err == nil {
			a.Role = "admin"
		}
	}
	return a, "", nil
}

func (w *Web) isConfiguredAdmin(identity string) bool {
	for _, x := range w.auth.Admins {
		if strings.EqualFold(strings.TrimSpace(x), identity) {
			return true
		}
	}
	return false
}

// ---- GitHub OAuth -----------------------------------------------------------------------------------
//
// The state is random, stored (hashed) for 10 minutes, single use, and bound to this browser by
// a cookie, so a callback URL started by someone else (login CSRF) or replayed is refused.

// oauthCookie is the cookie binding an OAuth round trip to this browser. Over https it is always a
// __Host- cookie (Path=/, no Domain), so a sibling subdomain cannot plant a state of its own
// (login CSRF by cookie tossing), even when the server lives under a sub-path.
func (w *Web) oauthCookie() (name, path string) {
	if w.secure {
		return "__Host-codeshow-oauth", "/"
	}
	return w.cookie + "-oauth", w.u("auth/github")
}

func (w *Web) githubStart(rw http.ResponseWriter, r *http.Request) {
	if !w.auth.GitHub.Enabled() {
		w.fail(rw, r, 404, "GitHub sign-in is not configured on this server.")
		return
	}
	if w.rateLimited(rw, r) {
		return
	}
	state, err := w.st.CreateOAuthState(r.Context(), 10*time.Minute)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	name, cpath := w.oauthCookie()
	http.SetCookie(rw, &http.Cookie{Name: name, Value: state, Path: cpath, MaxAge: 600, HttpOnly: true, Secure: w.secure, SameSite: http.SameSiteLaxMode})
	q := url.Values{
		"client_id":    {w.auth.GitHub.ClientID},
		"redirect_uri": {w.abs("auth/github/callback")},
		"scope":        {"read:user"},
		"state":        {state},
		"allow_signup": {"true"},
	}
	http.Redirect(rw, r, w.auth.GitHub.AuthorizeURL+"?"+q.Encode(), http.StatusFound)
}

type githubUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
	Name  string `json:"name"`
}

func (w *Web) githubCallback(rw http.ResponseWriter, r *http.Request) {
	if !w.auth.GitHub.Enabled() {
		w.fail(rw, r, 404, "GitHub sign-in is not configured on this server.")
		return
	}
	name, cpath := w.oauthCookie()
	c, cerr := r.Cookie(name)
	http.SetCookie(rw, &http.Cookie{Name: name, Value: "", Path: cpath, MaxAge: -1, HttpOnly: true, Secure: w.secure, SameSite: http.SameSiteLaxMode})
	q := r.URL.Query()
	state := q.Get("state")
	ws := store.WebSession{}
	if cerr == nil {
		ws.CSRF = c.Value
	}
	// Both checks always run (the stored state is consumed even if the cookie is wrong).
	stored := w.st.ConsumeOAuthState(r.Context(), state)
	if cerr != nil || !ws.CheckCSRF(state) || !stored {
		w.redirect(rw, r, "signin?e=state")
		return
	}
	if q.Get("error") != "" || q.Get("code") == "" {
		w.redirect(rw, r, "signin?e=github")
		return
	}
	u, err := w.githubExchange(r, q.Get("code"))
	if err != nil {
		w.o.Logger.Warn("github sign-in failed", "err", err)
		w.redirect(rw, r, "signin?e=github")
		return
	}
	a, code, err := w.findOrCreate(r, func() (*store.AccountInfo, error) { return w.st.AccountByGitHub(r.Context(), u.ID) },
		store.NewAccount{Name: u.Login, GitHubID: u.ID, GitHubLogin: u.Login}, fmt.Sprintf("github-id:%d", u.ID))
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	if code != "" {
		w.redirect(rw, r, "signin?e="+code)
		return
	}
	if a.GitHubLogin != u.Login {
		_ = w.st.UpdateGitHubLogin(r.Context(), a.ID, u.Login)
	}
	w.signIn(rw, r, a)
}

// githubExchange trades the code for a token and reads the user. The token is used once and
// never stored.
func (w *Web) githubExchange(r *http.Request, code string) (*githubUser, error) {
	g := w.auth.GitHub
	form := url.Values{"client_id": {g.ClientID}, "client_secret": {g.ClientSecret}, "code": {code}, "redirect_uri": {w.abs("auth/github/callback")}}
	req, _ := http.NewRequestWithContext(r.Context(), "POST", g.TokenURL, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	res, err := w.o.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error"`
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&tok)
	res.Body.Close()
	if err != nil || res.StatusCode != 200 || tok.AccessToken == "" {
		return nil, fmt.Errorf("token exchange: HTTP %d %s", res.StatusCode, tok.Error)
	}
	req, _ = http.NewRequestWithContext(r.Context(), "GET", strings.TrimSuffix(g.APIURL, "/")+"/user", nil)
	req.Header.Set("Authorization", "Bearer "+tok.AccessToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	res, err = w.o.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("user request: %w", err)
	}
	defer res.Body.Close()
	var u githubUser
	if err := json.NewDecoder(io.LimitReader(res.Body, 256<<10)).Decode(&u); err != nil || res.StatusCode != 200 || u.ID == 0 || u.Login == "" {
		return nil, fmt.Errorf("user: HTTP %d", res.StatusCode)
	}
	return &u, nil
}

// ---- email magic links ------------------------------------------------------------------------------
//
// POST an address → a single-use link valid for link_ttl (15 min). The answer is the same
// whether or not the address has an account (no account enumeration). Opening the link shows a
// confirmation button; only that POST uses the token, so mail scanners that prefetch links do
// not burn it.

func (w *Web) emailStart(rw http.ResponseWriter, r *http.Request) {
	if !w.auth.Email.Enabled() {
		w.fail(rw, r, 404, "Email sign-in is not configured on this server.")
		return
	}
	if !w.checkAnonCSRF(r) {
		w.fail(rw, r, 403, "The form expired. Go back, reload and try again.")
		return
	}
	if w.rateLimited(rw, r) {
		return
	}
	raw := strings.TrimSpace(r.PostFormValue("email"))
	addr, err := mail.ParseAddress(raw)
	if err != nil || len(raw) > 254 || addr.Address != raw || strings.ContainsAny(raw, "\r\n") {
		w.redirect(rw, r, "signin?e=email")
		return
	}
	email := store.NormalizeEmail(addr.Address)
	ctx := r.Context()
	a, aerr := w.st.AccountByEmail(ctx, email)
	send := (aerr == nil && !a.Suspended) || (errors.Is(aerr, store.ErrNotFound) && w.auth.SignupOpen())
	// Per (address, client) so a stranger cannot use up someone else's allowance, plus a looser
	// per-address cap so one address cannot be mail-bombed from many clients.
	if ok, _ := w.mailRL.Allow("mail:" + email + "|" + w.ip(r)); !ok {
		send = false
	} else if ok, _ := w.mailAddrRL.Allow("mail:" + email); !ok {
		send = false
	}
	if send {
		token, err := w.st.CreateLoginToken(ctx, email, 0, w.auth.Email.LinkTTL.Duration)
		if err != nil {
			w.internal(rw, r, err)
			return
		}
		link := w.abs("auth/email/verify?token=" + token)
		body := fmt.Sprintf("Sign in to codeshow at %s:\r\n\r\n%s\r\n\r\nThis link works once and expires in %s.\r\nIf you did not ask for it, ignore this email.\r\n",
			w.public.Host, link, w.auth.Email.LinkTTL.Duration)
		mctx, cancel := bg()
		go func() {
			defer cancel()
			if err := w.o.Mailer.Send(mctx, email, "Your codeshow sign-in link", body); err != nil {
				w.o.Logger.Error("sending sign-in mail failed", "err", err)
			}
		}()
	}
	w.redirect(rw, r, "auth/email/sent")
}

func (w *Web) emailSent(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, 200, "email-sent", page{Title: "Check your email", Data: w.auth.Email.LinkTTL.Duration.String()})
}

func (w *Web) emailVerifyForm(rw http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	lt, err := w.st.PeekLoginToken(r.Context(), token)
	if err != nil {
		w.redirect(rw, r, "signin?e=link")
		return
	}
	who := lt.Email
	if lt.AccountID != 0 {
		if a, err := w.st.GetAccount(r.Context(), lt.AccountID); err == nil {
			who = a.Name
		}
	}
	w.render(rw, r, 200, "verify", page{Title: "Sign in", CSRF: w.anonCSRF(rw, r), Data: map[string]string{"Token": token, "Who": who}})
}

func (w *Web) emailVerify(rw http.ResponseWriter, r *http.Request) {
	if !w.checkAnonCSRF(r) {
		w.fail(rw, r, 403, "The form expired. Open the link from your email again.")
		return
	}
	if w.rateLimited(rw, r) {
		return
	}
	lt, err := w.st.ConsumeLoginToken(r.Context(), r.PostFormValue("token"))
	if err != nil {
		w.redirect(rw, r, "signin?e=link")
		return
	}
	var a *store.AccountInfo
	var code string
	if lt.AccountID != 0 { // an admin-issued login link for a specific account
		a, err = w.st.GetAccount(r.Context(), lt.AccountID)
		if err == nil && a.Suspended {
			code = "suspended"
		}
	} else {
		a, code, err = w.findOrCreate(r, func() (*store.AccountInfo, error) { return w.st.AccountByEmail(r.Context(), lt.Email) },
			store.NewAccount{Name: strings.SplitN(lt.Email, "@", 2)[0], Email: lt.Email}, "email:"+lt.Email)
	}
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	if code != "" {
		w.redirect(rw, r, "signin?e="+code)
		return
	}
	w.signIn(rw, r, a)
}
