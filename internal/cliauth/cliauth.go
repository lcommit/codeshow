// Package cliauth is the CLI half of "Sign in with your browser" (see internal/web/cli.go for
// the server half). It listens on 127.0.0.1:<random port>, opens the server's
// /cli/authorize page, waits for the browser to come back with a one-time code, checks the
// state, and exchanges code + PKCE verifier for a key over a direct HTTPS request.
//
// The key never passes through the browser, the screen, the clipboard or argv.
package cliauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ErrDenied means the person clicked Cancel in the browser.
var ErrDenied = errors.New("the request was cancelled in the browser")

// Options configure a sign-in.
type Options struct {
	Server  string // base URL, e.g. https://codeshow.example.com/ (a sub-path is fine)
	Name    string // computer name shown on the approval page (default: hostname)
	Open    func(u string) error
	Client  *http.Client
	Timeout time.Duration // default 5 minutes
	// Ready is called once the listener is up with a short address to show as a fallback
	// ("open this yourself"): http://127.0.0.1:<port>/go/<random>, which redirects to the full
	// authorize URL. The full one is too long to fit on one terminal line, and a cut-off URL
	// cannot be copied.
	Ready func(shortURL string)
	// AuthorizePath and TokenPath are the server's endpoints relative to Server (defaults
	// "cli/authorize" and "cli/token"; `codeshow discord login` uses "discord/signin" and
	// "discord/token").
	AuthorizePath, TokenPath string
}

// Result is a successful sign-in.
type Result struct {
	Key    string
	Prefix string
	Name   string
	// Discord sign-in only: the Discord user and the token's expiry (RFC 3339).
	UserID, User, Expires string
}

func random(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// Challenge is the PKCE S256 challenge for a verifier.
func Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// OpenBrowser opens u in the default browser ($CODESHOW_BROWSER, a command that gets the URL
// as its only argument, overrides; tests use it).
func OpenBrowser(u string) error {
	if b := os.Getenv("CODESHOW_BROWSER"); b != "" {
		return exec.Command(b, u).Start()
	}
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", u).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", u).Start()
	default:
		return exec.Command("xdg-open", u).Start()
	}
}

type callback struct {
	code string
	err  error
}

// Login runs the loopback flow and returns the new key.
func Login(ctx context.Context, o Options) (*Result, error) {
	if o.Timeout == 0 {
		o.Timeout = 5 * time.Minute
	}
	if o.Client == nil {
		o.Client = &http.Client{Timeout: 20 * time.Second}
	}
	if o.Open == nil {
		o.Open = OpenBrowser
	}
	if o.Name == "" {
		o.Name, _ = os.Hostname()
	}
	base, err := url.Parse(o.Server)
	if err != nil || (base.Scheme != "https" && base.Scheme != "http") || base.Host == "" {
		return nil, fmt.Errorf("server %q is not an http(s) URL", o.Server)
	}
	if !strings.HasSuffix(base.Path, "/") {
		base.Path += "/"
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("cannot listen on 127.0.0.1: %w", err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	state, verifier := random(32), random(32)
	q := url.Values{"state": {state}, "port": {strconv.Itoa(port)}, "challenge": {Challenge(verifier)}, "name": {o.Name}}
	if o.AuthorizePath == "" {
		o.AuthorizePath = "cli/authorize"
	}
	if o.TokenPath == "" {
		o.TokenPath = "cli/token"
	}
	authURL := base.String() + o.AuthorizePath + "?" + q.Encode()

	done := make(chan callback, 1)
	host := "127.0.0.1:" + strconv.Itoa(port)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
		// Only the browser coming back to exactly this address (no DNS-rebinding names).
		if r.Method != http.MethodGet || r.Host != host {
			http.Error(w, "not here", http.StatusMisdirectedRequest)
			return
		}
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			// Someone else's request (another local user, a stale tab): ignore it and keep waiting.
			page(w, 400, "This sign-in does not match the one codeshow is waiting for", "Go back to your terminal and try again.")
			return
		}
		var cb callback
		switch {
		case q.Get("error") != "":
			cb.err = ErrDenied
			page(w, 200, "Cancelled", "No key was created. You can close this tab.")
		case q.Get("code") != "":
			cb.code = q.Get("code")
			page(w, 200, "Done: codeshow is signed in", "The key went straight to the codeshow command; it is not shown anywhere. You can close this tab and go back to your terminal.")
		default:
			page(w, 400, "Incomplete sign-in", "Go back to your terminal and try again.")
			return
		}
		select {
		case done <- cb:
		default:
		}
	})
	goPath := "/go/" + random(9)
	mux.HandleFunc(goPath, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Host != host {
			http.Error(w, "not here", http.StatusMisdirectedRequest)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		http.Redirect(w, r, authURL, http.StatusFound)
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	// Shutdown, not Close: the callback hands over the code before its "Done" page is on the
	// wire, and Close would cut that response (the browser saw a reset; the test, EOF).
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if srv.Shutdown(c) != nil {
			srv.Close()
		}
	}()

	if o.Ready != nil {
		o.Ready("http://" + host + goPath)
	}
	if err := o.Open(authURL); err != nil && o.Ready == nil {
		return nil, fmt.Errorf("cannot open a browser: %w", err)
	}

	var cb callback
	select {
	case <-ctx.Done():
		return nil, errors.New("timed out waiting for the browser (nothing was approved)")
	case cb = <-done:
	}
	if cb.err != nil {
		return nil, cb.err
	}
	return exchange(ctx, o.Client, base.String()+o.TokenPath, cb.code, verifier)
}

func exchange(ctx context.Context, cl *http.Client, tokenURL, code, verifier string) (*Result, error) {
	body, _ := json.Marshal(map[string]string{"code": code, "verifier": verifier})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(string(body)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := cl.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach the server to finish signing in: %w", err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var out struct {
		Key     string `json:"key"`
		Token   string `json:"token"` // the Discord sign-in's name for it
		Prefix  string `json:"prefix"`
		Name    string `json:"name"`
		Expires string `json:"expires"`
		User    struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"user"`
		Error string `json:"error"`
	}
	_ = json.Unmarshal(b, &out)
	if out.Key == "" {
		out.Key = out.Token
	}
	if res.StatusCode != 200 || out.Key == "" {
		msg := out.Error
		if msg == "" {
			msg = "HTTP " + strconv.Itoa(res.StatusCode)
		}
		return nil, fmt.Errorf("the server did not issue a key: %s", msg)
	}
	return &Result{Key: out.Key, Prefix: out.Prefix, Name: out.Name, UserID: out.User.ID, User: out.User.Name, Expires: out.Expires}, nil
}

func page(w http.ResponseWriter, status int, title, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>codeshow</title><style>body{font:16px/1.5 system-ui,sans-serif;max-width:40em;margin:4em auto;padding:0 1em}</style><h1>%s</h1><p>%s</p>`,
		html.EscapeString(title), html.EscapeString(msg))
}
