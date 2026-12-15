// Package web is codeshow's hosted-mode web UI: sign-in (GitHub OAuth, email magic links),
// the account dashboard (keys, sessions, snapshots, account deletion), the admin pages, and the
// terms and abuse pages. Server-rendered HTML forms, no JavaScript.
//
// Security model (docs/SECURITY.md):
//   - The browser session is an HttpOnly, SameSite=Lax cookie (Secure, with a __Host-/__Secure-
//     prefix, when the public URL is https). Only its sha256 is stored.
//   - Every POST needs a CSRF token: the session's own token when signed in, a double-submit
//     cookie before sign-in. POSTs from another origin (Origin / Sec-Fetch-Site) are refused too.
//   - Pages are no-store, framed by nobody, and carry a strict CSP (no scripts at all).
package web

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/ratelimit"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
)

// Options configure the web UI.
type Options struct {
	Store  *store.Store
	Server *server.Server
	Config *config.Config // Auth, EffectiveLimits, PublicURL
	// ReportOnly mounts only the terms page and the abuse-report form (a single-user server that
	// allows anonymous throwaway sessions: strangers' content needs a report path too).
	ReportOnly bool
	Logger     *slog.Logger
	Mailer     Mailer       // nil = built from Config.Auth.Email
	Client     *http.Client // for OAuth calls; nil = 15 s timeout client
	Now        func() time.Time
	ClientIPs  *ratelimit.ClientIP
}

// Web is the hosted-mode web UI handler.
type Web struct {
	o        Options
	st       *store.Store
	auth     config.Auth
	limits   config.Limits
	public   *url.URL // https://host/sub/
	base     string   // "/sub/"
	origin   string   // "https://host"
	secure   bool
	cookie   string // browser session cookie name
	csrfName string // pre-sign-in double-submit cookie name
	mux      *http.ServeMux
	pages    map[string]*template.Template
	styleCSP string

	authRL     *ratelimit.Limiter // sign-in/sign-up/report attempts per IP
	signupRL   *ratelimit.Limiter // accounts per hour, whole server
	mailRL     *ratelimit.Limiter // magic links per (address, client)
	mailAddrRL *ratelimit.Limiter // magic links per address, any client
}

// New builds the web UI. Hosted mode needs a public URL (OAuth redirects and email links are
// absolute).
func New(o Options) (*Web, error) {
	c := o.Config
	if c.PublicURL == "" {
		return nil, errors.New("hosted mode needs public_url (e.g. https://codeshow.example.com/): sign-in links and OAuth redirects are absolute")
	}
	pu, err := url.Parse(c.PublicURL)
	if err != nil || (pu.Scheme != "https" && pu.Scheme != "http") || pu.Host == "" {
		return nil, fmt.Errorf("public_url %q is not an absolute http(s) URL", c.PublicURL)
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 15 * time.Second}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Mailer == nil {
		o.Mailer = NewMailer(c.Auth.Email)
	}
	w := &Web{
		o: o, st: o.Store, auth: c.Auth, limits: c.EffectiveLimits(), public: pu,
		base: pu.Path, origin: pu.Scheme + "://" + pu.Host, secure: pu.Scheme == "https",
	}
	if w.base == "" {
		w.base = "/"
	}
	switch {
	case w.secure && w.base == "/":
		w.cookie, w.csrfName = "__Host-codeshow", "__Host-codeshow-csrf"
	case w.secure:
		w.cookie, w.csrfName = "__Secure-codeshow", "__Secure-codeshow-csrf"
	default:
		w.cookie, w.csrfName = "codeshow_session", "codeshow_csrf"
	}
	w.authRL = ratelimit.PerHour(w.limits.AuthPerHour)
	w.signupRL = ratelimit.PerHour(w.limits.SignupsPerHour)
	w.mailRL = ratelimit.PerHour(5)
	w.mailAddrRL = ratelimit.PerHour(20)
	sum := sha256.Sum256([]byte(styleCSS))
	w.styleCSP = "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
	if err := w.parseTemplates(); err != nil {
		return nil, err
	}
	w.routes()
	return w, nil
}

// Paths are the server mux patterns the web UI owns.
func (w *Web) Paths() []string {
	if w.o.ReportOnly {
		return []string{"/terms", "/abuse"}
	}
	return []string{"/home", "/signin", "/signout", "/auth/", "/dashboard", "/dashboard/", "/admin", "/admin/", "/terms", "/abuse", "/cli/"}
}

// Site is the viewer's site.json: links relative to the viewer page.
func (w *Web) Site() map[string]string {
	if w.o.ReportOnly {
		return map[string]string{"report": "abuse", "terms": "terms"}
	}
	return map[string]string{"home": "home", "report": "abuse", "terms": "terms", "cli_login": "cli/authorize"}
}

func (w *Web) routes() {
	m := http.NewServeMux()
	m.HandleFunc("GET /home", w.home)
	m.HandleFunc("GET /terms", w.terms)
	m.HandleFunc("GET /abuse", w.abuseForm)
	m.HandleFunc("POST /abuse", w.abuseSubmit)
	m.HandleFunc("GET /signin", w.signin)
	m.HandleFunc("POST /signout", w.signout)
	m.HandleFunc("GET /auth/github", w.githubStart)
	m.HandleFunc("GET /auth/github/callback", w.githubCallback)
	m.HandleFunc("POST /auth/email", w.emailStart)
	m.HandleFunc("GET /auth/email/sent", w.emailSent)
	m.HandleFunc("GET /auth/email/verify", w.emailVerifyForm)
	m.HandleFunc("POST /auth/email/verify", w.emailVerify)

	m.HandleFunc("GET /cli/authorize", w.cliAuthorizeForm)
	m.HandleFunc("POST /cli/authorize", w.user(w.cliAuthorize))
	m.HandleFunc("POST /cli/token", w.cliToken)

	m.HandleFunc("GET /dashboard", w.user(w.dashboard))
	m.HandleFunc("POST /dashboard/keys", w.user(w.keyCreate))
	m.HandleFunc("POST /dashboard/keys/{id}/revoke", w.user(w.keyRevoke))
	m.HandleFunc("POST /dashboard/keys/{id}/rotate", w.user(w.keyRotate))
	m.HandleFunc("POST /dashboard/sessions/{id}/end", w.user(w.sessionEnd))
	m.HandleFunc("POST /dashboard/sessions/{id}/delete", w.user(w.sessionDelete))
	m.HandleFunc("GET /dashboard/delete-account", w.user(w.accountDeleteForm))
	m.HandleFunc("POST /dashboard/delete-account", w.user(w.accountDelete))

	m.HandleFunc("GET /admin", w.admin(w.adminPage))
	m.HandleFunc("POST /admin/users/{id}/suspend", w.admin(w.adminSuspend(true)))
	m.HandleFunc("POST /admin/users/{id}/unsuspend", w.admin(w.adminSuspend(false)))
	m.HandleFunc("POST /admin/users/{id}/role", w.admin(w.adminRole))
	m.HandleFunc("POST /admin/users/{id}/quota", w.admin(w.adminQuota))
	m.HandleFunc("POST /admin/takedown", w.admin(w.adminTakedown))
	m.HandleFunc("POST /admin/throwaway/{id}/end", w.admin(w.adminThrowawayEnd))
	m.HandleFunc("POST /admin/restore", w.admin(w.adminRestore))
	m.HandleFunc("POST /admin/reports/{id}/resolve", w.admin(w.adminResolve))
	m.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) { w.fail(rw, r, 404, "Not found") })
	w.mux = m
}

// ServeHTTP serves the web UI with its security headers.
func (w *Web) ServeHTTP(rw http.ResponseWriter, r *http.Request) {
	h := rw.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src "+w.styleCSP+"; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	if w.secure {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(rw, r.Body, 64<<10)
		if !w.sameOrigin(r) {
			w.fail(rw, r, 403, "This form was submitted from another site, so it was refused.")
			return
		}
	}
	w.mux.ServeHTTP(rw, r)
}

// sameOrigin refuses cross-site form posts (defence in depth on top of CSRF tokens).
func (w *Web) sameOrigin(r *http.Request) bool {
	if sfs := r.Header.Get("Sec-Fetch-Site"); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	// Browsers send "Origin: null" for same-site posts from no-referrer pages, so "null" is
	// accepted only when the browser also vouches that the request is same-origin.
	if o := r.Header.Get("Origin"); o != "" && !strings.EqualFold(o, w.origin) {
		if o != "null" || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
			return false
		}
	}
	return true
}

func (w *Web) ip(r *http.Request) string {
	if w.o.ClientIPs != nil {
		return w.o.ClientIPs.Of(r)
	}
	return w.o.Server.ClientIP(r)
}

// u builds an absolute path under the public base ("dashboard" → "/sub/dashboard").
func (w *Web) u(p string) string { return w.base + strings.TrimPrefix(p, "/") }

// abs builds an absolute URL under the public URL.
func (w *Web) abs(p string) string { return w.public.String() + strings.TrimPrefix(p, "/") }

func (w *Web) redirect(rw http.ResponseWriter, r *http.Request, p string) {
	http.Redirect(rw, r, w.u(p), http.StatusSeeOther)
}

// ---- browser session ---------------------------------------------------------------------------

type ctxKey int

const (
	ctxUser ctxKey = iota
	ctxWS
)

func (w *Web) current(r *http.Request) (*store.AccountInfo, *store.WebSession) {
	c, err := r.Cookie(w.cookie)
	if err != nil {
		return nil, nil
	}
	ws, err := w.st.WebSessionFor(r.Context(), c.Value)
	if err != nil {
		return nil, nil
	}
	a, err := w.st.GetAccount(r.Context(), ws.AccountID)
	if err != nil || a.Suspended {
		return nil, nil
	}
	return a, ws
}

func (w *Web) setCookie(rw http.ResponseWriter, name, value string, maxAge int, path string, lax bool) {
	ss := http.SameSiteStrictMode
	if lax {
		ss = http.SameSiteLaxMode
	}
	if strings.HasPrefix(name, "__Host-") {
		path = "/"
	}
	http.SetCookie(rw, &http.Cookie{Name: name, Value: value, Path: path, MaxAge: maxAge, HttpOnly: true, Secure: w.secure, SameSite: ss})
}

// signIn starts a browser session for the account (a fresh token every time: no fixation).
func (w *Web) signIn(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo) {
	if c, err := r.Cookie(w.cookie); err == nil {
		_ = w.st.DeleteWebSession(r.Context(), c.Value)
	}
	token, _, err := w.st.CreateWebSession(r.Context(), a.ID, w.auth.SessionTTL.Duration)
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	// Lax: the cookie must survive the top-level redirect back from GitHub.
	w.setCookie(rw, w.cookie, token, int(w.auth.SessionTTL.Duration.Seconds()), w.base, true)
	w.o.Logger.Info("signed in", "account", a.ID)
	if next := w.returnAfterSignIn(rw, r); next != "" {
		w.redirect(rw, r, next) // back to "create a key for codeshow on <host>"
		return
	}
	w.redirect(rw, r, "dashboard")
}

func (w *Web) signout(rw http.ResponseWriter, r *http.Request) {
	a, ws := w.current(r)
	if a != nil && !ws.CheckCSRF(r.PostFormValue("csrf")) {
		w.fail(rw, r, 403, "The form expired. Go back, reload and try again.")
		return
	}
	if c, err := r.Cookie(w.cookie); err == nil {
		_ = w.st.DeleteWebSession(r.Context(), c.Value)
	}
	w.setCookie(rw, w.cookie, "", -1, w.base, true)
	w.redirect(rw, r, "home")
}

// user wraps handlers that need a signed-in account; POSTs also need the session's CSRF token.
func (w *Web) user(next func(http.ResponseWriter, *http.Request, *store.AccountInfo, *store.WebSession)) http.HandlerFunc {
	return func(rw http.ResponseWriter, r *http.Request) {
		a, ws := w.current(r)
		if a == nil {
			if r.Method == http.MethodGet {
				w.redirect(rw, r, "signin")
				return
			}
			w.fail(rw, r, 401, "You are signed out. Sign in and try again.")
			return
		}
		if r.Method == http.MethodPost && !ws.CheckCSRF(r.PostFormValue("csrf")) {
			w.fail(rw, r, 403, "The form expired. Go back, reload and try again.")
			return
		}
		next(rw, r, a, ws)
	}
}

// admin wraps handlers for admins only (others get 404: the admin pages are not advertised).
func (w *Web) admin(next func(http.ResponseWriter, *http.Request, *store.AccountInfo, *store.WebSession)) http.HandlerFunc {
	return w.user(func(rw http.ResponseWriter, r *http.Request, a *store.AccountInfo, ws *store.WebSession) {
		if a.Role != "admin" {
			w.fail(rw, r, 404, "Not found")
			return
		}
		next(rw, r, a, ws)
	})
}

// anonCSRF returns the pre-sign-in double-submit token, setting its cookie if needed.
func (w *Web) anonCSRF(rw http.ResponseWriter, r *http.Request) string {
	if c, err := r.Cookie(w.csrfName); err == nil && len(c.Value) >= 20 {
		return c.Value
	}
	t := store.RandomID(20)
	w.setCookie(rw, w.csrfName, t, 3600*12, w.base, false)
	return t
}

func (w *Web) checkAnonCSRF(r *http.Request) bool {
	c, err := r.Cookie(w.csrfName)
	if err != nil || len(c.Value) < 20 {
		return false
	}
	ws := store.WebSession{CSRF: c.Value}
	return ws.CheckCSRF(r.PostFormValue("csrf"))
}

// ---- rendering -----------------------------------------------------------------------------------

// page is what every template gets.
type page struct {
	Title  string
	User   *store.AccountInfo
	CSRF   string
	Flash  string
	Error  string
	Base   string
	Server string // public URL without the trailing slash (for plugin config snippets)
	Data   any
	Lite   bool // ReportOnly: no sign-in or dashboard links
}

// flashes are fixed messages selected by ?m=<code> (never reflected text).
var flashes = map[string]string{
	"key-revoked":     "Key revoked. Anything using it stops working now.",
	"session-ended":   "Session ended; its frozen snapshot is listed below.",
	"session-deleted": "Session and its snapshots deleted.",
	"signed-out":      "Signed out.",
	"deleted":         "Your account and everything in it was deleted.",
	"report-thanks":   "Thanks — the operator will look at your report.",
	"done":            "Done.",
}

var errorsByCode = map[string]string{
	"closed":     "New accounts are not open on this server. Ask the operator for an account.",
	"suspended":  "This account is suspended. Contact the operator.",
	"github":     "GitHub sign-in did not complete. Try again.",
	"state":      "The sign-in attempt expired or came from another browser. Try again.",
	"rate":       "Too many attempts from your network. Try again later.",
	"email":      "That does not look like an email address.",
	"link":       "That sign-in link is invalid, already used or expired. Request a new one.",
	"signup-cap": "Too many new accounts right now. Try again in an hour.",
}

func (w *Web) render(rw http.ResponseWriter, r *http.Request, status int, name string, p page) {
	t := w.pages[name]
	if t == nil {
		w.internal(rw, r, fmt.Errorf("no template %q", name))
		return
	}
	p.Lite = w.o.ReportOnly
	if p.User == nil && !p.Lite {
		p.User, _ = w.current(r)
	}
	if p.CSRF == "" {
		if _, ws := w.current(r); ws != nil {
			p.CSRF = ws.CSRF
		}
	}
	if p.Flash == "" {
		p.Flash = flashes[r.URL.Query().Get("m")]
	}
	if p.Error == "" {
		p.Error = errorsByCode[r.URL.Query().Get("e")]
	}
	p.Base = w.base
	p.Server = strings.TrimSuffix(w.public.String(), "/")
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	if err := t.ExecuteTemplate(rw, "layout", p); err != nil {
		w.o.Logger.Error("template", "page", name, "err", err)
	}
}

func (w *Web) fail(rw http.ResponseWriter, r *http.Request, status int, msg string) {
	w.render(rw, r, status, "error", page{Title: http.StatusText(status), Error: msg})
}

func (w *Web) internal(rw http.ResponseWriter, r *http.Request, err error) {
	w.o.Logger.Error("web", "path", r.URL.Path, "err", err)
	w.fail(rw, r, 500, "Something went wrong on the server.")
}

// rateLimited applies the per-IP auth limiter; it renders the error itself when refused.
func (w *Web) rateLimited(rw http.ResponseWriter, r *http.Request) bool {
	if ok, _ := w.authRL.Allow("auth:" + w.ip(r)); !ok {
		w.o.Logger.Warn("auth rate limit", "path", r.URL.Path)
		rw.Header().Set("Retry-After", "600")
		w.fail(rw, r, 429, errorsByCode["rate"])
		return true
	}
	return false
}

// ---- public pages ---------------------------------------------------------------------------------

func (w *Web) home(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, 200, "home", page{Title: "codeshow", Data: map[string]any{
		"GitHub": w.auth.GitHub.Enabled(), "Email": w.auth.Email.Enabled(), "Signup": w.auth.SignupOpen(),
	}})
}

func (w *Web) terms(rw http.ResponseWriter, r *http.Request) {
	w.render(rw, r, 200, "terms", page{Title: "Terms and acceptable use"})
}

func (w *Web) abuseForm(rw http.ResponseWriter, r *http.Request) {
	target := ""
	if s := r.URL.Query().Get("s"); s != "" {
		target = w.abs("#s=" + s)
	} else if l := r.URL.Query().Get("live"); l != "" {
		target = w.abs("#live=" + l)
	}
	w.render(rw, r, 200, "abuse", page{Title: "Report abuse", CSRF: w.anonCSRF(rw, r), Data: map[string]string{"Target": target}})
}

var reportReasons = map[string]bool{"secrets": true, "malware": true, "illegal": true, "copyright": true, "harassment": true, "other": true}

func (w *Web) abuseSubmit(rw http.ResponseWriter, r *http.Request) {
	if !w.checkAnonCSRF(r) {
		w.fail(rw, r, 403, "The form expired. Go back, reload and try again.")
		return
	}
	if w.rateLimited(rw, r) {
		return
	}
	trim := func(s string, n int) string {
		s = strings.TrimSpace(s)
		if len(s) > n {
			s = s[:n]
		}
		return s
	}
	target := trim(r.PostFormValue("target"), 300)
	reason := r.PostFormValue("reason")
	if target == "" || !reportReasons[reason] {
		w.fail(rw, r, 400, "Please give the link and pick a reason.")
		return
	}
	id, err := w.st.AddReport(r.Context(), store.Report{Target: target, Reason: reason,
		Details: trim(r.PostFormValue("details"), 4000), Contact: trim(r.PostFormValue("contact"), 200)})
	if err != nil {
		w.internal(rw, r, err)
		return
	}
	w.o.Logger.Warn("abuse report", "id", id, "reason", reason)
	w.redirect(rw, r, "abuse?m=report-thanks")
}

// ---- helpers for handlers ---------------------------------------------------------------------------

func bg() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 30*time.Second)
}
