// Package deploy checks the deployment files against the code.
package deploy

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestCaddyfileRootRoutes: deploy/site/Caddyfile serves the landing page at the root and sends
// only the paths in its @codeshow matcher to codeshow. Neovim and `codeshow setup` call the
// server address itself (https://code.latecommit.com/…), so every server path a client calls
// must be in that list, or it lands on the static site (404) on the live deployment (D175).
// The server's own routes say what is a server path; the clients' string literals say what is
// called; the Caddyfile must cover each one.
func TestCaddyfileRootRoutes(t *testing.T) {
	repo, _ := filepath.Abs("../..")
	read := func(glob string) map[string]string {
		files, _ := filepath.Glob(filepath.Join(repo, glob))
		out := map[string]string{}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			b, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			out[f] = string(b)
		}
		return out
	}

	// The first path segment of every route the server registers ("/api/", "/live/", "/site.json").
	route := regexp.MustCompile(`mux\.Handle(?:Func)?\("(?:[A-Z]+ )?(/[^"]*)"`)
	roots := map[string]bool{}
	for _, src := range read("internal/server/*.go") {
		for _, m := range route.FindAllStringSubmatch(src, -1) {
			if r := firstSegment(m[1]); r != "/" {
				roots[r] = true
			}
		}
	}
	for _, want := range []string{"/api/", "/live/", "/site.json", "/healthz", "/snapshots/"} {
		if !roots[want] {
			t.Fatalf("the server registers no %s route (the route pattern changed?): %v", want, roots)
		}
	}

	// Paths the clients call on the server address: string literals that start with a server root.
	lit := regexp.MustCompile(`"(/[A-Za-z0-9_.{}%/-]*)`)
	called := map[string][]string{}
	for _, glob := range []string{"lua/codeshow/*.lua", "internal/setup/*.go", "internal/agent/*.go", "cmd/codeshow/*.go"} {
		for f, src := range read(glob) {
			for _, m := range lit.FindAllStringSubmatch(src, -1) {
				p := m[1]
				if r := firstSegment(p); roots[r] || (strings.HasSuffix(r, "/") && roots[strings.TrimSuffix(r, "/")]) {
					rel, _ := filepath.Rel(repo, f)
					called[p] = append(called[p], rel)
				}
			}
		}
	}
	for _, want := range []string{"/site.json", "/live/", "/api/v1/sessions"} {
		if called[want] == nil {
			t.Errorf("no client calls %s any more? (the literal search found %v)", want, keys(called))
		}
	}

	// The Caddyfile's @codeshow matcher.
	b, err := os.ReadFile(filepath.Join(repo, "deploy/site/Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	var matcher []string
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 2 && f[0] == "@codeshow" && f[1] == "path" {
			matcher = f[2:]
		}
	}
	if matcher == nil {
		t.Fatal("deploy/site/Caddyfile has no `@codeshow path …` line")
	}
	covered := func(p string) bool {
		for _, m := range matcher {
			if m == p || (strings.HasSuffix(m, "*") && strings.HasPrefix(p, strings.TrimSuffix(m, "*"))) {
				return true
			}
		}
		return false
	}
	for _, p := range keys(called) {
		// A literal like "/live/" is a prefix the client completes ("/live/" + id + "/live.json").
		probe := p
		if strings.HasSuffix(probe, "/") {
			probe += "x"
		}
		if !covered(probe) {
			t.Errorf("%s (called by %s) is not in the Caddyfile's @codeshow list %v: on the live server it would hit the landing page",
				p, strings.Join(called[p], ", "), matcher)
		}
	}
	t.Logf("root paths the clients call: %s", strings.Join(keys(called), " "))

	// /park/* is latecommit.com's status service (parkd on 127.0.0.1:7790): its own handle
	// before the catch-all, never codeshow's, and no codeshow route or client path under it.
	if roots["/park/"] || roots["/park"] {
		t.Error("codeshow registers a /park route, which the Caddyfile sends to parkd")
	}
	for _, p := range keys(called) {
		if firstSegment(p) == "/park/" || firstSegment(p) == "/park" {
			t.Errorf("%s (called by %s) is under /park/, which the Caddyfile sends to parkd", p, strings.Join(called[p], ", "))
		}
	}
	if covered("/park/x") {
		t.Error("/park/* is in the @codeshow matcher; it belongs to parkd")
	}
	src := string(b)
	park := strings.Index(src, "handle /park/* {")
	catchAll := strings.Index(src, "\thandle {")
	if park < 0 {
		t.Fatal("deploy/site/Caddyfile has no `handle /park/* {` block (latecommit.com's status service)")
	}
	if catchAll < 0 || park > catchAll {
		t.Error("the /park/* block must come before the catch-all `handle {` (the landing page)")
	}
	blk := src[park:]
	blk = blk[:strings.Index(blk, "}")]
	if !strings.Contains(blk, "reverse_proxy 127.0.0.1:7790") {
		t.Errorf("/park/* must proxy to 127.0.0.1:7790 (parkd): %q", blk)
	}
}

// TestCaddyfileStreams: the codeshow routes must pass streams through untouched (D196). Server-
// sent events need no `encode` (compression buffers them) and `flush_interval -1`; WebSockets
// (the editor's /api/v1/sessions/<id>/ws and the viewer's /live/<id>/ws, at the root and under
// /session/) need nothing that strips the upgrade. Caddy's reverse_proxy passes upgrades by
// itself; test/e2e/realtime.mjs caddy runs this very file and checks both WebSockets connect.
func TestCaddyfileStreams(t *testing.T) {
	repo, _ := filepath.Abs("../..")
	b, err := os.ReadFile(filepath.Join(repo, "deploy/site/Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	// The blocks that proxy to codeshow: from a `handle…` line to its closing brace at that depth.
	lines := strings.Split(string(b), "\n")
	var blocks [][]string
	for i := 0; i < len(lines); i++ {
		l := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(l, "handle") || !strings.HasSuffix(l, "{") {
			continue
		}
		depth, blk := 0, []string{}
		for j := i; j < len(lines); j++ {
			blk = append(blk, strings.TrimSpace(lines[j]))
			depth += strings.Count(lines[j], "{") - strings.Count(lines[j], "}")
			if depth == 0 {
				i = j
				break
			}
		}
		if strings.Contains(strings.Join(blk, "\n"), "reverse_proxy 127.0.0.1:7773") {
			blocks = append(blocks, blk)
		}
	}
	if len(blocks) != 2 {
		t.Fatalf("want 2 codeshow blocks (/session/ and the root paths), found %d", len(blocks))
	}
	for _, blk := range blocks {
		head := blk[0]
		for _, l := range blk {
			f := strings.Fields(l)
			if len(f) == 0 {
				continue
			}
			switch f[0] {
			case "encode":
				t.Errorf("%s: `encode` on a codeshow route buffers the live stream", head)
			case "header_up", "header_down":
				if strings.Contains(strings.ToLower(l), "connection") || strings.Contains(strings.ToLower(l), "upgrade") {
					t.Errorf("%s: %q touches the WebSocket upgrade", head, l)
				}
			}
		}
		if !strings.Contains(strings.Join(blk, "\n"), "flush_interval -1") {
			t.Errorf("%s: no `flush_interval -1` (server-sent events would be buffered)", head)
		}
	}
}

func firstSegment(p string) string {
	rest := strings.TrimPrefix(p, "/")
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return "/" + rest[:i+1]
	}
	return "/" + rest
}

func keys(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
