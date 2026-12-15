package main

// `codeshow history|link|stop` against a real server in this process, with a scratch
// HOME/XDG world (never the real ones) and a stub clipboard.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/history"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
)

type histWorld struct {
	t                         *testing.T
	d, home, proj, other, url string
	key, clip                 string
	st                        *store.Store
	outputs                   []string
	extraEnv                  []string
}

func newHistWorld(t *testing.T) *histWorld {
	d, _ := filepath.EvalSymlinks(t.TempDir())
	w := &histWorld{t: t, d: d, home: filepath.Join(d, "home")}
	w.proj = filepath.Join(w.home, "src", "demo")
	w.other = filepath.Join(w.home, "src", "other")
	for _, p := range []string{filepath.Join(w.proj, "sub"), w.other, filepath.Join(w.home, ".config", "codeshow")} {
		os.MkdirAll(p, 0o755)
	}
	// This process writes the history the way the plugin would; the CLI reads the same files.
	t.Setenv("HOME", w.home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(w.home, ".local", "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(w.home, ".config"))

	st, err := store.Open(filepath.Join(d, "data"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ctx := context.Background()
	st.EnsureAdmin(ctx)
	w.key, _, _ = st.CreateKey(ctx, 1, "hist-test", []string{store.ScopePushLive}, nil)
	os.WriteFile(filepath.Join(w.home, ".config", "codeshow", "key"), []byte(w.key+"\n"), 0o600)
	w.st = st
	srv := server.New(server.Options{Store: st, Mode: "single", Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil))})
	ts := httptest.NewServer(srv.Handler(false))
	t.Cleanup(ts.Close)
	w.url = ts.URL

	w.clip = filepath.Join(d, "clip")
	stub := filepath.Join(d, "clipwrite")
	os.WriteFile(stub, []byte("#!/bin/sh\ncat > "+w.clip+"\n"), 0o755)
	return w
}

func (w *histWorld) env() []string {
	var env []string
	for _, e := range os.Environ() {
		switch strings.SplitN(e, "=", 2)[0] {
		case "HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "CODESHOW_KEY", "CODESHOW_SERVER", "CODESHOW_USER_CONFIG",
			"CODESHOW_CONFIG", "CODESHOW_CLIPBOARD_WRITE":
			continue
		}
		env = append(env, e)
	}
	env = append(env, "HOME="+w.home, "XDG_CONFIG_HOME="+filepath.Join(w.home, ".config"),
		"XDG_STATE_HOME="+filepath.Join(w.home, ".local", "state"), "CODESHOW_SERVER="+w.url,
		"CODESHOW_CLIPBOARD_WRITE="+filepath.Join(w.d, "clipwrite"))
	return append(env, w.extraEnv...)
}

// run runs the CLI in dir; it returns stdout, stderr and the exit code.
func (w *histWorld) run(dir string, args ...string) (string, string, int) {
	w.t.Helper()
	cmd := exec.Command(binPath, args...)
	cmd.Env, cmd.Dir = w.env(), dir
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	code := 0
	if x, ok := err.(*exec.ExitError); ok {
		code = x.ExitCode()
	} else if err != nil {
		w.t.Fatal(err)
	}
	w.outputs = append(w.outputs, o.String(), e.String())
	return o.String(), e.String(), code
}

func (w *histWorld) session(title string, throwaway bool) string {
	ss, err := w.st.CreateSessionOpts(context.Background(), 1, title, throwaway)
	if err != nil {
		w.t.Fatal(err)
	}
	return ss.ID
}

func (w *histWorld) live(id string) string { return w.url + "/#live=" + id }

func ago(d time.Duration) string { return time.Now().Add(-d).UTC().Format(time.RFC3339) }

// noKey: the key appears in no output and no state file.
func (w *histWorld) noKey() {
	w.t.Helper()
	for _, o := range w.outputs {
		if strings.Contains(o, w.key) {
			w.t.Fatalf("the key was printed:\n%s", o)
		}
	}
	filepath.Walk(history.Dir(), func(p string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() {
			if b, _ := os.ReadFile(p); bytes.Contains(b, []byte(w.key)) {
				w.t.Fatalf("the key is in %s", p)
			}
			if fi.Mode().Perm() != 0o600 {
				w.t.Fatalf("%s mode %o", p, fi.Mode().Perm())
			}
		}
		return nil
	})
	if fi, err := os.Stat(history.Dir()); err == nil && fi.Mode().Perm() != 0o700 {
		w.t.Fatalf("state dir mode %o", fi.Mode().Perm())
	}
}

type histJSON struct {
	Time, Project, Root, Server, Session, Kind, Link, Source string
	OnServer                                                 *bool `json:"on_server"`
}

func TestHistoryMerge(t *testing.T) {
	w := newHistWorld(t)
	ctx := context.Background()
	liveID := w.session("demo", false)
	snapID := w.session("demo", false)
	upd, _ := w.st.EndSession(ctx, snapID)
	frozen := w.url + "/#s=" + upd.Final
	goneID := w.session("demo", false)
	w.st.DeleteSession(ctx, 1, goneID)
	laptopID := w.session("laptop-project", false) // shared from another computer: server only

	ev := []history.Event{
		{T: ago(5 * time.Hour), Event: "start", Server: w.url, Project: "demo", Root: w.proj, Session: snapID, Link: w.live(snapID)},
		{T: ago(4 * time.Hour), Event: "stop", Server: w.url, Session: snapID, FrozenLink: frozen},
		{T: ago(3 * time.Hour), Event: "start", Server: w.url, Project: "demo", Root: w.proj, Session: goneID, Link: w.live(goneID)},
		{T: ago(150 * time.Minute), Event: "start", Server: "https://elsewhere.test", Project: "other", Root: w.other, Session: "elsewhere1", Link: "https://elsewhere.test/#live=elsewhere1"},
		{T: ago(2 * time.Hour), Event: "start", Server: w.url, Project: "other", Root: w.other, Session: "tmp1", Throwaway: true, Link: w.live("tmp1")},
		{T: ago(110 * time.Minute), Event: "stop", Server: w.url, Session: "tmp1", Deleted: true},
		{T: ago(90 * time.Minute), Event: "start", Project: "other", Root: w.other, Session: "disc1", Discord: true},
		{T: ago(1 * time.Hour), Event: "start", Server: w.url, Project: "demo", Root: w.proj, Session: liveID, Link: w.live(liveID)},
	}
	for _, e := range ev {
		if err := history.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	history.SetActive(history.Share{Root: w.proj, Server: w.url, Session: liveID, Link: w.live(liveID), Title: "demo", Started: ago(time.Hour)})

	out, errOut, code := w.run(w.home, "history")
	t.Logf("codeshow history:\n%s", out)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if code != 0 || errOut != "" || len(lines) != 7 {
		t.Fatalf("exit %d, stderr %q, %d lines:\n%s", code, errOut, len(lines), out)
	}
	wantLines := []struct{ has []string }{
		{[]string{"laptop-project (from the server)", "live now", w.live(laptopID)}},
		{[]string{"demo", "live now", w.live(liveID)}},
		{[]string{"other", "Discord (no link)"}},
		{[]string{"other", "throwaway — deleted"}},
		{[]string{"other", "may have ended", "https://elsewhere.test/#live=elsewhere1"}},
		{[]string{"demo", "gone from the server"}},
		{[]string{"demo", "snapshot", frozen}},
	}
	for i, wl := range wantLines {
		for _, h := range wl.has {
			if !strings.Contains(lines[i], h) {
				t.Errorf("line %d %q lacks %q", i, lines[i], h)
			}
		}
	}
	if strings.Contains(lines[5], "http") {
		t.Errorf("a gone share still shows its link: %q", lines[5])
	}

	// --json: stable lowercase fields; on_server true/false/null; source.
	out, _, code = w.run(w.home, "hist", "--json")
	var js []histJSON
	if err := json.Unmarshal([]byte(out), &js); err != nil || code != 0 || len(js) != 7 {
		t.Fatalf("json %v (%d):\n%s", err, code, out)
	}
	for _, k := range []string{`"time"`, `"project"`, `"root"`, `"server"`, `"session"`, `"kind"`, `"link"`, `"on_server"`, `"source"`} {
		if !strings.Contains(out, k) {
			t.Fatalf("json lacks %s", k)
		}
	}
	byID := map[string]histJSON{}
	for _, j := range js {
		byID[j.Session] = j
	}
	chk := func(id, kind, source string, on *bool) {
		t.Helper()
		j := byID[id]
		if j.Kind != kind || j.Source != source || (on == nil) != (j.OnServer == nil) || (on != nil && *on != *j.OnServer) {
			t.Errorf("%s: %+v (on_server %v)", id, j, j.OnServer)
		}
	}
	yes, no := true, false
	chk(laptopID, "live", "server", &yes)
	chk(liveID, "live", "local", &yes)
	chk(snapID, "snapshot", "local", &yes)
	chk(goneID, "gone", "local", &no)
	chk("tmp1", "deleted", "local", &no)
	chk("elsewhere1", "unknown", "local", nil)
	chk("disc1", "discord", "local", nil)
	if byID[snapID].Link != frozen || byID[goneID].Link != "" || byID[snapID].Root != w.proj || byID[snapID].Server != w.url {
		t.Errorf("%+v %+v", byID[snapID], byID[goneID])
	}
	if _, err := time.Parse(time.RFC3339, byID[liveID].Time); err != nil || !strings.HasSuffix(byID[liveID].Time, "Z") {
		t.Errorf("time %q", byID[liveID].Time)
	}

	// The server ends a share behind our back: it shows as the snapshot the server made.
	upd2, _ := w.st.EndSession(ctx, liveID)
	out, _, _ = w.run(w.home, "history", "--json")
	json.Unmarshal([]byte(out), &js)
	if js[1].Session != liveID || js[1].Kind != "snapshot" || js[1].Link != w.url+"/#s="+upd2.Final {
		t.Errorf("after the server ended it: %+v", js[1])
	}

	// -n
	out, errOut, _ = w.run(w.home, "history", "-n", "2")
	if n := strings.Count(out, "\n"); n != 2 || !strings.Contains(errOut, "5 older") {
		t.Errorf("-n 2: %d lines, stderr %q", n, errOut)
	}
	out, _, _ = w.run(w.home, "history", "-n", "0")
	if strings.Count(out, "\n") != 7 {
		t.Errorf("-n 0:\n%s", out)
	}

	// --project: the root, a folder inside it, and a symlink to it; server-only shares have no root.
	link := filepath.Join(w.d, "demo-link")
	os.Symlink(w.proj, link)
	for _, p := range []string{w.proj, filepath.Join(w.proj, "sub"), link} {
		out, _, _ = w.run(w.home, "history", "--json", "--project", p)
		js = nil
		json.Unmarshal([]byte(out), &js)
		if len(js) != 3 {
			t.Errorf("--project %s: %d entries\n%s", p, len(js), out)
		}
		for _, j := range js {
			if j.Root != w.proj {
				t.Errorf("--project %s: %+v", p, j)
			}
		}
	}

	// The server is unreachable: a note on stderr, the local history only.
	w.extraEnv = []string{"CODESHOW_SERVER=http://127.0.0.1:1"}
	out, errOut, code = w.run(w.home, "history", "--json")
	js = nil
	json.Unmarshal([]byte(out), &js)
	if code != 0 || !strings.Contains(errOut, "could not check http://127.0.0.1:1") || strings.Count(errOut, "\n") != 1 || len(js) != 6 {
		t.Errorf("unreachable: %d %q %d entries", code, errOut, len(js))
	}
	for _, j := range js {
		if j.OnServer != nil || j.Source != "local" {
			t.Errorf("unchecked entry marked: %+v", j)
		}
	}
	w.extraEnv = nil

	// --clear empties the history, keeps the live share.
	out, _, code = w.run(w.home, "history", "--clear")
	if code != 0 || !strings.Contains(out, "cleared the local history") {
		t.Fatalf("--clear: %d %s", code, out)
	}
	if ev, _ := history.ReadEvents(); len(ev) != 0 {
		t.Fatalf("events left: %v", ev)
	}
	if act, _ := history.Active(); len(act) != 1 {
		t.Fatal("--clear touched active.json")
	}
	w.extraEnv = []string{"CODESHOW_SERVER="} // local only (config.toml has no server either)
	out, _, _ = w.run(w.home, "history", "--json")
	js = nil
	json.Unmarshal([]byte(out), &js)
	if len(js) != 1 || js[0].Session != liveID || js[0].Kind != "live" {
		t.Errorf("after --clear: %s", out)
	}
	w.noKey()
}

func TestLinkAndStop(t *testing.T) {
	w := newHistWorld(t)
	ctx := context.Background()

	if _, errOut, code := w.run(w.proj, "link"); code != 1 || !strings.Contains(errOut, "no link yet") {
		t.Fatalf("no history: %d %q", code, errOut)
	}
	if _, errOut, code := w.run(w.proj, "stop"); code != 1 || !strings.Contains(errOut, "no live share for") {
		t.Fatalf("stop with nothing: %d %q", code, errOut)
	}

	id := w.session("demo", false)
	history.Append(history.Event{Event: "start", Server: w.url, Project: "demo", Root: w.proj, Session: id, Link: w.live(id)})
	history.SetActive(history.Share{Root: w.proj, Server: w.url, Session: id, Link: w.live(id), Title: "demo"})

	// link: the live link, copied (stub clipboard) unless --print.
	out, errOut, code := w.run(filepath.Join(w.proj, "sub"), "link")
	clip, _ := os.ReadFile(w.clip)
	if code != 0 || out != w.live(id)+"\n" || string(clip) != w.live(id) || !strings.Contains(errOut, "demo · live now") ||
		!strings.Contains(errOut, "copied to the clipboard") {
		t.Fatalf("link: %d %q %q clip %q", code, out, errOut, clip)
	}
	os.Remove(w.clip)
	out, errOut, _ = w.run(w.proj, "link", "--print")
	if out != w.live(id)+"\n" || strings.Contains(errOut, "copied") {
		t.Fatalf("--print: %q %q", out, errOut)
	}
	if _, err := os.Stat(w.clip); err == nil {
		t.Fatal("--print copied")
	}

	// stop from the other project: nothing there, lists the live share of demo, exit 1.
	_, errOut, code = w.run(w.other, "stop")
	if code != 1 || !strings.Contains(errOut, "no live share for "+w.other) || !strings.Contains(errOut, "codeshow stop "+w.proj) {
		t.Fatalf("stop elsewhere: %d %q", code, errOut)
	}

	// stop (from a subfolder): frozen link, active cleared, stop event recorded.
	out, errOut, code = w.run(filepath.Join(w.proj, "sub"), "stop")
	ss, _ := w.st.GetSession(ctx, id)
	frozen := w.url + "/#s=" + ss.Final
	if code != 0 || ss.Ended == nil || out != frozen+"\n" || !strings.Contains(errOut, "stopped demo") {
		t.Fatalf("stop: %d %q %q", code, out, errOut)
	}
	if act, _ := history.Active(); len(act) != 0 {
		t.Fatal("still active", act)
	}
	if ev, _ := history.ReadEvents(); len(ev) != 2 || ev[1].Event != "stop" || ev[1].FrozenLink != frozen || ev[1].Session != id {
		t.Fatalf("events %+v", ev)
	}
	// link now: the frozen snapshot.
	if out, errOut, _ = w.run(w.proj, "link", "--print"); out != frozen+"\n" || !strings.Contains(errOut, "demo · snapshot") {
		t.Fatalf("link after stop: %q %q", out, errOut)
	}
	// Fallback: no link for the other project, the newest of any project, said so.
	out, errOut, code = w.run(w.other, "link", "--print")
	if code != 0 || out != frozen+"\n" || !strings.Contains(errOut, "another project") {
		t.Fatalf("fallback: %d %q %q", code, out, errOut)
	}

	// Throwaway: stopping deletes it.
	tmp := w.session("other", true)
	history.Append(history.Event{Event: "start", Server: w.url, Project: "other", Root: w.other, Session: tmp, Throwaway: true, Link: w.live(tmp)})
	history.SetActive(history.Share{Root: w.other, Server: w.url, Session: tmp, Link: w.live(tmp), Title: "other", Throwaway: true})
	out, errOut, code = w.run(w.other, "stop")
	if code != 0 || out != "deleted\n" || !strings.Contains(errOut, "throwaway") {
		t.Fatalf("stop throwaway: %d %q %q", code, out, errOut)
	}
	if _, err := w.st.GetSession(ctx, tmp); err == nil {
		t.Fatal("throwaway still on the server")
	}
	ev, _ := history.ReadEvents()
	if l := ev[len(ev)-1]; l.Event != "stop" || !l.Deleted || l.Session != tmp {
		t.Fatalf("%+v", l)
	}
	// link for "other" now falls back (its share is deleted).
	if _, errOut, _ = w.run(w.other, "link", "--print"); !strings.Contains(errOut, "another project") {
		t.Fatalf("link to a deleted share: %q", errOut)
	}

	// Already gone on the server: cleared from the live shares, said so.
	gone := w.session("demo", false)
	w.st.DeleteSession(ctx, 1, gone)
	history.SetActive(history.Share{Root: w.proj, Server: w.url, Session: gone, Link: w.live(gone), Title: "demo"})
	out, _, code = w.run(w.proj, "stop")
	if code != 0 || !strings.Contains(out, "already ended") {
		t.Fatalf("stop gone: %d %q", code, out)
	}
	if act, _ := history.Active(); len(act) != 0 {
		t.Fatal("gone share still active")
	}
	// Already ended (by the server's idle timeout): the frozen link, cleared.
	ended := w.session("demo", false)
	upd, _ := w.st.EndSession(ctx, ended)
	history.SetActive(history.Share{Root: w.proj, Server: w.url, Session: ended, Link: w.live(ended), Title: "demo"})
	if out, _, code = w.run(w.proj, "stop"); code != 0 || out != w.url+"/#s="+upd.Final+"\n" {
		t.Fatalf("stop ended: %d %q", code, out)
	}

	// A key the server refuses: an error that never shows the key, and the share stays live.
	live := w.session("demo", false)
	history.SetActive(history.Share{Root: w.proj, Server: w.url, Session: live, Link: w.live(live), Title: "demo"})
	w.extraEnv = []string{"CODESHOW_KEY=cs_wrong_key_0123456789"}
	_, errOut, code = w.run(w.proj, "stop")
	if code != 1 || !strings.Contains(errOut, "still recorded as live") || strings.Contains(errOut, "cs_wrong_key") {
		t.Fatalf("bad key: %d %q", code, errOut)
	}
	if act, _ := history.Active(); len(act) != 1 {
		t.Fatal("a refused stop removed the share")
	}
	w.extraEnv = nil

	// A live share the server deleted while Neovim was closed (throwaway idle timeout): link
	// never hands it out as live.
	history.RemoveActive(live)
	reaped := w.session("demo", true)
	history.SetActive(history.Share{Root: w.proj, Server: w.url, Session: reaped, Link: w.live(reaped), Title: "demo", Throwaway: true})
	w.st.DeleteSession(ctx, 1, reaped)
	if out, errOut, _ = w.run(w.proj, "link", "--print"); strings.Contains(out, reaped) || strings.Contains(errOut, "live now") {
		t.Fatalf("link offered a deleted share: %q %q", out, errOut)
	}
	history.RemoveActive(reaped)

	// A share on another server than the configured one: stop refuses and the key is never
	// sent there.
	var hits atomic.Int32
	elsewhere := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		rw.WriteHeader(500)
	}))
	defer elsewhere.Close()
	history.SetActive(history.Share{Root: w.proj, Server: elsewhere.URL, Session: "s0123456789abcdefghijklmno", Link: elsewhere.URL + "/#live=x", Title: "demo"})
	_, errOut, code = w.run(w.proj, "stop")
	if code != 1 || !strings.Contains(errOut, "not stopped") || hits.Load() != 0 {
		t.Fatalf("stop on another server: %d %q, %d requests there", code, errOut, hits.Load())
	}
	history.RemoveActive("s0123456789abcdefghijklmno")

	// `end` is still the operator command (it is not `stop`).
	if _, errOut, _ := w.run(w.proj, "end", "-h"); !strings.Contains(errOut, "-server") {
		t.Fatalf("end -h: %q", errOut)
	}
	w.noKey()
}
