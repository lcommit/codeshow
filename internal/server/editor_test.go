package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// liveState reads live.json as a map (no long-poll).
func (e *env) liveState(id string) map[string]any {
	e.t.Helper()
	code, b, _ := e.get("/live/" + id + "/live.json")
	if code != 200 {
		e.t.Fatalf("live.json: %d %s", code, b)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		e.t.Fatal(err)
	}
	return m
}

func TestEditorPresence(t *testing.T) {
	e := newEnv(t)
	_, s := e.do("POST", "/api/v1/sessions", e.key, map[string]any{"title": "p"})
	id := s["id"].(string)
	a, b := "editor-aaaa", "editor-bbbb"
	if code, _ := e.do("PUT", "/api/v1/sessions/"+id+"/cursor", e.key, map[string]any{"file": "main.go", "line": 3}); code != 200 {
		t.Fatal("cursor", code)
	}
	// An untracked session (no heartbeat yet, e.g. an older plugin) never looks closed.
	e.srv.CheckEditors(context.Background(), time.Now().Add(time.Hour))
	if st := e.liveState(id); st["editor"] != nil || st["cursor"] == nil {
		t.Fatalf("untracked: %v", st)
	}
	// Heartbeat: open, nothing changes for viewers.
	if code, out := e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": a, "open": true}); code != 200 {
		t.Fatal("heartbeat", code, out)
	}
	seq0 := e.liveState(id)["seq"].(float64)
	// A second Neovim in the same project.
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": b, "open": true})
	// One of the two quits: still open.
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": a, "open": false})
	if st := e.liveState(id); st["editor"] != nil || st["seq"].(float64) != seq0 {
		t.Fatalf("one editor left: %v", st)
	}
	// A viewer waiting on a long-poll is woken by the last one leaving.
	got := make(chan map[string]any, 1)
	go func() {
		code, body, _ := e.get("/live/" + id + "/live.json?after=" + jsonNum(seq0) + "&wait=10")
		m := map[string]any{"_code": code}
		_ = json.Unmarshal(body, &m)
		got <- m
	}()
	time.Sleep(100 * time.Millisecond)
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": b, "open": false})
	select {
	case st := <-got:
		if st["editor"] != "closed" || st["cursor"] != nil || st["seq"].(float64) <= seq0 {
			t.Fatalf("woken viewer: %v", st)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("long-poll not woken by the editor closing")
	}
	// A fresh viewer gets no cursor either (the stored one is forgotten), even after a restart.
	if st := e.liveState(id); st["editor"] != "closed" || st["cursor"] != nil {
		t.Fatalf("fresh viewer: %v", st)
	}
	if ss, _ := e.st.GetSession(context.Background(), id); ss.Cursor != nil {
		t.Fatalf("cursor still stored: %+v", ss.Cursor)
	}
	// A cursor pushed while closed stays hidden until the editor says it is back.
	e.do("PUT", "/api/v1/sessions/"+id+"/cursor", e.key, map[string]any{"file": "lib.go", "line": 9})
	if st := e.liveState(id); st["cursor"] != nil {
		t.Fatalf("cursor while closed: %v", st)
	}
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": a, "open": true})
	st := e.liveState(id)
	c, _ := st["cursor"].(map[string]any)
	if st["editor"] != nil || c == nil || c["file"] != "lib.go" {
		t.Fatalf("back: %v", st)
	}
	// Silence: no heartbeat for EditorTimeout → closed.
	e.srv.CheckEditors(context.Background(), time.Now().Add(EditorTimeout-time.Second))
	if st := e.liveState(id); st["editor"] != nil {
		t.Fatalf("closed too early: %v", st)
	}
	e.srv.CheckEditors(context.Background(), time.Now().Add(EditorTimeout+time.Second))
	if st := e.liveState(id); st["editor"] != "closed" || st["cursor"] != nil {
		t.Fatalf("timeout: %v", st)
	}
	// Bad ids are refused; an ended session answers 409; others' sessions 404.
	if code, _ := e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": "X", "open": true}); code != 400 {
		t.Fatal("bad id", code)
	}
	e.do("POST", "/api/v1/sessions/"+id+"/end", e.key, map[string]any{})
	if code, _ := e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": a, "open": true}); code != 409 {
		t.Fatal("ended", code)
	}
	if st := e.liveState(id); st["editor"] != nil || st["ended"] != true {
		t.Fatalf("ended state: %v", st)
	}
	if code, _ := e.do("POST", "/api/v1/sessions/aaaaaaaaaaaaaaaaaaaaaaaaaa/editor", e.key, map[string]any{"id": a, "open": true}); code != 404 {
		t.Fatal("unknown session", code)
	}
}

// Presence is not activity: heartbeats do not keep a session from idling out.
func TestEditorHeartbeatNotActivity(t *testing.T) {
	e := newEnv(t)
	_, s := e.do("POST", "/api/v1/sessions", e.key, map[string]any{"title": "p"})
	id := s["id"].(string)
	before, _ := e.st.GetSession(context.Background(), id)
	time.Sleep(1100 * time.Millisecond)
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": "editor-aaaa", "open": true})
	e.do("POST", "/api/v1/sessions/"+id+"/editor", e.key, map[string]any{"id": "editor-aaaa", "open": false})
	after, _ := e.st.GetSession(context.Background(), id)
	if !after.Updated.Equal(before.Updated) {
		t.Fatalf("updated moved: %v → %v", before.Updated, after.Updated)
	}
	if !strings.Contains(e.liveStateRaw(id), `"editor":"closed"`) {
		t.Fatal("not closed")
	}
}

func (e *env) liveStateRaw(id string) string {
	_, b, _ := e.get("/live/" + id + "/live.json")
	return string(b)
}
