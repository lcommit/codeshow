package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lcommit/codeshow/internal/snapshot"
)

// A manifest must state each file's real size: the per-project byte limit is computed from the
// sizes, so lying about them would bypass it.
func TestManifestSizesMustMatchBlobs(t *testing.T) {
	e := newEnv(t)
	_, out := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "x"})
	sid := out["id"].(string)
	big := make([]byte, 4096)
	for i := range big {
		big[i] = 'a'
	}
	if code, out := e.do("POST", "/api/v1/blobs", e.key, frames(big)); code != 200 {
		t.Fatalf("blob: %d %v", code, out)
	}
	lie := snapshot.File{Path: "big.txt", SHA256: snapshot.Hash(big), Size: 1}
	if code, out := e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{lie}}); code != 422 {
		t.Fatalf("lying size accepted: %d %v", code, out)
	}
	if code, out := e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("big.txt", big)}}); code != 200 {
		t.Fatalf("true size refused: %d %v", code, out)
	}
}

// Files inside folders named like secrets are refused by the server too.
func TestSecretFoldersRefused(t *testing.T) {
	e := newEnv(t)
	_, out := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "x"})
	sid := out["id"].(string)
	b := []byte("password: hunter2\n")
	e.do("POST", "/api/v1/blobs", e.key, frames(b))
	if code, out := e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("secrets/db.yaml", b)}}); code != 422 {
		t.Fatalf("secrets/ folder accepted: %d %v", code, out)
	}
}

// Titles and excluded names are cleaned of terminal escapes and bidi overrides at ingest.
func TestTitlesAndExcludedAreCleaned(t *testing.T) {
	e := newEnv(t)
	_, out := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "demo\x1b[8m hidden‮"})
	sid := out["id"].(string)
	ss, err := e.st.GetSession(context.Background(), sid)
	if err != nil || ss.Title != "demo[8m hidden" {
		t.Fatalf("title %q %v", ss.Title, err)
	}
	b := []byte("x\n")
	e.do("POST", "/api/v1/blobs", e.key, frames(b))
	if code, out := e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("a.txt", b)}, "excluded": []string{".env\x1b[2K"}}); code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	ss, _ = e.st.GetSession(context.Background(), sid)
	if len(ss.Excluded) != 1 || ss.Excluded[0] != ".env[2K" {
		t.Fatalf("excluded %q", ss.Excluded)
	}
}

// Ending a session leaves live.json naming a manifest that still exists (the live ones are
// pruned), so a viewer that missed the last update is never stuck on a 404.
func TestEndedLiveJSONNamesExistingManifest(t *testing.T) {
	e := newEnv(t)
	_, out := e.do("POST", "/api/v1/sessions", e.key, map[string]string{"title": "x"})
	sid := out["id"].(string)
	b := []byte("x\n")
	e.do("POST", "/api/v1/blobs", e.key, frames(b))
	e.do("PUT", "/api/v1/sessions/"+sid+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("a.txt", b)}})
	e.do("POST", "/api/v1/sessions/"+sid+"/end", e.key, map[string]any{})
	_, body, _ := e.get("/live/" + sid + "/live.json")
	var st struct{ Manifest, Final string }
	json.Unmarshal(body, &st)
	if st.Final == "" {
		t.Fatalf("not ended: %s", body)
	}
	if code, _, _ := e.get("/snapshots/" + st.Manifest + "/manifest.json"); code != 200 {
		t.Fatalf("live.json names manifest %s which answers %d", st.Manifest, code)
	}
}
