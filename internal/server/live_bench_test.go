package server

import (
	"fmt"
	"testing"

	"github.com/lcommit/codeshow/internal/live"
)

// BenchmarkLiveEditBigBuffer: one keystroke in a 1 MB unsaved buffer (runs under the hub's lock).
func BenchmarkLiveEditBigBuffer(b *testing.B) {
	h := newHub(nil)
	lines := make([]string, 20000)
	for i := range lines {
		lines[i] = fmt.Sprintf("%-50d", i)
	}
	lim := liveLimits{maxBytes: 8 << 20, maxBufs: 32, maxFile: 4 << 20}
	pre := &liveManifest{shas: map[string]string{"a": "0000000000000000000000000000000000000000000000000000000000000000"}, sizes: map[string]int64{"a": 5}}
	if r, _ := h.applyLive("s", &live.Msg{T: live.TBuf, Path: "a", V: 1, Lines: lines}, lim, pre); r != nil {
		b.Fatal(r)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.applyLive("s", &live.Msg{T: live.TEdit, Path: "a", V: int64(i + 2), S: 100, E: 101, Lines: []string{fmt.Sprint(i)}}, lim, pre)
	}
}
