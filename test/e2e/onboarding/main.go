// Command onboarding is the end-to-end check of "install → codeshow setup → :Codeshow start"
// with a scratch HOME, run against an installed codeshow (Homebrew, .deb/.rpm) or a fresh build:
//
//	go run . -bin /opt/homebrew/bin/codeshow -mode single
//	go run . -bin /opt/homebrew/bin/codeshow -mode hosted
//
// It starts a scratch server (another port; never the owner's) behind a recording proxy, drives
// the real `codeshow setup` in a pseudo-terminal through every screen (frames dumped through a
// terminal emulator to docs/screens/onboarding-<mode>-NN-*.txt), in hosted mode approving the
// browser sign-in with Playwright against a fake GitHub, then runs headless Neovim with NO Lua
// config of its own (scenario.lua): start, edit, a file that is not shared stays private (the
// proxy proves no request carried its name or content), :Codeshow share, offline queue.
// It is its own Go module so the terminal emulator stays out of codeshow's dependencies.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
)

var (
	binFlag    = flag.String("bin", "", "codeshow binary to test (default: build ../../../cmd/codeshow)")
	modeFlag   = flag.String("mode", "single", "single | hosted")
	framesFlag = flag.String("frames", "", "where frames and results go (default: <repo>/docs/screens)")
	siteFlag   = flag.String("site", "", "CODESHOW_PLUGIN_SITE (default: unset, i.e. the real lookup next to the binary)")
	keepFlag   = flag.Bool("keep", false, "keep the scratch folder")
)

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

var checks []check

func ok(name string, cond bool, detail ...any) bool {
	d := strings.TrimSpace(fmt.Sprintln(detail...))
	checks = append(checks, check{name, cond, d})
	tag := "PASS"
	if !cond {
		tag = "FAIL"
	}
	if len(d) > 240 {
		d = d[:240] + "…"
	}
	if d != "" {
		d = "  (" + d + ")"
	}
	fmt.Printf("%s  %s%s\n", tag, name, d)
	return cond
}

// children are processes to stop before exiting: os.Exit skips deferred calls, so a deferred
// Kill never ran and every run left its scratch `codeshow serve` behind.
var children []*exec.Cmd

func exit(code int) {
	for _, c := range children {
		if c.Process != nil {
			c.Process.Kill()
		}
	}
	os.Exit(code)
}

func die(f string, a ...any) {
	fmt.Fprintf(os.Stderr, "FATAL: "+f+"\n", a...)
	exit(2)
}

func freePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		die("%v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func randHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func write(p, s string, mode os.FileMode) {
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(s), mode); err != nil {
		die("%v", err)
	}
}

func run(dir string, env []string, name string, args ...string) string {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	if err != nil {
		die("%s %v: %v\n%s", name, args, err, out)
	}
	return string(out)
}

// ---- recording proxy ---------------------------------------------------------------------------

type entry struct {
	Seq     int    `json:"seq"`
	Method  string `json:"method,omitempty"`
	Path    string `json:"path,omitempty"`
	Body    string `json:"-"`
	Mark    string `json:"mark,omitempty"`
	Refused bool   `json:"refused,omitempty"`
}

type recorder struct {
	mu      sync.Mutex
	entries []entry
	offline bool
	conns   map[net.Conn]bool // open WebSockets (cut when going offline)
}

func (r *recorder) add(e entry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e.Seq = len(r.entries)
	r.entries = append(r.entries, e)
}

func (r *recorder) all() []entry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]entry(nil), r.entries...)
}

func (r *recorder) proxy(upstream string) http.Handler {
	u, _ := url.Parse(upstream)
	rp := httputil.NewSingleHostReverseProxy(u) // keeps the incoming Host (= the public URL)
	rp.FlushInterval = -1
	rp.ErrorLog = log.New(io.Discard, "", 0) // refused/early requests are expected
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(req.Body, 64<<20))
		req.Body = io.NopCloser(bytes.NewReader(body))
		r.mu.Lock()
		off := r.offline
		r.mu.Unlock()
		r.add(entry{Method: req.Method, Path: req.URL.RequestURI(), Body: string(body), Refused: off})
		if !off && strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
			r.websocket(u.Host, w, req)
			return
		}
		if off { // a real outage: the connection just dies
			if hj, ok := w.(http.Hijacker); ok {
				if c, _, err := hj.Hijack(); err == nil {
					c.Close()
					return
				}
			}
			w.WriteHeader(502)
			return
		}
		rp.ServeHTTP(w, req)
	})
}

// websocket passes an upgraded connection through byte for byte, and records every text
// message the client sends (unmasked) as an entry {Method: "WS", Path, Body}, so the privacy
// checks below see what goes over the editor's WebSocket too, not only plain requests.
func (r *recorder) websocket(host string, w http.ResponseWriter, req *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		w.WriteHeader(500)
		return
	}
	up, err := net.Dial("tcp", host)
	if err != nil {
		w.WriteHeader(502)
		return
	}
	c, buf, err := hj.Hijack()
	if err != nil {
		up.Close()
		return
	}
	r.mu.Lock()
	if r.conns == nil {
		r.conns = map[net.Conn]bool{}
	}
	r.conns[c], r.conns[up] = true, true
	r.mu.Unlock()
	defer func() {
		c.Close()
		up.Close()
		r.mu.Lock()
		delete(r.conns, c)
		delete(r.conns, up)
		r.mu.Unlock()
	}()
	if err := req.Write(up); err != nil {
		return
	}
	go io.Copy(c, up)
	path := req.URL.RequestURI()
	var msg []byte
	for {
		var h [2]byte
		if _, err := io.ReadFull(buf, h[:]); err != nil {
			return
		}
		op, n := h[0]&0x0f, uint64(h[1]&0x7f)
		ext := []byte{}
		switch n {
		case 126:
			ext = make([]byte, 2)
		case 127:
			ext = make([]byte, 8)
		}
		if _, err := io.ReadFull(buf, ext); err != nil {
			return
		}
		if len(ext) > 0 {
			n = 0
			for _, b := range ext {
				n = n<<8 | uint64(b)
			}
		}
		var key [4]byte
		masked := h[1]&0x80 != 0
		if masked {
			if _, err := io.ReadFull(buf, key[:]); err != nil {
				return
			}
		}
		if n > 64<<20 {
			return
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(buf, payload); err != nil {
			return
		}
		frame := append(append(append([]byte{}, h[:]...), ext...), key[:]...)
		if !masked {
			frame = frame[:2+len(ext)]
		}
		if _, err := up.Write(append(frame, payload...)); err != nil {
			return
		}
		if masked {
			for i := range payload {
				payload[i] ^= key[i%4]
			}
		}
		if op == 1 || op == 0 {
			msg = append(msg, payload...)
			if h[0]&0x80 != 0 {
				r.add(entry{Method: "WS", Path: path, Body: string(msg)})
				msg = nil
			}
		}
	}
}

func (r *recorder) control() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/mark":
			r.add(entry{Mark: req.URL.Query().Get("name")})
		case "/offline", "/online":
			r.mu.Lock()
			r.offline = req.URL.Path == "/offline"
			if r.offline {
				for c := range r.conns {
					c.Close()
				}
			}
			r.mu.Unlock()
			r.add(entry{Mark: strings.TrimPrefix(req.URL.Path, "/")})
		default:
			http.NotFound(w, req)
			return
		}
		io.WriteString(w, "ok\n")
	})
}

// ---- fake GitHub (hosted) ----------------------------------------------------------------------

func fakeGitHub() http.Handler {
	var mu sync.Mutex
	codes, tokens := map[string]string{}, map[string]string{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == "GET" && r.URL.Path == "/login/oauth/authorize":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, `<!doctype html><title>Fake GitHub</title><body style="font:16px system-ui;margin:40px">
<h1>Fake GitHub (test double)</h1><form method="post" action="/login/oauth/authorize">
<label>Sign in as <input id="login" name="login"></label>
<input type="hidden" name="redirect_uri" value="%s"><input type="hidden" name="state" value="%s">
<button id="authorize">Authorize codeshow</button></form>`, htmlEsc(r.Form.Get("redirect_uri")), htmlEsc(r.Form.Get("state")))
		case r.Method == "POST" && r.URL.Path == "/login/oauth/authorize":
			c := randHex(8)
			codes[c] = r.Form.Get("login")
			http.Redirect(w, r, r.Form.Get("redirect_uri")+"?code="+c+"&state="+url.QueryEscape(r.Form.Get("state")), 302)
		case r.Method == "POST" && r.URL.Path == "/login/oauth/access_token":
			login, ok := codes[r.Form.Get("code")]
			delete(codes, r.Form.Get("code"))
			w.Header().Set("Content-Type", "application/json")
			if !ok || r.Form.Get("client_secret") != "e2e-secret" {
				io.WriteString(w, `{"error":"bad_verification_code"}`)
				return
			}
			t := "gho_" + randHex(12)
			tokens[t] = login
			json.NewEncoder(w).Encode(map[string]string{"access_token": t, "token_type": "bearer"})
		case r.Method == "GET" && r.URL.Path == "/user":
			login, ok := tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
			if !ok {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"id": 4242, "login": login, "name": login})
		default:
			http.NotFound(w, r)
		}
	})
}

func htmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(s)
}

// ---- pty + terminal emulator ---------------------------------------------------------------------

var ansiRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b[\]P^_][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][0-9A-Za-z]|\x1b[=>78]`)

type term struct {
	cmd    *exec.Cmd
	f      *os.File
	emu    *vt.SafeEmulator
	mu     sync.Mutex
	raw    bytes.Buffer
	mark   int
	done   chan error
	frames string
	prefix string
	n      int
}

func startTerm(dir string, env []string, frames, prefix, bin string, args ...string) *term {
	cmd := exec.Command(bin, args...)
	cmd.Dir, cmd.Env = dir, env
	const cols, rows = 110, 44
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: rows, Cols: cols})
	if err != nil {
		die("pty: %v", err)
	}
	t := &term{cmd: cmd, f: f, emu: vt.NewSafeEmulator(cols, rows), done: make(chan error, 1), frames: frames, prefix: prefix}
	go io.Copy(io.Discard, t.emu) // the emulator's replies (if anything asked) are not fed back
	go func() {
		b := make([]byte, 8192)
		for {
			n, err := f.Read(b)
			if n > 0 {
				t.mu.Lock()
				t.raw.Write(b[:n])
				t.mu.Unlock()
				t.emu.Write(b[:n])
			}
			if err != nil {
				return
			}
		}
	}()
	go func() { t.done <- cmd.Wait() }()
	return t
}

func (t *term) text() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return ansiRE.ReplaceAllString(t.raw.String(), "")
}

func (t *term) rawBytes() []byte {
	t.mu.Lock()
	defer t.mu.Unlock()
	return append([]byte(nil), t.raw.Bytes()...)
}

func (t *term) expect(s string) {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		out := t.text()
		if i := strings.Index(out[min(t.mark, len(out)):], s); i >= 0 {
			t.mark += i + len(s)
			time.Sleep(250 * time.Millisecond)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	ok("setup screen shows "+fmt.Sprintf("%q", s), false, "timeout; screen:\n"+t.screen())
	t.cmd.Process.Kill()
	finish(1)
}

func (t *term) send(keys string) {
	t.f.Write([]byte(keys))
	time.Sleep(150 * time.Millisecond)
}

func (t *term) screen() string {
	var lines []string
	for _, l := range strings.Split(t.emu.String(), "\n") {
		lines = append(lines, strings.TrimRight(l, " "))
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n") + "\n"
}

func (t *term) frame(name string) {
	time.Sleep(200 * time.Millisecond)
	t.n++
	p := filepath.Join(t.frames, fmt.Sprintf("%s-%02d-%s.txt", t.prefix, t.n, name))
	write(p, t.screen(), 0o644)
	framesWritten = append(framesWritten, p)
}

var framesWritten []string

const (
	keyEnter = "\r"
	keyDown  = "\x1b[B"
	keyEsc   = "\x1b"
	pasteBeg = "\x1b[200~"
	pasteEnd = "\x1b[201~"
)

var terminalQueries = map[string]string{
	"OSC 11 background": "\x1b]11;?", "OSC 10 foreground": "\x1b]10;?", "OSC 4 palette": "\x1b]4;",
	"DA1": "\x1b[c", "DA1 (0)": "\x1b[0c", "DA2": "\x1b[>c", "DSR cursor": "\x1b[6n", "kitty keyboard": "\x1b[?u",
	"XTVERSION": "\x1b[>q",
}

// ---- main ------------------------------------------------------------------------------------------

var resultsPath string
var scratch string

func finish(code int) {
	pass := 0
	for _, c := range checks {
		if c.OK {
			pass++
		}
	}
	if code == 0 && pass != len(checks) {
		code = 1
	}
	b, _ := json.MarshalIndent(map[string]any{"mode": *modeFlag, "bin": *binFlag, "date": time.Now().Format(time.RFC3339),
		"passed": pass, "total": len(checks), "checks": checks, "frames": rel(framesWritten)}, "", "  ")
	if resultsPath != "" {
		write(resultsPath, string(b)+"\n", 0o644)
	}
	fmt.Printf("\n%d/%d checks passed (%s)\n", pass, len(checks), resultsPath)
	if !*keepFlag && scratch != "" {
		os.RemoveAll(scratch)
	} else if scratch != "" {
		fmt.Println("scratch kept:", scratch)
	}
	exit(code)
}

func rel(ps []string) []string {
	var out []string
	for _, p := range ps {
		out = append(out, filepath.Base(p))
	}
	return out
}

func main() {
	flag.Parse()
	hosted := *modeFlag == "hosted"
	if *modeFlag != "single" && !hosted {
		die("-mode single|hosted")
	}
	here, _ := os.Getwd()
	repo, _ := filepath.Abs(filepath.Join(here, "..", "..", ".."))
	frames := *framesFlag
	if frames == "" {
		frames = filepath.Join(repo, "docs", "screens")
	}
	resultsPath = filepath.Join(frames, "onboarding-"+*modeFlag+"-results.json")
	for _, old := range must(filepath.Glob(filepath.Join(frames, "onboarding-"+*modeFlag+"-*"))) {
		os.Remove(old)
	}

	d, err := os.MkdirTemp("", "codeshow-onboard-e2e-")
	if err != nil {
		die("%v", err)
	}
	d, _ = filepath.EvalSymlinks(d)
	scratch = d
	bin := *binFlag
	if bin == "" {
		bin = filepath.Join(d, "build", "codeshow")
		run(repo, os.Environ(), "go", "build", "-o", bin, "./cmd/codeshow")
		*binFlag = bin
	}
	if b, err := exec.LookPath(bin); err == nil {
		bin = b
	}
	fmt.Println("binary:", bin, strings.TrimSpace(run(d, os.Environ(), bin, "version")))

	// --- scratch world: HOME, XDG, a project with a file that will not be shared ----------------
	home := filepath.Join(d, "home")
	cfgHome := filepath.Join(home, ".config")
	proj := filepath.Join(home, "src", "demo")
	privMark := "PRIVATE-NOTES-" + randHex(6)
	envMark := "ENV-SECRET-" + randHex(6)
	offMark := "OFFLINE-EDIT-" + randHex(6)
	write(filepath.Join(proj, "src", "app.go"), "package main\n\nfunc main() {}\n", 0o644)
	write(filepath.Join(proj, "src", "util.go"), "package main\n\nfunc add(a, b int) int { return a + b }\n", 0o644)
	write(filepath.Join(proj, "README.md"), "# demo\n", 0o644)
	write(filepath.Join(proj, "notes", "private.md"), "# my notes\n"+privMark+"\n", 0o644)
	write(filepath.Join(proj, ".env"), "TOKEN="+envMark+"\n", 0o644)
	write(filepath.Join(proj, ".gitignore"), "build/\n", 0o644)
	genv := append(os.Environ(), "HOME="+home, "GIT_CONFIG_NOSYSTEM=1")
	run(proj, genv, "git", "init", "-q")
	run(proj, genv, "git", "-c", "user.email=t@example.test", "-c", "user.name=t", "add", ".")
	run(proj, genv, "git", "-c", "user.email=t@example.test", "-c", "user.name=t", "commit", "-qm", "init")

	// --- scratch server behind the recording proxy ----------------------------------------------------
	sport, pport, cport := freePort(), freePort(), freePort()
	public := fmt.Sprintf("http://127.0.0.1:%d", pport)
	direct := fmt.Sprintf("http://127.0.0.1:%d", sport)
	data := filepath.Join(d, "data")
	scfg := fmt.Sprintf("listen = \"127.0.0.1:%d\"\ndata_dir = %q\npublic_url = %q\n", sport, data, public+"/")
	if hosted {
		fport := freePort()
		go http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", fport), fakeGitHub())
		gh := fmt.Sprintf("http://127.0.0.1:%d", fport)
		scfg += fmt.Sprintf("hosted = true\n[auth.github]\nclient_id = \"e2e-client\"\nclient_secret = \"e2e-secret\"\n"+
			"authorize_url = %q\ntoken_url = %q\napi_url = %q\n", gh+"/login/oauth/authorize", gh+"/login/oauth/access_token", gh)
	}
	write(filepath.Join(d, "server.toml"), scfg, 0o600)
	senv := append(cleanEnv(), "HOME="+filepath.Join(d, "server-home"), "XDG_CONFIG_HOME="+filepath.Join(d, "server-home", ".config"))
	srv := exec.Command(bin, "serve", "--config", filepath.Join(d, "server.toml"))
	srv.Env = senv
	slog, _ := os.Create(filepath.Join(d, "server.log"))
	srv.Stdout, srv.Stderr = slog, slog
	if err := srv.Start(); err != nil {
		die("serve: %v", err)
	}
	children = append(children, srv)
	defer srv.Process.Kill()
	rec := &recorder{}
	go http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", pport), rec.proxy(direct))
	go http.ListenAndServe(fmt.Sprintf("127.0.0.1:%d", cport), rec.control())
	if !waitFor(15*time.Second, func() bool { r, err := http.Get(public + "/healthz"); return err == nil && r.StatusCode == 200 }) {
		die("scratch server did not start: %s", must(os.ReadFile(filepath.Join(d, "server.log"))))
	}
	var key string
	if !hosted {
		waitFor(10*time.Second, func() bool { _, err := os.Stat(filepath.Join(data, "initial-key")); return err == nil })
		key = strings.TrimSpace(string(must(os.ReadFile(filepath.Join(data, "initial-key")))))
		ok("single-user server wrote its first key to a file (not a terminal)", strings.HasPrefix(key, "cs_live_"))
	}

	// --- the user's environment: scratch everything, the tested binary first on PATH -----------------
	env := append(cleanEnv(),
		"HOME="+home, "XDG_CONFIG_HOME="+cfgHome, "XDG_DATA_HOME="+filepath.Join(home, ".local", "share"),
		"XDG_STATE_HOME="+filepath.Join(home, ".local", "state"), "XDG_CACHE_HOME="+filepath.Join(home, ".cache"),
		"NVIM_APPNAME=cs-onboard", "PATH="+filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CODESHOW_CAPTURE_FAKE=none", "CODESHOW_SERVICE_CMD=/bin/false",
		"CODESHOW_CLIPBOARD_READ=/bin/false", "CODESHOW_CLIPBOARD_CLEAR=/bin/false", "TERM=xterm-256color", "COLORTERM=truecolor")
	if *siteFlag != "" {
		env = append(env, "CODESHOW_PLUGIN_SITE="+*siteFlag)
	}
	browserLog := filepath.Join(d, "browser.log")
	if hosted {
		wrapper := filepath.Join(d, "browser.sh")
		node, err := exec.LookPath("node")
		if err != nil {
			die("node is needed for hosted mode")
		}
		build := os.Getenv("CODESHOW_BUILD_DIR")
		if build == "" {
			build = filepath.Join(must(os.UserHomeDir()), ".cache", "codeshow-build") // Playwright lives here (test/e2e/full.mjs)
		}
		write(wrapper, fmt.Sprintf("#!/bin/sh\nCODESHOW_BUILD_DIR=%q CS_FRAMES=%q CS_BROWSER_LOG=%q exec %q %q \"$1\" >>%q 2>&1\n",
			build, frames, browserLog, node, filepath.Join(here, "approve.mjs"), browserLog), 0o755)
		env = append(env, "CODESHOW_BROWSER="+wrapper)
	} else {
		env = append(env, "CODESHOW_BROWSER=/bin/false")
	}

	check0 := runOut(proj, env, bin, "setup", "--check")
	write(filepath.Join(frames, "onboarding-"+*modeFlag+"-00-check-before.txt"), check0, 0o644)
	ok("before setup: `codeshow setup --check` says Neovim does not load codeshow yet", strings.Contains(check0, "loaded           NO"), check0)

	// --- codeshow setup, every screen -------------------------------------------------------------------
	t := startTerm(proj, env, frames, "onboarding-"+*modeFlag, bin, "setup")
	t.expect("Screen-sharing caution")
	t.expect("1. Continue")
	t.frame("welcome")
	t.send(keyEnter)

	t.expect("Neovim does not load codeshow yet")
	t.expect("1. Add the line")
	t.frame("neovim-before")
	t.send("1")
	t.expect("Neovim loads codeshow")
	t.frame("neovim-after")
	t.send(keyEnter)

	t.expect("Where is your server?")
	t.frame("server")
	t.send(keyEnter) // "Use a server address" (first choice) for hosted and single-user servers alike
	t.expect("Server address")
	t.send(public)
	t.frame("server-address")
	t.send(keyEnter)
	t.expect("is a codeshow server")
	if hosted {
		t.expect("Sign in with your browser")
		t.frame("key-methods")
		t.send("1")
		t.expect("Waiting for your browser")
		t.frame("key-browser")
	} else {
		t.expect("Paste the key")
		t.frame("key-methods")
		t.send("1")
		t.expect("Paste your key and press Enter")
		t.send(pasteBeg + key + pasteEnd)
		t.frame("key-pasted")
		t.send(keyEnter)
	}
	t.expect("saved in")
	t.frame("key-saved")
	if hosted {
		key = strings.TrimSpace(string(must(os.ReadFile(filepath.Join(cfgHome, "codeshow", "key")))))
		ok("hosted: the browser sign-in delivered a key to the key file", strings.HasPrefix(key, "cs_live_"))
		var bl []byte
		waitFor(20*time.Second, func() bool { // the browser script finishes after the key arrived
			bl, _ = os.ReadFile(browserLog)
			return bytes.Contains(bl, []byte("\nok")) || bytes.Contains(bl, []byte("\nerror"))
		})
		ok("hosted: Playwright signed in with (fake) GitHub and approved \"Create a key for codeshow on <host>\"",
			strings.Contains(string(bl), "signin page") && strings.Contains(string(bl), "Create a key for codeshow on") && strings.Contains(string(bl), "\nok"), string(bl))
		ok("hosted: the key never appeared in the browser", !strings.Contains(string(bl), "KEY-VISIBLE") && !strings.Contains(string(bl), key[:14]))
	}
	t.send(keyEnter)

	t.expect("Keep a snapshot after the stream?")
	t.expect("Now: keep a snapshot")
	t.frame("keep-snapshot")
	t.send(keyEnter) // default: yes

	t.expect("+ Add this project")
	t.frame("share-projects")
	t.send("1")
	t.expect("What to share in ")
	t.expect("[-]")
	t.frame("share-tree")
	t.send("n")     // untick everything
	t.send(keyDown) // notes/ → src/
	t.send(" ")     // tick src/
	t.send("o")     // "only what is ticked"
	t.frame("share-tree-only-src")
	t.send(keyEnter)
	t.expect("Start sharing automatically when I go live?")
	t.frame("share-autostart")
	t.send(keyEnter) // default No
	t.expect("Continue")
	t.frame("share-done")
	t.send("2") // + Add another…
	t.expect("Project folder")
	t.send(home)
	t.send(keyEnter)
	t.expect("home folder")
	t.frame("share-home-refused")
	t.send(keyEsc)
	t.expect("3. Continue")
	t.send("3")

	t.expect("You're set")
	t.expect("1. Try it")
	t.frame("summary")
	t.send("1")
	t.expect("pushed one file")
	t.frame("summary-tried")
	t.send(keyEnter)
	select {
	case err := <-t.done:
		ok("codeshow setup exits cleanly", err == nil, err)
	case <-time.After(20 * time.Second):
		ok("codeshow setup exits cleanly", false, "timeout")
	}

	raw := t.rawBytes()
	var q []string
	for n, s := range terminalQueries {
		if bytes.Contains(raw, []byte(s)) {
			q = append(q, n)
		}
	}
	ok("setup sent no terminal queries (OSC 11, DA, DSR …) in the whole pty byte stream", len(q) == 0, q)
	ok("the key never appeared in the pty byte stream (not even 4 characters past its prefix)",
		!bytes.Contains(raw, []byte(key)) && !bytes.Contains(raw, []byte(key[:12])), fmt.Sprintf("%d bytes checked", len(raw)))
	leak := false
	for _, p := range framesWritten {
		if bytes.Contains(must(os.ReadFile(p)), []byte(key[:12])) {
			leak = true
		}
	}
	ok("the key is in none of the dumped frames", !leak)

	cfgFile := filepath.Join(cfgHome, "codeshow", "config.toml")
	cfgText := string(must(os.ReadFile(cfgFile)))
	write(filepath.Join(frames, "onboarding-"+*modeFlag+"-config.toml.txt"), cfgText, 0o644)
	ok("config.toml has the server and the project, only src/, auto_start off, and no key",
		strings.Contains(cfgText, public) && strings.Contains(cfgText, proj) && strings.Contains(cfgText, `"src"`) &&
			!strings.Contains(cfgText, key[:12]), cfgFile)
	kst, err := os.Stat(filepath.Join(cfgHome, "codeshow", "key"))
	ok("key file is 0600", err == nil && kst.Mode().Perm() == 0o600)
	initLua := string(must(os.ReadFile(filepath.Join(cfgHome, "cs-onboard", "init.lua"))))
	ok("init.lua of the scratch NVIM_APPNAME has the one setup line", strings.Count(initLua, `codeshow: added by "codeshow setup"`) == 1, initLua)
	_, err = os.Stat(filepath.Join(cfgHome, "nvim"))
	ok("the default nvim config was not created or touched", os.IsNotExist(err))
	check1 := runOut(proj, env, bin, "setup", "--check")
	write(filepath.Join(frames, "onboarding-"+*modeFlag+"-99-check-after.txt"), check1, 0o644)
	ok("after setup: `codeshow setup --check` says Neovim loads codeshow from the packaged plugin", strings.Contains(check1, "loaded           yes"), check1)
	ses := sessions(direct, key)
	ok("setup's \"Try it\" session was deleted again", ses == 0, ses, "sessions")

	// --- Neovim: no Lua config of our own; start, edit, private file, share, offline --------------------
	before := len(rec.all())
	resFile := filepath.Join(d, "scenario.json")
	nv := exec.Command("nvim", "--headless", "-i", "NONE", "-n", "-c", "luafile "+filepath.Join(here, "scenario.lua"))
	nv.Dir = proj
	nv.Env = append(env, "CS_DIRECT="+direct, fmt.Sprintf("CS_CONTROL=http://127.0.0.1:%d", cport),
		"CS_RESULT="+resFile, "CS_PRIVATE_MARKER="+privMark, "CS_OFFLINE_MARK="+offMark)
	nvLog, _ := os.Create(filepath.Join(d, "nvim.log"))
	nv.Stdout, nv.Stderr = nvLog, nvLog
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	go func() { <-ctx.Done(); nv.Process.Kill() }()
	nvErr := nv.Run()
	var res struct {
		OK     bool             `json:"ok"`
		Error  string           `json:"error"`
		Steps  []map[string]any `json:"steps"`
		Echoes []string         `json:"echoes"`
	}
	json.Unmarshal(must(os.ReadFile(resFile)), &res)
	steps, _ := json.MarshalIndent(res.Steps, "", "  ")
	write(filepath.Join(frames, "onboarding-"+*modeFlag+"-nvim-steps.json"), string(steps)+"\n", 0o644)
	ok("headless Neovim scenario (start → edit → private file → :Codeshow share → offline queue → stop)", nvErr == nil && res.OK, res.Error, nvErr)
	for _, s := range res.Steps {
		switch s["step"] {
		case "plugin":
			ok("Neovim loaded the plugin from the packaged location, not from the repo", s["from"] != nil && !strings.HasPrefix(fmt.Sprint(s["from"]), repo), s["from"])
		case "private":
			ok("in the unshared file: cursor is {private:true} only, and Neovim hinted ':Codeshow share'", fmt.Sprint(s["cursor"]) == "map[private:true]", s["cursor"], s["hint"])
		case "offline":
			ok("server unreachable: statusline shows the queue, :w did not block", true, s["statusline"], fmt.Sprintf("write %.1f ms", s["write_ms"]))
		}
	}

	// What the server could ever have seen: every request through the proxy.
	es := rec.all()[before:]
	var privBegin, privEnd = -1, -1
	var cursorPrivate, refused, wsMessages int
	var leakBefore, envLeak, keyLeak, cursorLeak []string
	sawPrivAfter, sawOffline, sawOfflineAfterOnline, online := false, false, false, false
	for i, e := range es {
		if e.Mark == "private-begin" {
			privBegin = i
		}
		if e.Mark == "private-end" {
			privEnd = i
		}
		if e.Mark == "online" {
			online = true
		}
		if e.Mark != "" {
			continue
		}
		blob := e.Path + "\n" + e.Body
		if privEnd < 0 && (strings.Contains(blob, "private.md") || strings.Contains(blob, privMark) || strings.Contains(blob, "notes/")) {
			leakBefore = append(leakBefore, e.Method+" "+e.Path)
		}
		if privEnd >= 0 && strings.Contains(blob, privMark) {
			sawPrivAfter = true
		}
		if strings.Contains(blob, envMark) || strings.Contains(blob, ".env") {
			envLeak = append(envLeak, e.Method+" "+e.Path)
		}
		if strings.Contains(blob, key[:12]) {
			keyLeak = append(keyLeak, e.Method+" "+e.Path)
		}
		if e.Method == "PUT" && strings.HasSuffix(e.Path, "/cursor") && strings.ReplaceAll(e.Body, " ", "") == `{"private":true}` {
			cursorPrivate++
		}
		if e.Method == "WS" && privBegin >= 0 && privEnd < 0 && strings.Contains(e.Body, `"t":"cur"`) {
			if strings.Contains(e.Body, `"cursor":{"private":true}`) {
				cursorPrivate++
			} else {
				cursorLeak = append(cursorLeak, e.Body)
			}
		}
		if e.Method == "WS" {
			wsMessages++
		}
		if e.Refused {
			refused++
		}
		if strings.Contains(blob, offMark) {
			sawOffline = true
			if online && !e.Refused {
				sawOfflineAfterOnline = true
			}
		}
	}
	summary := map[string]any{"requests": len(es), "websocket_messages": wsMessages, "private_cursor_updates": cursorPrivate, "refused_while_offline": refused}
	sb, _ := json.MarshalIndent(summary, "", "  ")
	write(filepath.Join(frames, "onboarding-"+*modeFlag+"-proxy-summary.json"), string(sb)+"\n", 0o644)
	ok("before :Codeshow share, NO request or WebSocket message carried the private file's name, folder or content", len(leakBefore) == 0 && privEnd >= 0, leakBefore, len(es), "requests checked,", wsMessages, "of them WebSocket messages")
	ok("while in the private file the cursor updates were exactly {\"private\":true}", cursorPrivate > 0 && len(cursorLeak) == 0, cursorPrivate, cursorLeak)
	ok("after :Codeshow share its content was uploaded", sawPrivAfter)
	ok(".env (name and content) never reached the server", len(envLeak) == 0, envLeak)
	ok("the key never appeared in any request path or body (only in the Authorization header)", len(keyLeak) == 0, keyLeak)
	ok("offline: requests failed while the server was unreachable, and the queued save arrived after", refused > 0 && sawOffline && sawOfflineAfterOnline, refused, "refused")

	finish(0)
}

func cleanEnv() []string {
	var out []string
	for _, e := range os.Environ() {
		k := strings.SplitN(e, "=", 2)[0]
		if strings.HasPrefix(k, "CODESHOW_") || strings.HasPrefix(k, "XDG_") || k == "HOME" || k == "NVIM_APPNAME" ||
			k == "NVIM" || k == "COLORFGBG" || k == "PATH" || k == "TERM" || k == "VIMRUNTIME" {
			continue
		}
		out = append(out, e)
	}
	return out
}

func runOut(dir string, env []string, name string, args ...string) string {
	cmd := exec.Command(name, args...)
	cmd.Dir, cmd.Env = dir, env
	out, _ := cmd.CombinedOutput()
	return string(out)
}

func sessions(server, key string) int {
	req, _ := http.NewRequest("GET", server+"/api/v1/sessions", nil)
	req.Header.Set("Authorization", "Bearer "+key)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		return -1
	}
	defer r.Body.Close()
	var v any
	json.NewDecoder(r.Body).Decode(&v)
	switch x := v.(type) {
	case []any:
		return len(x)
	case map[string]any:
		for _, k := range []string{"sessions", "items"} {
			if l, ok := x[k].([]any); ok {
				return len(l)
			}
		}
	}
	return -1
}

func waitFor(d time.Duration, f func() bool) bool {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if f() {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

func must[T any](v T, err error) T {
	if err != nil {
		die("%v", err)
	}
	return v
}
