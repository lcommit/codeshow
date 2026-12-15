package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type historyRun struct {
	Passes         int      `json:"passes"`
	Fails          []string `json:"fails"`
	Notes          []string `json:"notes"`
	Session        string   `json:"session"`
	Link           string   `json:"link"`
	MsToLive       int      `json:"ms_to_live"`
	Frozen         string   `json:"frozen"`
	Throwaway      string   `json:"throwaway_session"`
	Session3       string   `json:"session3"`
	FrameLink      string   `json:"frame_link"`
	AppendMs       float64  `json:"append_ms"`
	MaxGapMs       float64  `json:"max_gap_ms"`
	FrameHistory   []string `json:"frame_history"`
	HistoryLines   []string `json:"history_lines"`
	stdout, stderr string
}

func liveJSON(t *testing.T, base, id string) (int, map[string]any) {
	t.Helper()
	r, err := http.Get(base + "/live/" + id + "/live.json")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	m := map[string]any{}
	json.NewDecoder(r.Body).Decode(&m)
	return r.StatusCode, m
}

// TestPluginHistory drives the plugin in real headless Neovims (started normally, so the plugin
// loads and VimEnter fires) against real codeshow servers: local history, :Codeshow link and
// :Codeshow history, and shares that outlive Neovim (quit → reopen → same link, edits made while
// closed sent, a token held back; a second Neovim in the project; :Codeshow stop from another
// Neovim; a throwaway share survives quitting and is deleted by stop or the idle timeout; a share
// ended on the server is forgotten with one notice; the viewer is told the editor is closed at
// once on quit, and within ~60 s after a crash).
func TestPluginHistory(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("curl not installed")
	}
	repo, _ := filepath.Abs("../..")
	tmp, _ := filepath.EvalSymlinks(t.TempDir())
	bin := filepath.Join(tmp, "bin", "codeshow")
	if b, err := exec.Command("go", "build", "-o", bin, "../../cmd/codeshow").CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, b)
	}
	home := filepath.Join(tmp, "home")
	tmpdir := filepath.Join(tmp, "tmpdir")
	flags := filepath.Join(tmp, "flags")
	for _, d := range []string{home, tmpdir, flags, filepath.Join(home, ".local/state/nvim")} {
		os.MkdirAll(d, 0o700)
	}
	var base []string
	for _, e := range os.Environ() {
		switch strings.SplitN(e, "=", 2)[0] {
		case "HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "TMPDIR", "PATH",
			"CODESHOW_KEY", "CODESHOW_SERVER", "CODESHOW_CONFIG", "CODESHOW_DATA", "CODESHOW_LISTEN", "NVIM_APPNAME", "NVIM_LOG_FILE", "NVIM",
			"WAYLAND_DISPLAY", "DISPLAY":
			continue
		}
		base = append(base, e)
	}
	stateHome := filepath.Join(home, ".local/state")
	base = append(base, "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"),
		"XDG_DATA_HOME="+filepath.Join(home, ".local/share"), "XDG_STATE_HOME="+stateHome,
		"XDG_CACHE_HOME="+filepath.Join(home, ".cache"), "TMPDIR="+tmpdir+"/",
		"NVIM_LOG_FILE="+filepath.Join(home, ".local/state/nvim/log"),
		"PATH="+filepath.Dir(bin)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"CODESHOW_CAPTURE_FAKE=none", "CODESHOW_CLIPBOARD_READ=/bin/false", "CODESHOW_CLIPBOARD_CLEAR=/bin/false",
		"CODESHOW_BROWSER=/bin/false", "CODESHOW_SERVICE_CMD=/bin/false", "CODESHOW_PLUGIN_SITE="+filepath.Join(tmp, "nosite"))
	srvA := startServer(t, bin, filepath.Join(tmp, "srvA"), "[throwaway]\nanonymous = true\n", base)
	srvB := startServer(t, bin, filepath.Join(tmp, "srvB"), "[throwaway]\nanonymous = true\nidle_timeout = \"2s\"\n", base)

	src := filepath.Join(home, "src")
	proj := func(name string, files map[string]string) string {
		p := filepath.Join(src, name)
		for rel, body := range files {
			os.MkdirAll(filepath.Dir(filepath.Join(p, rel)), 0o755)
			os.WriteFile(filepath.Join(p, rel), []byte(body), 0o644)
		}
		return p
	}
	// Non-git folders, like the owner's (`nvim main.c`).
	p1 := proj("raytracer", map[string]string{"main.c": "int main(void) {\n  return 0;\n}\n"})
	proj("scratchpad", map[string]string{"t.c": "int t;\n"})
	p3 := proj("blog", map[string]string{"a.c": "int a;\n", "b.c": "int b;\n"})
	p4 := proj("sandbox", map[string]string{"i.c": "int i;\n"})
	p5 := proj("chess", map[string]string{"c.c": "int c;\n\nint d;\n"})
	elsewhere := filepath.Join(home, "elsewhere")
	os.MkdirAll(elsewhere, 0o755)
	cfgDir := filepath.Join(home, ".config", "codeshow")
	os.MkdirAll(cfgDir, 0o700)
	os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(fmt.Sprintf(
		"server = %q\nkeep_snapshot = true\n[[project]]\npath = %q\nonly = []\nexclude = []\nshare = []\nauto_start = false\n", srvA.URL, p1)), 0o600)

	var outputs []string
	run := func(mode, dir, file string, srv *scratchServer, extra ...string) (historyRun, *exec.Cmd) {
		t.Helper()
		out := filepath.Join(tmp, "out-"+mode+".json")
		os.Remove(out)
		args := []string{"--headless", "--clean", "--cmd", "set rtp^=" + repo, "-c", "luafile " + filepath.Join(repo, "test/plugin/history.lua")}
		if file != "" {
			args = append(args, file)
		}
		cmd := exec.Command(nvim, args...)
		cmd.Dir = dir
		cmd.Env = append(append(append([]string{}, base...), "CS_MODE="+mode, "CS_OUT="+out, "CS_SERVER="+srv.URL,
			"CODESHOW_SERVER="+srv.URL, "CODESHOW_KEY="+srv.Key, "CS_FLAGS="+flags), extra...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if mode == "crash-start" {
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 300; i++ {
				if _, err := os.Stat(out); err == nil {
					break
				}
				time.Sleep(100 * time.Millisecond)
			}
		} else if err := cmd.Run(); err != nil {
			t.Fatalf("nvim %s: %v\n%s\n%s", mode, err, stdout.String(), stderr.String())
		}
		var r historyRun
		b, err := os.ReadFile(out)
		if err != nil {
			t.Fatalf("nvim %s wrote no result:\n%s\n%s", mode, stdout.String(), stderr.String())
		}
		if err := json.Unmarshal(b, &r); err != nil {
			t.Fatalf("nvim %s: %v %s", mode, err, b)
		}
		r.stdout, r.stderr = stdout.String(), stderr.String()
		outputs = append(outputs, string(b), r.stdout, r.stderr)
		passes += r.Passes
		for _, f := range r.Fails {
			t.Errorf("%s", f)
		}
		return r, cmd
	}

	// 1. Start (non-git, keyed, keep_snapshot), edit, quit.
	start, _ := run("start", p1, filepath.Join(p1, "main.c"), srvA)
	t.Logf("start → live in %d ms (non-git folder, keyed, keep_snapshot = true)", start.MsToLive)
	if start.Session == "" {
		t.Fatal("no session")
	}
	// Quitting did not end the share; viewers are told the editor is closed, with no cursor.
	code, lj := liveJSON(t, srvA.URL, start.Session)
	if code != 200 || lj["ended"] != false || lj["editor"] != "closed" || lj["cursor"] != nil {
		t.Errorf("after quitting: %d %v", code, lj)
	}
	// Edits while Neovim is closed, including a token in a new file.
	tok := "ghp_" + randomAlnum(36)
	os.WriteFile(filepath.Join(p1, "main.c"), []byte("int main(void) {\n  return 1; // EDITED_WHILE_CLOSED\n}\n"), 0o644)
	os.WriteFile(filepath.Join(p1, "config.py"), []byte("# settings\nTOKEN = \""+tok+"\"\n"), 0o644)

	// 2. Reopen: resumed, same link. A second Neovim in the same project meanwhile.
	resumeEnv := []string{"CS_LINK=" + start.Link, "CS_SESSION=" + start.Session}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 600; i++ {
			if _, err := os.Stat(filepath.Join(flags, "resumed")); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		run("twin", p1, filepath.Join(p1, "main.c"), srvA, resumeEnv...)
		os.WriteFile(filepath.Join(flags, "twin-done"), []byte("1"), 0o600)
	}()
	run("resume", p1, filepath.Join(p1, "main.c"), srvA, resumeEnv...)
	<-done

	// 3. Another folder: :Codeshow link from history, :Codeshow stop ends raytracer, a throwaway share.
	els, _ := run("elsewhere", elsewhere, "", srvA, resumeEnv...)
	t.Logf(":Codeshow history (snapshot):\n%s", strings.Join(els.HistoryLines, "\n"))
	if code, lj := liveJSON(t, srvA.URL, start.Session); code != 200 || lj["ended"] != true {
		t.Errorf("raytracer not ended by :Codeshow stop elsewhere: %d %v", code, lj)
	}
	if els.Throwaway == "" {
		t.Fatal("no throwaway session")
	}
	if code, lj := liveJSON(t, srvA.URL, els.Throwaway); code != 200 || lj["editor"] != "closed" {
		t.Errorf("throwaway share after quitting: %d %v (want live, editor closed)", code, lj)
	}

	// 4. Reopen scratchpad: the throwaway share resumes; :Codeshow stop deletes it. Then blog.
	ts, _ := run("throwaway-stop", filepath.Join(src, "scratchpad"), filepath.Join(src, "scratchpad", "t.c"), srvA, "CS_SESSION="+els.Throwaway)
	t.Logf(":Codeshow history (throwaway deleted):\n%s", strings.Join(ts.HistoryLines, "\n"))
	if code, _ := liveJSON(t, srvA.URL, els.Throwaway); code != 404 {
		t.Errorf("throwaway share still answers after stop: %d", code)
	}
	// 5. The server ends blog's share while Neovim is closed (another computer, the dashboard).
	req, _ := http.NewRequest("POST", srvA.URL+"/api/v1/sessions/"+ts.Session3+"/end", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer "+srvA.Key)
	if r, err := http.DefaultClient.Do(req); err != nil || r.StatusCode != 200 {
		t.Fatalf("end blog: %v %v", r, err)
	}
	run("ended-resume", p3, filepath.Join(p3, "a.c"), srvA, "CS_SESSION="+ts.Session3)

	// 6. A throwaway share on a server with a 2 s idle timeout: gone while Neovim was closed.
	idle, _ := run("idle-start", p4, filepath.Join(p4, "i.c"), srvB)
	time.Sleep(5 * time.Second)
	if code, _ := liveJSON(t, srvB.URL, idle.Session); code != 404 {
		t.Errorf("idle throwaway share not deleted by the server: %d", code)
	}
	run("idle-resume", p4, filepath.Join(p4, "i.c"), srvB)

	// 7. Neovim killed (no goodbye): viewers are told within ~60 s; reopening brings it back.
	crash, cmd := run("crash-start", p5, filepath.Join(p5, "c.c"), srvA)
	cmd.Process.Kill()
	cmd.Wait()
	killed := time.Now()
	if _, lj := liveJSON(t, srvA.URL, crash.Session); lj["editor"] != nil {
		t.Errorf("closed before the timeout: %v", lj)
	}
	var closedAfter time.Duration
	for time.Since(killed) < 90*time.Second {
		if _, lj := liveJSON(t, srvA.URL, crash.Session); lj["editor"] == "closed" && lj["cursor"] == nil {
			closedAfter = time.Since(killed)
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Logf("after a crash, viewers were told the editor is closed after %.1f s", closedAfter.Seconds())
	if closedAfter == 0 || closedAfter > 85*time.Second {
		ps, _ := exec.Command("pgrep", "-fl", "history.lua").CombinedOutput()
		var lines []string
		for _, l := range strings.Split(srvA.log.String(), "\n") {
			if strings.Contains(l, crash.Session) {
				lines = append(lines, l)
			}
		}
		t.Errorf("crash: editor not shown closed within 85 s\nprocesses: %s\nserver log:\n%s", ps, strings.Join(lines, "\n"))
	}
	run("crash-resume", p5, filepath.Join(p5, "c.c"), srvA, "CS_SESSION="+crash.Session)

	// The history file is bounded and writing it never stalls the editor (its own state folder).
	trim, _ := run("trim", elsewhere, "", srvA, "XDG_STATE_HOME="+filepath.Join(tmp, "state-trim"))
	t.Logf("trim: 1200 appends queued in %.1f ms; max event-loop gap %.1f ms", trim.AppendMs, trim.MaxGapMs)

	// The state files: 0600, never a key or a token, never file contents.
	stateDir := filepath.Join(stateHome, "codeshow")
	for _, name := range []string{"history.jsonl", "active.json"} {
		fi, err := os.Stat(filepath.Join(stateDir, name))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %o", name, fi.Mode().Perm())
		}
	}
	if fi, err := os.Stat(stateDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("state dir: %v %v", fi, err)
	}
	needles := [][]byte{[]byte(srvA.Key), []byte(srvB.Key), []byte("cs_live_"), []byte(tok), []byte("EDITED_WHILE_CLOSED"), []byte("TWIN_EDIT")}
	if hits := scanFor([]string{stateDir}, needles, nil); len(hits) > 0 {
		t.Errorf("state files:\n%s", strings.Join(hits, "\n"))
	}
	// The held token never reached the server; heartbeats never tripped a rate limit.
	if hits := scanFor([]string{srvA.Data}, [][]byte{[]byte(tok)}, nil); len(hits) > 0 {
		t.Errorf("the held token reached the server:\n%s", strings.Join(hits, "\n"))
	}
	for _, s := range []*scratchServer{srvA, srvB} {
		if strings.Contains(s.log.String(), "status=429") {
			t.Errorf("server %s answered 429 (rate limit):\n%s", s.URL, s.log)
		}
		if strings.Contains(s.log.String(), s.Key) {
			t.Errorf("server %s logged the key", s.URL)
		}
	}
	for _, o := range outputs {
		if strings.Contains(o, srvA.Key) || strings.Contains(o, tok) {
			t.Errorf("a key or token in Neovim's output")
			break
		}
	}
	// The codeshow program reads what the plugin wrote (and merges the server's own list).
	cli := func(args ...string) (string, string, int) {
		cmd := exec.Command(bin, args...)
		cmd.Dir = p5
		cmd.Env = append(append([]string{}, base...), "CODESHOW_SERVER="+srvA.URL, "CODESHOW_KEY="+srvA.Key, "CODESHOW_CLIPBOARD_WRITE=/bin/false")
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		err := cmd.Run()
		code := 0
		if ee, ok := err.(*exec.ExitError); ok {
			code = ee.ExitCode()
		}
		return so.String(), se.String(), code
	}
	hout, herr, hcode := cli("history")
	t.Logf("codeshow history:\n%s%s", hout, herr)
	for _, want := range []string{"chess", "sandbox", "blog", "scratchpad", "raytracer", "snapshot", "throwaway — deleted", "#s="} {
		if !strings.Contains(hout, want) {
			t.Errorf("codeshow history lacks %q (exit %d)", want, hcode)
		}
	}
	jout, _, _ := cli("history", "--json", "-n", "0")
	var rows []map[string]any
	if err := json.Unmarshal([]byte(jout), &rows); err != nil || len(rows) != 5 {
		t.Errorf("codeshow history --json: %v %d rows\n%s", err, len(rows), jout)
	} else if rows[0]["project"] != "chess" || rows[0]["kind"] != "snapshot" || rows[0]["on_server"] != true {
		t.Errorf("newest row: %v", rows[0])
	}
	lout, lerr, _ := cli("link", "--print")
	if !strings.Contains(lout, "#s=") || !strings.Contains(lerr, "chess") {
		t.Errorf("codeshow link --print in chess: %q %q", lout, lerr)
	}
	for _, o := range []string{hout, herr, jout, lout, lerr} {
		if strings.Contains(o, srvA.Key) {
			t.Error("a key in codeshow's output")
		}
	}
	if os.Getenv("CODESHOW_WRITE_SCREENS") == "1" {
		// The landing page's "Find it again" frames (site/build.mjs neutralises addresses and folders).
		os.WriteFile(filepath.Join(repo, "docs/screens/history-cli.txt"), []byte("$ codeshow history\n"+hout), 0o644)
		frame := []string{":Codeshow link", els.FrameLink, ":Codeshow history"}
		for _, l := range ts.FrameHistory {
			frame = append(frame, "  "+l)
		}
		os.WriteFile(filepath.Join(repo, "docs/screens/history-nvim.txt"), []byte(strings.Join(frame, "\n")+"\n"), 0o644)
	} else {
		t.Log("set CODESHOW_WRITE_SCREENS=1 to regenerate docs/screens/history-{nvim,cli}.txt")
	}
	b, _ := os.ReadFile(filepath.Join(stateDir, "history.jsonl"))
	t.Logf("history.jsonl (%d lines):\n%s", bytes.Count(b, []byte("\n")), b)
	t.Logf("lua checks passed: %d", passes)
}

var passes int

func randomAlnum(n int) string {
	const set = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, n)
	r := uint64(time.Now().UnixNano())
	for i := range b {
		r ^= r << 13
		r ^= r >> 7
		r ^= r << 17
		b[i] = set[r%uint64(len(set))]
	}
	return string(b)
}
