package server

// Review fixes for throwaway sessions (see docs/DECISIONS.md D91–).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/snapshot"
)

// A keyed throwaway session that saved more versions than the live manifests kept
// (KeepLiveManifests) must not leave the superseded versions' blobs behind.
func TestReviewKeyedSupersededBlobsDeleted(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "t", "throwaway": true})
	id := out["id"].(string)
	var versions [][]byte
	for i := 0; i < 8; i++ {
		c := []byte(fmt.Sprintf("version %d of a keyed throwaway file", i))
		versions = append(versions, c)
		te.push(t, te.key, id, map[string][]byte{"a.txt": c})
	}
	if code, out := te.do("DELETE", "/api/v1/sessions/"+id, te.key, nil); code != 200 {
		t.Fatal(code, out)
	}
	for i, c := range versions {
		if _, err := te.st.ReadBlob(snapshot.Hash(c)); err == nil {
			t.Errorf("version %d still on disk after the delete", i)
		}
	}
}

// A keyed throwaway blob uploaded after the session was deleted (a push racing the stop, or
// a blob whose manifest never arrived) is removed by the reaper soon after, not hours later.
func TestReviewKeyedLateBlobPruned(t *testing.T) {
	now := time.Now()
	te := &tenv{dir: t.TempDir(), tw: throwawayDefaults(), log: &syncBuf{}, clock: &now}
	te.start(t)
	te.st.EnsureAdmin(context.Background())
	te.key, _, _ = te.st.CreateKey(context.Background(), 1, "k", nil, nil)
	_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "t", "throwaway": true})
	id := out["id"].(string)
	te.push(t, te.key, id, map[string][]byte{"a.txt": []byte("pushed")})
	late := []byte("uploaded but never in a manifest")
	te.do("POST", "/api/v1/blobs", te.key, frames(late))
	te.do("DELETE", "/api/v1/sessions/"+id, te.key, nil)
	now = now.Add(6 * time.Minute)
	te.srv.reap(context.Background())
	if _, err := te.st.ReadBlob(snapshot.Hash(late)); err == nil {
		t.Fatal("blob of the deleted keyed throwaway session still on disk")
	}
}

// Two sessions whose manifests are byte-identical (same title, same start second, same
// files) share one manifests row. Deleting the throwaway one must not break the other.
func TestReviewSharedManifestSurvivesThrowawayDelete(t *testing.T) {
	for _, order := range []string{"throwaway-first", "permanent-first"} {
		for _, kind := range []string{"keyed", "anonymous"} {
			t.Run(order+"/"+kind, func(t *testing.T) {
				now := time.Now().Truncate(time.Second)
				tw := throwawayDefaults()
				te := &tenv{dir: t.TempDir(), tw: tw, log: &syncBuf{}, clock: &now}
				te.start(t)
				te.st.EnsureAdmin(context.Background())
				te.key, _, _ = te.st.CreateKey(context.Background(), 1, "k", nil, nil)
				files := map[string][]byte{"same.txt": []byte("identical files in both sessions")}
				_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "anon"})
				pid := out["id"].(string)
				var tid, tok string
				if kind == "anonymous" {
					tid, tok = te.anon(t)
				} else {
					_, out = te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "anon", "throwaway": true})
					tid, tok = out["id"].(string), te.key
				}
				var hp, ht string
				if order == "throwaway-first" {
					ht = te.push(t, tok, tid, files)
					hp = te.push(t, te.key, pid, files)
				} else {
					hp = te.push(t, te.key, pid, files)
					ht = te.push(t, tok, tid, files)
				}
				if hp != ht {
					t.Skip("manifests differ; collision not reproduced")
				}
				// A GC meanwhile drops ownership no manifest row of the owner names.
				now = now.Add(2 * time.Second)
				if _, err := te.st.GC(context.Background(), time.Second); err != nil {
					t.Fatal(err)
				}
				if code, out := te.do("DELETE", "/api/v1/sessions/"+tid, tok, nil); code != 200 {
					t.Fatal(code, out)
				}
				if code, b, hdr := te.get("/snapshots/" + hp + "/manifest.json"); code != 200 {
					t.Fatalf("the permanent session's manifest is gone: %d %s", code, b)
				} else if hdr.Get("Cache-Control") == "no-store" {
					t.Fatal("permanent manifest still treated as throwaway")
				}
				if code, _, _ := te.get("/snapshots/" + hp + "/blobs/" + snapshot.Hash(files["same.txt"])); code != 200 {
					t.Fatalf("the permanent session's blob is gone: %d", code)
				}
				code, out := te.do("POST", "/api/v1/sessions/"+pid+"/end", te.key, nil)
				if code != 200 || out["final"] == nil {
					t.Fatalf("freeze the permanent session: %d %v", code, out)
				}
				if code, _, _ := te.get("/snapshots/" + out["final"].(string) + "/blobs/" + snapshot.Hash(files["same.txt"])); code != 200 {
					t.Fatalf("frozen blob: %d", code)
				}
			})
		}
	}
}

// Addresses in one IPv6 /64 are one client for the anonymous limits (anyone with a /64 has
// 2^64 addresses).
func TestReviewIPv6PrefixLimits(t *testing.T) {
	tw := throwawayDefaults()
	te := newTEnv(t, tw, config.Limits{TrustedProxies: []string{"127.0.0.1/32"}})
	te.anon(t, "X-Forwarded-For", "2001:db8:1:2::1")
	if code, out := te.doH("POST", "/api/v1/throwaway", "", map[string]string{}, "X-Forwarded-For", "2001:db8:1:2::abcd"); code != 429 {
		t.Fatalf("second address in the same /64: %d %v", code, out)
	}
	if code, out := te.doH("POST", "/api/v1/throwaway", "", map[string]string{}, "X-Forwarded-For", "2001:db8:1:3::1"); code != 201 {
		t.Fatalf("another /64: %d %v", code, out)
	}
}

// Without trusted_proxies, X-Forwarded-For is ignored: forging it does not reset the limits.
func TestReviewForwardedForIgnoredWithoutTrustedProxy(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	te.anon(t, "X-Forwarded-For", "203.0.113.1")
	if code, out := te.doH("POST", "/api/v1/throwaway", "", map[string]string{}, "X-Forwarded-For", "203.0.113.2"); code != 429 {
		t.Fatalf("forged X-Forwarded-For bypassed the per-address limit: %d %v", code, out)
	}
}

// The reaper must not delete a session that pushed between being listed as expired and
// being deleted.
func TestReviewReaperRechecksExpiry(t *testing.T) {
	now := time.Now()
	tw := throwawayDefaults()
	tw.IdleTimeout.Duration = 10 * time.Second
	te := &tenv{dir: t.TempDir(), tw: tw, log: &syncBuf{}, clock: &now}
	te.start(t)
	id, tok := te.anon(t)
	now = now.Add(11 * time.Second)
	ids, err := te.st.ExpiredThrowaway(context.Background(), tw.IdleTimeout.Duration, tw.MaxDuration.Duration)
	if err != nil || len(ids) != 1 {
		t.Fatal(ids, err)
	}
	te.do("PUT", "/api/v1/sessions/"+id+"/cursor", tok, map[string]any{"file": "a", "line": 1}) // the push wins the race
	if err := te.srv.reapOne(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := te.get("/live/" + id + "/live.json"); code != 200 {
		t.Fatalf("a session that just pushed was reaped: %d", code)
	}
}

// Identical manifests of two throwaway sessions, and of a permanent session that keeps
// pushing (its old manifests are pruned): the other session keeps its live view.
func TestReviewSharedManifestOtherCases(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	te := &tenv{dir: t.TempDir(), tw: throwawayDefaults(), log: &syncBuf{}, clock: &now}
	te.start(t)
	te.st.EnsureAdmin(context.Background())
	te.key, _, _ = te.st.CreateKey(context.Background(), 1, "k", nil, nil)
	files := map[string][]byte{"x.txt": []byte("same")}
	mk := func(throwaway bool) string {
		_, out := te.do("POST", "/api/v1/sessions", te.key, map[string]any{"title": "same", "throwaway": throwaway})
		return out["id"].(string)
	}
	a, b := mk(true), mk(true)
	h := te.push(t, te.key, a, files)
	te.push(t, te.key, b, files)
	te.do("DELETE", "/api/v1/sessions/"+a, te.key, nil)
	if code, _, _ := te.get("/snapshots/" + h + "/blobs/" + snapshot.Hash(files["x.txt"])); code != 200 {
		t.Fatalf("throwaway B lost its manifest when A was deleted: %d", code)
	}
	te.do("DELETE", "/api/v1/sessions/"+b, te.key, nil)
	if code, _, _ := te.get("/snapshots/" + h + "/manifest.json"); code != 404 {
		t.Fatalf("after both are deleted: %d", code)
	}
	if _, err := te.st.ReadBlob(snapshot.Hash(files["x.txt"])); err == nil {
		t.Fatal("blob survived both deletes")
	}

	p, q := mk(false), mk(false)
	h = te.push(t, te.key, p, files)
	te.push(t, te.key, q, files)
	for i := 0; i < 5; i++ { // p moves on; its old manifests are pruned
		te.push(t, te.key, p, map[string][]byte{"x.txt": []byte(fmt.Sprint("v", i))})
	}
	if code, _, _ := te.get("/snapshots/" + h + "/manifest.json"); code != 200 {
		t.Fatalf("q's manifest was pruned with p's history: %d", code)
	}
}
