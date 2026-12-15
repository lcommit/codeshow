package history

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func scratch(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("XDG_STATE_HOME", filepath.Join(d, "state"))
	return filepath.Join(d, "state", "codeshow")
}

func TestDir(t *testing.T) {
	d := t.TempDir()
	t.Setenv("HOME", d)
	t.Setenv("XDG_STATE_HOME", filepath.Join(d, "x"))
	if runtime.GOOS != "windows" && Dir() != filepath.Join(d, "x", "codeshow") {
		t.Fatal(Dir())
	}
	t.Setenv("XDG_STATE_HOME", "relative/state") // not absolute: ignored
	if runtime.GOOS != "windows" && Dir() != filepath.Join(d, ".local", "state", "codeshow") {
		t.Fatal(Dir())
	}
	t.Setenv("XDG_STATE_HOME", "")
	if runtime.GOOS != "windows" && Dir() != filepath.Join(d, ".local", "state", "codeshow") {
		t.Fatal(Dir())
	}
}

func mode(t *testing.T, p string) os.FileMode {
	t.Helper()
	st, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return st.Mode().Perm()
}

func TestPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no unix modes")
	}
	dir := scratch(t)
	if err := Append(Event{Event: EventStart, Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	if err := SetActive(Share{Root: "/p", Server: "https://x.test/", Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	if m := mode(t, dir); m != 0o700 {
		t.Fatalf("dir mode %o", m)
	}
	for _, f := range []string{HistoryFile(), ActiveFile()} {
		if m := mode(t, f); m != 0o600 {
			t.Fatalf("%s mode %o", f, m)
		}
	}
	// A folder or file created too open (e.g. by an older version) is tightened.
	os.Chmod(dir, 0o755)
	os.Chmod(HistoryFile(), 0o644)
	if err := Append(Event{Event: EventStop, Session: "s1"}); err != nil {
		t.Fatal(err)
	}
	if mode(t, dir) != 0o700 || mode(t, HistoryFile()) != 0o600 {
		t.Fatal("modes not tightened")
	}
	for i := 0; i < MaxLines+5; i++ { // the trimmed rewrite is 0600 too
		Append(Event{Event: EventStart, Session: fmt.Sprint(i)})
	}
	if mode(t, HistoryFile()) != 0o600 {
		t.Fatal("trimmed file mode")
	}
	if err := Clear(); err != nil || mode(t, HistoryFile()) != 0o600 {
		t.Fatal("cleared file mode", err)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".*tmp*")); len(left) > 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestAppendReadSkipsBadLines(t *testing.T) {
	scratch(t)
	if err := Append(Event{Event: EventStart, Session: "a", Server: "https://x.test/", Project: "demo"}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.OpenFile(HistoryFile(), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("not json\n{\"v\":1,\"event\":\"stop\",\"session\":\"a\",\"frozen_link\":\"F\",\"future_field\":{\"x\":1}}\n\n{\"v\":1}\n[1,2]\n{\"event\":\"start\",\"sess")
	f.Close()
	if err := Append(Event{Event: EventStart, Session: "b"}); err != nil {
		t.Fatal(err)
	}
	ev, err := ReadEvents()
	if err != nil {
		t.Fatal(err)
	}
	// The truncated line ends up glued to "b"'s line, so both are lost; the rest survive.
	if len(ev) != 2 || ev[0].Session != "a" || ev[0].V != 1 || ev[0].Server != "https://x.test" || ev[0].Time().IsZero() ||
		ev[1].Event != EventStop || ev[1].FrozenLink != "F" {
		t.Fatalf("%+v", ev)
	}
}

func TestTrim(t *testing.T) {
	scratch(t)
	for i := 0; i < MaxLines+37; i++ {
		if err := Append(Event{Event: EventStart, Session: fmt.Sprintf("s%04d", i)}); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(HistoryFile())
	if n := strings.Count(string(b), "\n"); n != MaxLines {
		t.Fatalf("%d lines", n)
	}
	ev, _ := ReadEvents()
	if len(ev) != MaxLines || ev[0].Session != "s0037" || ev[len(ev)-1].Session != fmt.Sprintf("s%04d", MaxLines+36) {
		t.Fatalf("kept %d: %s … %s", len(ev), ev[0].Session, ev[len(ev)-1].Session)
	}
}

func TestClearKeepsActive(t *testing.T) {
	scratch(t)
	if err := Clear(); err != nil { // nothing yet: fine
		t.Fatal(err)
	}
	Append(Event{Event: EventStart, Session: "a"})
	SetActive(Share{Root: "/p", Server: "s", Session: "a", Link: "L"})
	if err := Clear(); err != nil {
		t.Fatal(err)
	}
	ev, _ := ReadEvents()
	act, _ := Active()
	if len(ev) != 0 || len(act) != 1 {
		t.Fatal(ev, act)
	}
	if es := Entries(ev, act); len(es) != 1 || es[0].Kind != KindLive || es[0].Link != "L" {
		t.Fatalf("%+v", es)
	}
}

func TestActive(t *testing.T) {
	scratch(t)
	if l, err := Active(); err != nil || l != nil {
		t.Fatal(l, err)
	}
	SetActive(Share{Root: "/p/a", Server: "https://x.test/", Session: "1", Title: "a"})
	SetActive(Share{Root: "/p/b", Server: "https://x.test", Session: "2"})
	SetActive(Share{Root: "/p/a/", Server: "https://x.test", Session: "3"}) // same root: replaces 1
	l, _ := Active()
	if len(l) != 2 || l[0].Session != "2" || l[1].Session != "3" || l[1].Server != "https://x.test" || l[1].Started == "" {
		t.Fatalf("%+v", l)
	}
	// Fields written by a newer plugin survive a rewrite by this version.
	b, _ := os.ReadFile(ActiveFile())
	os.WriteFile(ActiveFile(), []byte(strings.Replace(string(b), `"session": "2"`, `"session": "2", "future": [1]`, 1)), 0o600)
	if ok, err := RemoveActive("3"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, _ := RemoveActive("nope"); ok {
		t.Fatal("removed a missing share")
	}
	b, _ = os.ReadFile(ActiveFile())
	if !strings.Contains(string(b), `"future"`) || strings.Contains(string(b), `"3"`) || !strings.Contains(string(b), `"v": 1`) {
		t.Fatal(string(b))
	}
	os.WriteFile(ActiveFile(), []byte("{broken"), 0o600)
	if _, err := Active(); err == nil {
		t.Fatal("broken active.json accepted")
	}
}

func at(min int) string {
	return time.Date(2026, 12, 15, 17, min, 0, 0, time.UTC).Format(time.RFC3339)
}

func TestEntries(t *testing.T) {
	ev := []Event{
		{V: 1, T: at(0), Event: EventStart, Session: "snap", Project: "demo", Root: "/p/demo", Server: "S", Link: "S#live=snap"},
		{V: 1, T: at(5), Event: EventStop, Session: "snap", FrozenLink: "S#s=F"},
		{V: 1, T: at(1), Event: EventStart, Session: "tmp", Project: "demo", Root: "/p/demo", Server: "S", Link: "S#live=tmp", Throwaway: true},
		{V: 1, T: at(2), Event: EventStop, Session: "tmp", Deleted: true},
		{V: 1, T: at(3), Event: EventStart, Session: "disc", Project: "demo", Discord: true},
		{V: 1, T: at(4), Event: EventStart, Session: "idle", Project: "other", Root: "/p/other", Server: "S", Link: "S#live=idle"},
		{V: 1, T: at(30), Event: EventEnded, Session: "idle", Reason: "idle timeout"},
		{V: 1, T: at(6), Event: EventStart, Session: "unk", Root: "/p/third", Server: "S", Link: "S#live=unk"},
		{V: 1, T: at(7), Event: EventStart, Session: "live", Project: "demo", Root: "/p/demo", Server: "S", Link: "S#live=live"},
		{V: 1, T: at(8), Event: EventStart, Session: "tmpend", Project: "x", Server: "S", Throwaway: true},
		{V: 1, T: at(9), Event: EventEnded, Session: "tmpend", Reason: "idle timeout", Deleted: true},
		{V: 1, T: at(10), Event: EventStop, Session: "orphan", FrozenLink: "S#s=O", Project: "old"}, // its start was trimmed
		{V: 1, Event: EventStop, FrozenLink: "nowhere"},                                             // no session: ignored
	}
	act := []Share{
		{Root: "/p/demo", Server: "S", Session: "live", Link: "S#live=live", Title: "demo", Started: at(7)},
		{Root: "/p/new", Server: "S", Session: "nohist", Link: "S#live=nohist", Title: "new", Started: at(11)},
	}
	es := Entries(ev, act)
	want := []struct{ session, kind, link, project string }{
		{"nohist", KindLive, "S#live=nohist", "new"},
		{"orphan", KindSnapshot, "S#s=O", "old"},
		{"tmpend", KindDeleted, "", "x"},
		{"live", KindLive, "S#live=live", "demo"},
		{"unk", KindUnknown, "S#live=unk", "third"},
		{"idle", KindEnded, "", "other"},
		{"disc", KindDiscord, "", "demo"},
		{"tmp", KindDeleted, "", "demo"},
		{"snap", KindSnapshot, "S#s=F", "demo"},
	}
	if len(es) != len(want) {
		t.Fatalf("%d entries: %+v", len(es), es)
	}
	for i, w := range want {
		e := es[i]
		if e.Session != w.session || e.Kind != w.kind || e.Link != w.link || e.Project != w.project {
			t.Errorf("%d: got %s %s %q %q, want %+v", i, e.Session, e.Kind, e.Link, e.Project, w)
		}
	}
	if es[5].Reason != "idle timeout" || !es[8].Time.Equal(time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)) || es[8].Live != "S#live=snap" {
		t.Fatalf("%+v %+v", es[5], es[8])
	}
	if len(Entries(nil, nil)) != 0 {
		t.Fatal("entries from nothing")
	}
}

func TestContains(t *testing.T) {
	d, _ := filepath.EvalSymlinks(t.TempDir())
	root := filepath.Join(d, "proj")
	os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	os.MkdirAll(filepath.Join(d, "projx"), 0o755)
	link := filepath.Join(d, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Skip(err)
	}
	for _, c := range []struct {
		dir  string
		want bool
	}{{root, true}, {filepath.Join(root, "sub"), true}, {link, true}, {filepath.Join(link, "sub"), true},
		{filepath.Join(d, "projx"), false}, {d, false}} {
		if got := Contains(root, c.dir); got != c.want {
			t.Errorf("Contains(%s, %s) = %v", root, c.dir, got)
		}
	}
	if !Contains(link, root) || Contains("", root) {
		t.Error("symlinked root / empty root")
	}
}
