package server

import (
	"strings"
	"sync"
	"testing"

	"github.com/lcommit/codeshow/internal/snapshot"
)

// TestConcurrentManifestPushes: concurrent writers wait for the database instead of failing
// (before _txlock=immediate, read→write lock upgrades got SQLITE_BUSY and HTTP 500).
func TestConcurrentManifestPushes(t *testing.T) {
	e := newEnv(t)
	_, out := e.do("POST", "/api/v1/sessions", e.key, map[string]any{"title": "x"})
	id := out["id"].(string)
	var wg sync.WaitGroup
	bad := 0
	var mu sync.Mutex
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				c := []byte("v" + string(rune('a'+g)) + strings.Repeat("x", i))
				e.do("POST", "/api/v1/blobs", e.key, frames(c))
				code, _ := e.do("PUT", "/api/v1/sessions/"+id+"/manifest", e.key, map[string]any{"files": []snapshot.File{file("a.txt", c)}})
				if code >= 500 {
					mu.Lock()
					bad++
					mu.Unlock()
				}
			}
		}(g)
	}
	wg.Wait()
	if bad > 0 {
		t.Fatalf("%d concurrent manifest pushes got HTTP 5xx", bad)
	}
}
