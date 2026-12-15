package web

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
)

// anonShare creates an anonymous throwaway session with one file; returns id and token.
func (h *harness) anonShare(content string) (string, string) {
	h.t.Helper()
	code, out := h.api("POST", "/api/v1/throwaway", "", map[string]string{"title": "anon stream"})
	if code != 201 {
		h.t.Fatalf("anonymous session: %d %v", code, out["_raw"])
	}
	id, tok := out["id"].(string), out["token"].(string)
	if code, r := h.api("POST", "/api/v1/blobs", tok, frames(content)); code != 200 {
		h.t.Fatalf("blobs: %d %v", code, r["_raw"])
	}
	if code, r := h.api("PUT", "/api/v1/sessions/"+id+"/manifest", tok, map[string]any{"files": []map[string]any{fileOf("a.txt", content)}}); code != 200 {
		h.t.Fatalf("manifest: %d %v", code, r["_raw"])
	}
	return id, tok
}

// TestThrowawayHostedAdminReportsDashboard: anonymous sessions are not accounts (admin list,
// signup cap); the admin page lists throwaway sessions and ends them; a report and takedown of a
// throwaway session deletes it at once; the dashboard's End deletes a keyed throwaway session.
func TestThrowawayHostedAdminReportsDashboard(t *testing.T) {
	h := newHarness(t, func(c *config.Config) {
		c.Auth.Admins = []string{"github-id:1"}
		c.Throwaway.Anonymous = true
		c.Throwaway.ConcurrentPerIP, c.Throwaway.SessionsPerIPPerHour = -1, -1
	})
	ctx := context.Background()
	before, _ := h.st.CountAccountsSince(ctx, time.Now().Add(-time.Hour))
	id1, _ := h.anonShare("anonymous content one\n")
	id2, _ := h.anonShare("anonymous content two\n")
	if after, _ := h.st.CountAccountsSince(ctx, time.Now().Add(-time.Hour)); after != before {
		t.Fatalf("anonymous sessions count as signups: %d → %d", before, after)
	}
	if _, err := h.st.FindAccount(ctx, "anonymous"); err == nil {
		t.Fatal("an anonymous account is findable by name")
	}

	admin := h.browser()
	admin.githubSignIn("root", 1)
	res, page := admin.get("/admin")
	if res.StatusCode != 200 || !strings.Contains(page, `id="throwaway"`) || !strings.Contains(page, id1) || !strings.Contains(page, id2) ||
		!strings.Contains(page, "anonymous sessions are enabled") {
		t.Fatalf("admin throwaway listing: %d", res.StatusCode)
	}
	usersTable := page[strings.Index(page, `id="users"`):]
	if strings.Contains(usersTable, "anonymous") {
		t.Fatal("anonymous accounts listed as users")
	}

	// Report → takedown: deleted at once (404, not 451), the waiting viewer is told it ended.
	anon := h.browser()
	_, form := anon.get("/abuse?live=" + id1)
	res, _ = anon.post("/abuse", url.Values{"csrf": {csrfOf(t, form)}, "target": {h.cfg.PublicURL + "#live=" + id1}, "reason": {"malware"}, "details": {"bad stuff"}})
	if res.StatusCode != 303 {
		t.Fatalf("report: %d", res.StatusCode)
	}
	_, live := h.api("GET", "/live/"+id1+"/live.json", "", nil)
	if live["throwaway"] != true {
		t.Fatalf("live.json: %v", live["_raw"])
	}
	waitDone := make(chan map[string]any, 1)
	go func() {
		_, out := h.api("GET", fmt.Sprintf("/live/%s/live.json?after=%v&wait=20", id1, live["seq"]), "", nil)
		waitDone <- out
	}()
	time.Sleep(100 * time.Millisecond)
	_, page = admin.get("/admin")
	res, _ = admin.post("/admin/takedown", url.Values{"csrf": {csrfOf(t, page)}, "target": {h.cfg.PublicURL + "#live=" + id1}, "reason": {"malware"}})
	if res.StatusCode != 303 {
		t.Fatalf("takedown: %d", res.StatusCode)
	}
	select {
	case out := <-waitDone:
		if out["ended"] != true || out["throwaway"] != true {
			t.Fatalf("waiting viewer: %v", out["_raw"])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting viewer not woken")
	}
	if code, _ := h.api("GET", "/live/"+id1+"/live.json", "", nil); code != 404 {
		t.Fatalf("after takedown: %d, want 404 (deleted)", code)
	}
	if open, _ := h.st.ListReports(ctx, false); len(open) != 0 {
		t.Fatalf("report still open: %v", open)
	}

	// The admin's "End and delete".
	_, page = admin.get("/admin")
	res, _ = admin.post("/admin/throwaway/"+id2+"/end", url.Values{"csrf": {csrfOf(t, page)}})
	if res.StatusCode != 303 {
		t.Fatalf("admin end: %d", res.StatusCode)
	}
	if code, _ := h.api("GET", "/live/"+id2+"/live.json", "", nil); code != 404 {
		t.Fatalf("after admin end: %d", code)
	}
	res, _ = admin.post("/admin/throwaway/"+id2+"/end", url.Values{"csrf": {csrfOf(t, page)}})
	if res.StatusCode != 404 {
		t.Fatalf("ending twice: %d", res.StatusCode)
	}
	// Non-admins never see it.
	user := h.browser()
	user.githubSignIn("streamer", 50)
	if res, _ := user.post("/admin/throwaway/"+id2+"/end", url.Values{"csrf": {"x"}}); res.StatusCode != 404 && res.StatusCode != 403 {
		t.Fatalf("non-admin end: %d", res.StatusCode)
	}

	// Dashboard: a keyed throwaway session is marked, and End deletes it (no snapshot).
	k := user.createKey("k", "0", "push-live")
	code, out := h.api("POST", "/api/v1/sessions", k, map[string]any{"title": "keyed tmp", "throwaway": true})
	if code != 201 {
		t.Fatal(code, out["_raw"])
	}
	kid := out["id"].(string)
	dash := user.dashboard()
	if !strings.Contains(dash, "throwaway: deleted when it ends") {
		t.Fatal("dashboard does not mark the throwaway session")
	}
	res, _ = user.post("/dashboard/sessions/"+kid+"/end", url.Values{"csrf": {csrfOf(t, dash)}})
	if res.StatusCode != 303 || !strings.Contains(loc(res), "session-deleted") {
		t.Fatalf("dashboard end: %d %s", res.StatusCode, loc(res))
	}
	if code, _ := h.api("GET", "/live/"+kid+"/live.json", "", nil); code != 404 {
		t.Fatalf("keyed throwaway after End: %d", code)
	}
	if list, _ := h.st.ListFinal(ctx, 0); len(list) != 0 {
		t.Fatalf("a throwaway session was frozen: %v", list)
	}
	// Terms mention anonymous throwaway sessions.
	if _, terms := anon.get("/terms"); !strings.Contains(terms, "anonymous ones") {
		t.Fatal("terms page does not mention anonymous sessions")
	}
}

// TestReportOnlySingleUser: a single-user server that allows anonymous sessions mounts only the
// terms page and the report form, and the viewer's site.json links to them.
func TestReportOnlySingleUser(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.EnsureAdmin(context.Background())
	c := config.Defaults()
	c.PublicURL = "http://127.0.0.1:1/"
	c.Throwaway.Anonymous = true
	c.Finish()
	srv := server.New(server.Options{Store: st, PublicURL: c.PublicURL, Throwaway: c.EffectiveThrowaway(), Logger: slog.Default()})
	w, err := New(Options{Store: st, Server: srv, Config: c, ReportOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	srv.SetWeb(w, w.Paths(), w.Site())
	ts := httptest.NewServer(srv.Handler(false))
	defer ts.Close()
	get := func(p string) (int, string) {
		res, err := http.Get(ts.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := res.Body.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return res.StatusCode, b.String()
	}
	for _, p := range []string{"/abuse", "/terms"} {
		if code, body := get(p); code != 200 || strings.Contains(body, "Sign in") {
			t.Fatalf("%s: %d", p, code)
		}
	}
	for _, p := range []string{"/signin", "/dashboard", "/admin", "/home", "/cli/authorize"} {
		if code, _ := get(p); code != 404 {
			t.Fatalf("%s should not exist in single-user mode: %d", p, code)
		}
	}
	_, site := get("/site.json")
	if !strings.Contains(site, `"report":"abuse"`) || strings.Contains(site, `"home"`) || !strings.Contains(site, `"throwaway":"anonymous"`) {
		t.Fatalf("site.json: %s", site)
	}
}
