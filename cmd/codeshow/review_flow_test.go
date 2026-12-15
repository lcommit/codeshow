package main

// End-to-end tests of the gated flows, driving the real binary through a pseudo-terminal the
// way a person would: `codeshow publish` against a LOCAL bare git repository and `codeshow live`
// against a stub tailscale that only records its arguments. Nothing leaves this machine.

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
)

var binPath string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "codeshow-bin-")
	if err != nil {
		panic(err)
	}
	binPath = filepath.Join(dir, "codeshow")
	if out, err := exec.Command("go", "build", "-o", binPath, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// ---- pty driver -------------------------------------------------------------------------------

var ansi = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b[\]P^_][^\x07\x1b]*(\x07|\x1b\\)|\x1b[()][0-9A-Za-z]|\x1b[=>78]`)

type ptyTerm struct {
	t    *testing.T
	cmd  *exec.Cmd
	f    *os.File
	mu   sync.Mutex
	buf  bytes.Buffer
	done chan error
	mark int
}

// safeEnv makes sure no test can ever reach the real tailscale CLI or the user's config: a
// `tailscale` stub that only logs comes first on PATH, and HOME/XDG point into the test dir.
func safeEnv(t *testing.T, cfg string) []string {
	dir := t.TempDir()
	stub := filepath.Join(dir, "tailscale")
	os.WriteFile(stub, []byte("#!/bin/sh\necho \"REAL-TAILSCALE-SHADOW $@\" >> "+filepath.Join(dir, "shadow.log")+"\nexit 0\n"), 0o755)
	t.Cleanup(func() {
		if b, err := os.ReadFile(filepath.Join(dir, "shadow.log")); err == nil {
			t.Errorf("a test reached `tailscale` on PATH instead of the configured stub: %s", b)
		}
	})
	return append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"HOME="+dir, "XDG_CONFIG_HOME="+filepath.Join(dir, "cfg"), "CODESHOW_CONFIG="+cfg)
}

func command(t *testing.T, cfg string, args ...string) *exec.Cmd {
	cmd := exec.Command(binPath, args...)
	cmd.Env = safeEnv(t, cfg)
	return cmd
}

func startTerm(t *testing.T, cfg string, args ...string) *ptyTerm {
	t.Helper()
	cmd := command(t, cfg, args...)
	f, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 60, Cols: 180})
	if err != nil {
		t.Fatal(err)
	}
	tm := &ptyTerm{t: t, cmd: cmd, f: f, done: make(chan error, 1)}
	go func() {
		b := make([]byte, 4096)
		for {
			n, err := f.Read(b)
			tm.mu.Lock()
			tm.buf.Write(b[:n])
			tm.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	go func() { tm.done <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill(); f.Close() })
	return tm
}

func (tm *ptyTerm) screen() string {
	tm.mu.Lock()
	defer tm.mu.Unlock()
	return ansi.ReplaceAllString(tm.buf.String(), "")
}

// expect waits until s appears in output produced after the previous expect.
func (tm *ptyTerm) expect(s string) {
	tm.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		out := tm.screen()
		if i := strings.Index(out[min(tm.mark, len(out)):], s); i >= 0 {
			tm.mark += i + len(s)
			time.Sleep(150 * time.Millisecond) // let the TUI settle before typing
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	out := tm.screen()
	tm.t.Fatalf("timed out waiting for %q; last output:\n%s", s, out[max(0, len(out)-3000):])
}

func (tm *ptyTerm) send(keys string) {
	tm.t.Helper()
	if _, err := tm.f.Write([]byte(keys)); err != nil {
		tm.t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
}

func (tm *ptyTerm) wait() (string, error) {
	select {
	case err := <-tm.done:
		time.Sleep(100 * time.Millisecond)
		return tm.screen(), err
	case <-time.After(30 * time.Second):
		tm.t.Fatalf("process did not exit; output:\n%s", tm.screen())
	}
	return "", nil
}

const (
	keyEnter = "\r"
	keyCtrlA = "\x01"
	keyCtrlC = "\x03"
)

// ---- fixtures ---------------------------------------------------------------------------------

type fixture struct {
	dir, data, cfg, bare, checkout, hash string
}

func gitOut(t *testing.T, args ...string) (string, error) {
	t.Helper()
	out, err := exec.Command("git", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func newFixture(t *testing.T, extraCfg string) *fixture {
	t.Helper()
	dir := t.TempDir()
	fx := &fixture{dir: dir, data: filepath.Join(dir, "data"), bare: filepath.Join(dir, "site.git"), checkout: filepath.Join(dir, "pages")}
	if out, err := gitOut(t, "init", "--quiet", "--bare", fx.bare); err != nil {
		t.Fatal(out)
	}
	viewerDir := filepath.Join(dir, "viewer")
	os.MkdirAll(filepath.Join(viewerDir, "out"), 0o755)
	os.WriteFile(filepath.Join(viewerDir, "index.html"), []byte("<!doctype html>viewer"), 0o644)
	os.WriteFile(filepath.Join(viewerDir, "out", "app.js"), []byte("1"), 0o644)
	os.WriteFile(filepath.Join(viewerDir, "BUILD-INFO.txt"), []byte("codeshow viewer\nviewer: test bundle\n"), 0o644)

	st, err := store.Open(fx.data)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st.EnsureAdmin(ctx)
	ss, _ := st.CreateSession(ctx, 1, "demo-project")
	files := map[string]string{"README.md": "# demo\n", "main.go": "package main\n", "lib/a.go": "package lib\n"}
	m := &snapshot.Manifest{Title: ss.Title, Started: snapshot.FormatTime(ss.Started)}
	for p, c := range files {
		st.PutBlob(ctx, 1, snapshot.Hash([]byte(c)), []byte(c))
		m.Files = append(m.Files, snapshot.File{Path: p, SHA256: snapshot.Hash([]byte(c)), Size: int64(len(c))})
	}
	b, h, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SetManifest(ctx, ss.ID, b, h, m, []string{".env", "certs/server.key"}); err != nil {
		t.Fatal(err)
	}
	end, err := st.EndSession(ctx, ss.ID)
	if err != nil {
		t.Fatal(err)
	}
	fx.hash = end.Final
	st.Close()

	fx.cfg = filepath.Join(dir, "server.toml")
	cfg := fmt.Sprintf("data_dir = %q\nviewer_dir = %q\n%s\n[publish]\nremote = %q\ncheckout = %q\nsite_url = \"https://example.test/site/\"\n",
		fx.data, viewerDir, extraCfg, fx.bare, fx.checkout)
	os.WriteFile(fx.cfg, []byte(cfg), 0o600)
	return fx
}

func (fx *fixture) published(t *testing.T) bool {
	_, err := gitOut(t, "--git-dir", fx.bare, "rev-parse", "--verify", "gh-pages")
	return err == nil
}

// ---- publish ----------------------------------------------------------------------------------

func TestPublishRefusesWithoutTerminal(t *testing.T) {
	fx := newFixture(t, "")
	cmd := command(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	cmd.Stdin = strings.NewReader("y\ny\ny\n")
	out, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(out), "interactive terminal") {
		t.Fatalf("expected refusal, got %v: %s", err, out)
	}
	if fx.published(t) {
		t.Fatal("published without a terminal")
	}
}

func TestPublishDeclined(t *testing.T) {
	fx := newFixture(t, "")
	tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	tm.expect("Publish a snapshot to GitHub Pages")
	tm.expect(fx.bare)
	tm.send(keyEnter)
	tm.expect("Files that become public (3)")
	tm.send(keyEnter)
	tm.expect("Kept private")
	tm.expect("certs/server.key")
	tm.send(keyEnter)
	tm.expect("Pre-flight checklist")
	tm.send(keyCtrlA)
	tm.send(keyEnter)
	tm.expect("Publish 3 files to")
	tm.send("n") // n/y answer the confirm and submit the form
	out, err := tm.wait()
	if err == nil || !strings.Contains(out, "cancelled") {
		t.Fatalf("expected cancel, got %v\n%s", err, out)
	}
	if fx.published(t) {
		t.Fatal("published after Cancel")
	}
}

func TestPublishChecklistMustBeComplete(t *testing.T) {
	fx := newFixture(t, "")
	tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	tm.expect("Publish a snapshot to GitHub Pages")
	tm.send(keyEnter)
	tm.expect("Files that become public")
	tm.send(keyEnter)
	tm.expect("Kept private")
	tm.send(keyEnter)
	tm.expect("Pre-flight checklist")
	tm.send("x") // only the first item
	tm.send(keyEnter)
	tm.expect("tick all 4 items")
	tm.send(keyCtrlC)
	out, err := tm.wait()
	if err == nil || fx.published(t) {
		t.Fatalf("incomplete checklist must not publish: %v\n%s", err, out)
	}
}

func TestPublishApproved(t *testing.T) {
	fx := newFixture(t, "")
	tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	tm.expect("Publish a snapshot to GitHub Pages")
	tm.expect("forwards old links")
	tm.expect("site_dir")
	tm.expect("https://example.test/site/view/#s=" + fx.hash)
	tm.send(keyEnter)
	tm.expect("Files that become public (3)")
	tm.expect("main.go")
	tm.send(keyEnter)
	tm.expect("Kept private")
	tm.send(keyEnter)
	tm.expect("Pre-flight checklist")
	tm.send(keyCtrlA)
	tm.send(keyEnter)
	tm.expect("Publish 3 files to")
	tm.send("y")
	out, err := tm.wait()
	if err != nil || !strings.Contains(out, "published "+fx.hash) {
		t.Fatalf("publish failed: %v\n%s", err, out)
	}
	// The bare repo's gh-pages has the bundle and the verified snapshot.
	mb, err := exec.Command("git", "--git-dir", fx.bare, "show", "gh-pages:snapshots/"+fx.hash+"/manifest.json").Output()
	if err != nil || snapshot.Hash(mb) != fx.hash {
		t.Fatalf("manifest on gh-pages: %v", err)
	}
	m, _ := snapshot.Decode(mb, fx.hash)
	for _, f := range m.Files {
		b, err := exec.Command("git", "--git-dir", fx.bare, "show", "gh-pages:snapshots/"+fx.hash+"/blobs/"+f.SHA256).Output()
		if err != nil || snapshot.Hash(b) != f.SHA256 {
			t.Fatalf("blob %s on gh-pages", f.Path)
		}
	}
	tree := pagesTree(t, fx)
	// D138: the viewer lives in view/, the root page forwards old /#s= links to it.
	for _, want := range []string{"index.html", "view/index.html", "view/out/app.js", "view/site.json", "view/BUILD-INFO.txt", ".nojekyll"} {
		if !tree[want] {
			t.Fatalf("%s missing from gh-pages:\n%v", want, tree)
		}
	}
	if tree["out/app.js"] || tree["BUILD-INFO.txt"] {
		t.Fatalf("viewer bundle at the root:\n%v", tree)
	}
	if b := pagesFile(t, fx, "view/site.json"); !strings.Contains(b, `"data":"../"`) {
		t.Fatalf("view/site.json: %s", b)
	}
	if b := pagesFile(t, fx, "index.html"); !strings.Contains(b, `location.replace("view/"+h)`) {
		t.Fatalf("root index.html is not the forwarder:\n%s", b)
	}
	for f := range tree {
		if strings.Contains(f, ".env") || strings.Contains(f, "server.key") {
			t.Fatal("excluded file on gh-pages")
		}
	}
}

func pagesTree(t *testing.T, fx *fixture) map[string]bool {
	t.Helper()
	out, err := gitOut(t, "--git-dir", fx.bare, "ls-tree", "-r", "--name-only", "gh-pages")
	if err != nil {
		t.Fatal(out)
	}
	m := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		m[l] = true
	}
	return m
}

func pagesFile(t *testing.T, fx *fixture, name string) string {
	t.Helper()
	b, err := exec.Command("git", "--git-dir", fx.bare, "show", "gh-pages:"+name).Output()
	if err != nil {
		t.Fatalf("gh-pages:%s: %v", name, err)
	}
	return string(b)
}

// D138: with [publish] site_dir the landing page owns the root (its own view/ is ignored: the
// reviewed viewer bundle goes there), and a branch in the old layout (viewer at the root) is
// migrated: the old root bundle is removed, earlier snapshots are kept.
func TestPublishLandingPageAndOldLayout(t *testing.T) {
	fx := newFixture(t, "")
	// An old-layout gh-pages branch: viewer at the root, an earlier snapshot, a CNAME.
	old := filepath.Join(fx.dir, "old")
	os.MkdirAll(filepath.Join(old, "snapshots", "earlier"), 0o755)
	os.WriteFile(filepath.Join(old, "index.html"), []byte("<!-- codeshow viewer: old -->"), 0o644)
	os.WriteFile(filepath.Join(old, "app-old.js"), []byte("old"), 0o644)
	os.WriteFile(filepath.Join(old, "BUILD-INFO.txt"), []byte("codeshow viewer\n"), 0o644)
	os.WriteFile(filepath.Join(old, "CNAME"), []byte("code.example.test\n"), 0o644)
	os.WriteFile(filepath.Join(old, "snapshots", "earlier", "manifest.json"), []byte("{}"), 0o644)
	for _, args := range [][]string{
		{"-C", old, "init", "--quiet", "-b", "gh-pages"},
		{"-C", old, "add", "-A"},
		{"-C", old, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--quiet", "-m", "old layout"},
		{"-C", old, "push", "--quiet", fx.bare, "gh-pages"},
	} {
		if out, err := gitOut(t, args...); err != nil {
			t.Fatal(out)
		}
	}
	site := filepath.Join(fx.dir, "site")
	os.MkdirAll(filepath.Join(site, "assets"), 0o755)
	os.MkdirAll(filepath.Join(site, "view"), 0o755)
	os.MkdirAll(filepath.Join(site, "snapshots", "sample"), 0o755)
	os.WriteFile(filepath.Join(site, "index.html"), []byte("<!doctype html>landing"), 0o644)
	os.WriteFile(filepath.Join(site, "assets", "site.css"), []byte("body{}"), 0o644)
	// A built site has fonts and images: binary files are allowed in site_dir (D143).
	font := []byte("wOF2\x00\x01\x00\x00 font bytes \x00\x00")
	os.WriteFile(filepath.Join(site, "assets", "font.woff2"), font, 0o644)
	os.WriteFile(filepath.Join(site, "assets", "og.png"), []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"), 0o644)
	os.WriteFile(filepath.Join(site, "view", "index.html"), []byte("stale viewer copy"), 0o644)
	os.WriteFile(filepath.Join(site, "snapshots", "sample", "manifest.json"), []byte("{}"), 0o644)
	cfg, _ := os.ReadFile(fx.cfg)
	os.WriteFile(fx.cfg, append(cfg, []byte(fmt.Sprintf("site_dir = %q\n", site))...), 0o600)

	tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	tm.expect("Publish a snapshot to GitHub Pages")
	tm.expect("the landing page from")
	tm.send(keyEnter)
	tm.expect("Files that become public (3)")
	tm.send(keyEnter)
	tm.expect("Kept private")
	tm.send(keyEnter)
	tm.expect("Landing page files")
	tm.expect("assets/site.css")
	for i := 0; i < 4 && !strings.Contains(tm.screen()[tm.mark:], "Pre-flight checklist"); i++ {
		tm.send(keyEnter)
		time.Sleep(300 * time.Millisecond)
	}
	tm.expect("Pre-flight checklist")
	tm.send(keyCtrlA)
	tm.send(keyEnter)
	tm.expect("Publish 3 files and the landing page (5 files) to")
	tm.send("y")
	if out, err := tm.wait(); err != nil || !strings.Contains(out, "published "+fx.hash) {
		t.Fatalf("publish failed: %v\n%s", err, out)
	}
	tree := pagesTree(t, fx)
	if b := pagesFile(t, fx, "assets/font.woff2"); b != string(font) {
		t.Fatalf("assets/font.woff2 changed on the way: %q", b)
	}
	for _, want := range []string{"index.html", "assets/site.css", "assets/og.png", "snapshots/sample/manifest.json", "view/index.html", "view/site.json", "snapshots/earlier/manifest.json", "CNAME", "snapshots/" + fx.hash + "/manifest.json"} {
		if !tree[want] {
			t.Fatalf("%s missing from gh-pages:\n%v", want, tree)
		}
	}
	for _, gone := range []string{"app-old.js", "BUILD-INFO.txt"} {
		if tree[gone] {
			t.Fatalf("old root bundle file %s still on gh-pages", gone)
		}
	}
	if b := pagesFile(t, fx, "index.html"); b != "<!doctype html>landing" {
		t.Fatalf("root index.html is not the landing page: %q", b)
	}
	if b := pagesFile(t, fx, "view/index.html"); b != "<!doctype html>viewer" {
		t.Fatalf("view/ is not the reviewed viewer bundle: %q", b)
	}
}

// ---- funnel -----------------------------------------------------------------------------------

func stubTailscale(t *testing.T, dir string) (string, string) {
	log := filepath.Join(dir, "tailscale.log")
	stub := filepath.Join(dir, "tailscale-stub")
	script := fmt.Sprintf(`#!/bin/sh
echo "$@" >> %q
case "$1 $2" in
  "status --json") echo '{"Self":{"DNSName":"stub-host.example.ts.net."}}' ;;
  "serve status") echo '{"TCP":{"443":{"HTTPS":true}}}' ;;
esac
exit 0
`, log)
	os.WriteFile(stub, []byte(script), 0o755)
	return stub, log
}

func funnelFixture(t *testing.T, publicOnly bool, port int) (*fixture, string) {
	dir := t.TempDir()
	stub, log := stubTailscale(t, dir)
	st, _ := store.Open(filepath.Join(dir, "srvdata"))
	t.Cleanup(func() { st.Close() })
	ts := httptest.NewServer(server.New(server.Options{Store: st}).Handler(publicOnly))
	t.Cleanup(ts.Close)
	addr := strings.TrimPrefix(ts.URL, "http://")
	fx := newFixture(t, fmt.Sprintf("public_listen = %q\n[funnel]\ntailscale = %q\nhttps_port = %d\n", addr, stub, port))
	return fx, log
}

func TestLiveFunnelApprovedWithStub(t *testing.T) {
	fx, log := funnelFixture(t, true, 10000)
	tm := startTerm(t, fx.cfg, "live", "--config", fx.cfg)
	tm.expect("Turn on tailscale funnel")
	tm.expect("https://stub-host.example.ts.net:10000/")
	tm.send(keyEnter)
	tm.expect("Live sessions that become reachable")
	tm.send(keyEnter)
	tm.expect("Pre-flight checklist")
	tm.send(keyCtrlA)
	tm.send(keyEnter)
	tm.expect("Run tailscale funnel now?")
	tm.send("y")
	out, err := tm.wait()
	if err != nil || !strings.Contains(out, "funnel on") {
		t.Fatalf("funnel: %v\n%s", err, out)
	}
	calls, _ := os.ReadFile(log)
	if !regexp.MustCompile(`(?m)^funnel --bg --https=10000 http://127\.0\.0\.1:\d+$`).Match(calls) {
		t.Fatalf("stub calls:\n%s", calls)
	}
	// off needs no review
	out2, err := command(t, fx.cfg, "live", "off", "--config", fx.cfg).CombinedOutput()
	calls, _ = os.ReadFile(log)
	if err != nil || !strings.Contains(string(calls), "funnel --https=10000 off") {
		t.Fatalf("off: %v %s\n%s", err, out2, calls)
	}
}

func TestLiveFunnelRefusesIngestAndBusyPort(t *testing.T) {
	// Listener that serves the ingest API + a port already used by tailscale serve.
	fx, log := funnelFixture(t, false, 443)
	tm := startTerm(t, fx.cfg, "live", "--config", fx.cfg)
	tm.expect("Turn on tailscale funnel")
	tm.send(keyEnter)
	tm.expect("Live sessions")
	tm.send(keyEnter)
	tm.expect("Pre-flight check FAILED")
	tm.expect("port 443 already has a tailscale serve")
	tm.expect("answers the ingest API")
	tm.send(keyEnter)
	out, err := tm.wait()
	if err == nil {
		t.Fatalf("expected failure:\n%s", out)
	}
	calls, _ := os.ReadFile(log)
	if strings.Contains(string(calls), "funnel --bg") {
		t.Fatalf("funnel was run:\n%s", calls)
	}
}

func TestLiveRefusesWithoutTerminal(t *testing.T) {
	fx, log := funnelFixture(t, true, 10000)
	cmd := command(t, fx.cfg, "live", "--config", fx.cfg)
	cmd.Stdin = strings.NewReader("\n\n\ny\n")
	out, err := cmd.CombinedOutput()
	calls, _ := os.ReadFile(log)
	if err == nil || !strings.Contains(string(out), "interactive terminal") || strings.Contains(string(calls), "funnel") {
		t.Fatalf("expected refusal: %v %s %s", err, out, calls)
	}
}

// ---- review fixes: the Pages checkout ------------------------------------------------------------

func approvePublish(t *testing.T, fx *fixture) (string, error) {
	t.Helper()
	tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	tm.expect("Publish a snapshot to GitHub Pages")
	tm.send(keyEnter)
	tm.expect("Files that become public (3)")
	tm.send(keyEnter)
	tm.expect("Kept private")
	tm.send(keyEnter)
	tm.expect("Pre-flight checklist")
	tm.send(keyCtrlA)
	tm.send(keyEnter)
	tm.expect("Publish 3 files to")
	tm.send("y")
	return tm.wait()
}

// A file dropped into the Pages checkout between publishes is never pushed.
func TestPublishIgnoresStrayFilesInCheckout(t *testing.T) {
	fx := newFixture(t, "")
	if out, err := approvePublish(t, fx); err != nil {
		t.Fatalf("first publish: %v\n%s", err, out)
	}
	os.MkdirAll(filepath.Join(fx.checkout, "snapshots", "private"), 0o755)
	os.WriteFile(filepath.Join(fx.checkout, "snapshots", "private", ".env"), []byte("TOKEN=x\n"), 0o644)
	os.WriteFile(filepath.Join(fx.checkout, "notes.txt"), []byte("todo\n"), 0o644)
	// The dirty checkout blocks the review...
	tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	tm.toProblems()
	tm.expect("untracked")
	tm.send(keyEnter)
	if _, err := tm.wait(); err == nil {
		t.Fatal("dirty checkout was accepted")
	}
	tree, _ := gitOut(t, "--git-dir", fx.bare, "ls-tree", "-r", "--name-only", "gh-pages")
	if strings.Contains(tree, ".env") || strings.Contains(tree, "notes.txt") {
		t.Fatalf("stray file published:\n%s", tree)
	}
}

// A working clone on another branch is refused (its files would ride along, and cleaning it
// would destroy work).
func TestPublishRefusesCheckoutOnOtherBranch(t *testing.T) {
	fx := newFixture(t, "")
	work := filepath.Join(fx.dir, "work")
	for _, args := range [][]string{
		{"clone", "--quiet", fx.bare, work},
		{"-C", work, "checkout", "--quiet", "-b", "main"},
	} {
		if out, err := gitOut(t, args...); err != nil {
			t.Fatal(out)
		}
	}
	os.MkdirAll(filepath.Join(work, "snapshots"), 0o755)
	os.WriteFile(filepath.Join(work, "snapshots", "private-notes.txt"), []byte("secret plans\n"), 0o644)
	os.WriteFile(filepath.Join(work, "src.go"), []byte("package x\n"), 0o644)
	for _, args := range [][]string{
		{"-C", work, "add", "-A"},
		{"-C", work, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "--quiet", "-m", "work"},
	} {
		if out, err := gitOut(t, args...); err != nil {
			t.Fatal(out)
		}
	}
	cfg, _ := os.ReadFile(fx.cfg)
	os.WriteFile(fx.cfg, []byte(strings.Replace(string(cfg), fmt.Sprintf("checkout = %q", fx.checkout), fmt.Sprintf("checkout = %q", work), 1)), 0o600)
	tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
	tm.toProblems()
	tm.expect("dedicated clone")
	tm.send(keyEnter)
	if _, err := tm.wait(); err == nil || fx.published(t) {
		t.Fatal("published from a working clone on another branch")
	}
	if _, err := os.Stat(filepath.Join(work, "src.go")); err != nil {
		t.Fatal("working clone was modified")
	}
}

// toProblems pages through the review to the failed pre-flight screen.
func (tm *ptyTerm) toProblems() {
	tm.t.Helper()
	tm.expect("Publish a snapshot to GitHub Pages")
	for i := 0; i < 6 && !strings.Contains(tm.screen(), "Pre-flight check FAILED"); i++ {
		tm.send(keyEnter)
		time.Sleep(300 * time.Millisecond)
	}
	tm.expect("Pre-flight check FAILED")
}

// D143: binary files are fine in site_dir, but the other rules still hold: a secret-looking name
// or a private key inside any file (binary or not) fails the pre-flight, and nothing is pushed.
func TestPublishLandingPageRefusesSecrets(t *testing.T) {
	for name, file := range map[string][2]string{
		"private key in a binary": {"assets/img/logo.png", "\x89PNG\x00\x00-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n"},
		"secret file name":        {"assets/.env.production", "API=1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t, "")
			site := filepath.Join(fx.dir, "site")
			os.MkdirAll(filepath.Join(site, filepath.Dir(file[0])), 0o755)
			os.WriteFile(filepath.Join(site, "index.html"), []byte("<!doctype html>landing"), 0o644)
			os.WriteFile(filepath.Join(site, "assets", "font.woff2"), []byte("wOF2\x00\x00"), 0o644)
			os.WriteFile(filepath.Join(site, file[0]), []byte(file[1]), 0o644)
			cfg, _ := os.ReadFile(fx.cfg)
			os.WriteFile(fx.cfg, append(cfg, []byte(fmt.Sprintf("site_dir = %q\n", site))...), 0o600)
			tm := startTerm(t, fx.cfg, "publish", "--config", fx.cfg, "--snapshot", fx.hash)
			tm.toProblems()
			tm.expect(file[0])
			tm.send(keyEnter)
			out, err := tm.wait()
			if err == nil || !strings.Contains(out, file[0]) || strings.Contains(out, "font.woff2: binary") {
				t.Fatalf("expected a pre-flight failure for %s only: %v\n%s", file[0], err, out)
			}
			if _, err := gitOut(t, "--git-dir", fx.bare, "rev-parse", "--verify", "--quiet", "refs/heads/gh-pages"); err == nil {
				t.Fatal("something was pushed")
			}
		})
	}
}
