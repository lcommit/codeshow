package plugin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestPluginLinkFromHistory: :Codeshow link with nothing running in this Neovim never hands out a
// dead link (a share that ended with no snapshot, a throwaway with no end recorded), finds the
// project's own link when its root was recorded through a symlink, and asks a live share's public
// live.json (no key) so one the server ended meanwhile is dropped and the next good link copied.
// Also: the :codeshow abbreviation fires only as the command name of an Ex command line.
func TestPluginLinkFromHistory(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	repo, _ := filepath.Abs("../..")
	tmp := t.TempDir()
	real, _ := filepath.EvalSymlinks(tmp)
	link := filepath.Join(real, "via-link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"p", "q", "r", "s", "state/codeshow"} {
		os.MkdirAll(filepath.Join(real, d), 0o700)
	}

	var mu sync.Mutex
	var reqs []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reqs = append(reqs, r.URL.Path+" auth="+r.Header.Get("Authorization"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "LIVE") {
			fmt.Fprint(w, `{"ended":false}`)
			return
		}
		w.WriteHeader(404)
		fmt.Fprint(w, `{"error":"no such session"}`)
	}))
	defer srv.Close()
	S := srv.URL
	ev := func(t, ev, root, id, extra string) string {
		return fmt.Sprintf(`{"v":1,"t":%q,"event":%q,"server":%q,"project":%q,"root":%q,"session":%q%s}`,
			t, ev, S, filepath.Base(root), root, id, extra)
	}
	p, q, r, s := filepath.Join(real, "p"), filepath.Join(link, "q"), filepath.Join(real, "r"), filepath.Join(real, "s")
	lines := []string{
		// q (recorded through the symlink): a frozen snapshot.
		ev("2026-12-15T09:00:00Z", "start", q, "SNAPQ", `,"link":"`+S+`/#live=SNAPQ"`),
		ev("2026-12-15T09:10:00Z", "stop", q, "SNAPQ", `,"frozen_link":"`+S+`/#s=abc"`),
		// r: ended on the server with no snapshot (newer): its live link is dead.
		ev("2026-12-15T11:00:00Z", "start", r, "ENDEDR", `,"link":"`+S+`/#live=ENDEDR"`),
		ev("2026-12-15T11:30:00Z", "ended", r, "ENDEDR", `,"reason":"idle"`),
		// s: an anonymous throwaway whose Neovim crashed (no end recorded), newest of all.
		ev("2026-12-15T12:00:00Z", "start", s, "CRASHS", `,"link":"`+S+`/#live=CRASHS","throwaway":true,"anonymous":true`),
	}
	os.WriteFile(filepath.Join(real, "state/codeshow/history.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600)
	// p: recorded as live, but the server has deleted it (a reaped throwaway).
	os.WriteFile(filepath.Join(real, "state/codeshow/active.json"), []byte(fmt.Sprintf(
		`{"v":1,"shares":[{"root":%q,"server":%q,"session":"GONEP","link":"%s/#live=GONEP","title":"p","throwaway":true,"started":"2026-12-15T10:00:00Z"}]}`,
		p, S, S)), 0o600)

	script := filepath.Join(real, "t.lua")
	out := filepath.Join(real, "out.txt")
	os.WriteFile(script, []byte(`
local res = {}
local copies, notes = {}, {}
package.loaded["codeshow.clipboard"] = { copy = function(x) copies[#copies + 1] = x; return "test" end }
vim.notify = function(m) notes[#notes + 1] = m end
local cs = require("codeshow")
local function link_in(dir)
  copies = {}
  vim.cmd("cd " .. dir)
  cs.link()
end
link_in("`+p+`")
vim.wait(8000, function() return #copies >= 2 end, 20)
require("codeshow.history").flush(2000)
res[#res + 1] = "p=" .. table.concat(copies, ",")
res[#res + 1] = "active=" .. #require("codeshow.history").active()
link_in("`+r+`") ; res[#res + 1] = "r=" .. (copies[1] or "none")
link_in("`+s+`") ; res[#res + 1] = "s=" .. (copies[1] or "none")
link_in("`+filepath.Join(real, "q")+`") ; res[#res + 1] = "q=" .. (copies[1] or "none")
-- the abbreviation
local function typed(keys, kind)
  vim.fn.histdel(kind)
  vim.api.nvim_feedkeys(vim.api.nvim_replace_termcodes(keys, true, false, true), "xt", false)
  return vim.fn.histget(kind, -1)
end
vim.api.nvim_buf_set_lines(0, 0, -1, false, { "codeshow here" })
res[#res + 1] = "cmd=" .. typed(":codeshow status<CR>", ":")
res[#res + 1] = "search=" .. typed("/codeshow here<CR>", "/")
res[#res + 1] = "subst=" .. typed(":s/codeshow /x/e<CR>", ":")
-- :Codeshow stop for a share on another server than the configured one: refused, no key sent.
vim.env.CODESHOW_SERVER, vim.env.CODESHOW_KEY = "http://127.0.0.1:1", "cs_test_key_never_sent_0123456789"
require("codeshow.history").set_active({ root = "`+p+`", server = "`+S+`", session = "OTHERSRV", link = "`+S+`/#live=OTHERSRV" })
require("codeshow.history").flush(2000)
vim.cmd("cd `+p+`")
vim.cmd("Codeshow stop")
vim.wait(1500)
res[#res + 1] = "stopother=" .. #require("codeshow.history").active()
res[#res + 1] = "notes=" .. table.concat(notes, " | ")
vim.fn.writefile(res, "`+out+`")
vim.cmd("qa!")
`), 0o600)
	cmd := exec.Command(nvim, "--headless", "--clean", "--cmd", "set rtp^="+repo, "--cmd", "runtime plugin/codeshow.lua", "-c", "luafile "+script)
	cmd.Env = append(os.Environ(), "HOME="+real, "XDG_STATE_HOME="+filepath.Join(real, "state"), "XDG_CONFIG_HOME="+filepath.Join(real, "cfg"),
		"CODESHOW_SERVER=", "CODESHOW_KEY=")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nvim: %v %s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			got[k] = v
		}
	}
	snap := S + "/#s=abc"
	for k, want := range map[string]string{
		"r": snap, "s": snap, "q": snap, // never the dead live links of r or s
		"p":         S + "/#live=GONEP," + snap, // copied, then found gone and replaced
		"active":    "0",
		"stopother": "1",
		"cmd":       "Codeshow status",
		"search":    "codeshow here",
		"subst":     "s/codeshow /x/e",
	} {
		if got[k] != want {
			t.Errorf("%s: got %q, want %q\n%s", k, got[k], want, b)
		}
	}
	if !strings.Contains(got["notes"], "this Neovim is set up for http://127.0.0.1:1: not stopped") {
		t.Errorf("no refusal for a share on another server: %s", got["notes"])
	}
	if !strings.Contains(got["notes"], "that share of p has ended on the server") {
		t.Errorf("no notice for the ended share: %s", got["notes"])
	}
	mu.Lock()
	defer mu.Unlock()
	for _, r := range reqs {
		if !strings.HasSuffix(r, "auth=") {
			t.Errorf("a key was sent: %s", r)
		}
	}
	if len(reqs) != 1 || !strings.HasPrefix(reqs[0], "/live/GONEP/live.json") {
		t.Errorf("requests: %v", reqs)
	}
	ev2, _ := os.ReadFile(filepath.Join(real, "state/codeshow/history.jsonl"))
	if !strings.Contains(string(ev2), `"session":"GONEP"`) || !strings.Contains(string(ev2), `"deleted":true`) {
		t.Errorf("no ended event recorded:\n%s", ev2)
	}
}
