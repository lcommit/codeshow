package comments

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

const original = `package chat

import "strings"

// Allowed reports whether msg may be shown on stream.
func (f *Filter) Allowed(msg string) bool {
	low := strings.ToLower(msg)
	for _, w := range f.blocked {
		if strings.Contains(low, w) {
			return false
		}
	}
	return len(msg) > 0
}
`

func TestPlace(t *testing.T) {
	dir := t.TempDir()
	write := func(p, s string) {
		os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o755)
		if err := os.WriteFile(filepath.Join(dir, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Excerpts as the viewer makes them (tabs → two spaces, dedented, cut with "…").
	loop := "for _, w := range f.blocked {\n  if strings.Contains(low, w) {\n    return false"
	ret := "return len(msg) > 0"
	long := "// Allowed reports whether msg may be shown on…"
	set := &Set{Source: Source{Kind: KindDiscord}, Files: []File{
		{Path: "same.go", SHA256: shaOf(original), Comments: []Comment{{Line: 8, End: 10, Text: "a", Excerpt: loop}}},
		{Path: "moved.go", SHA256: shaOf(original), Comments: []Comment{
			{Line: 8, End: 10, Text: "loop", Excerpt: loop},
			{Line: 13, End: 13, Text: "ret", Excerpt: ret},
			{Line: 5, End: 5, Text: "cut", Excerpt: long},
			{Line: 6, End: 6, Text: "gone", Excerpt: "func (f *Filter) Allowed(msg string) bool {"},
			{Line: 3, End: 4, Text: "no excerpt", Excerpt: ""},
			{Line: 99, End: 120, Text: "past the end", Excerpt: ""},
		}},
		{Path: "missing.go", SHA256: shaOf(original), Comments: []Comment{{Line: 2, End: 2, Text: "m"}}},
		{Path: "link.go", SHA256: shaOf(original), Comments: []Comment{{Line: 2, End: 2, Text: "m"}}},
	}}
	write("same.go", original)
	// Three lines added above, the function renamed: the loop and the return moved down by 3.
	changed := strings.Replace(original, "import \"strings\"\n", "import (\n\t\"strings\"\n\t\"unicode\"\n)\n", 1)
	changed = strings.Replace(changed, "Allowed(msg string)", "Ok(msg string)", 1)
	write("moved.go", changed)
	outside := filepath.Join(t.TempDir(), "secret.go")
	os.WriteFile(outside, []byte(original), 0o644)
	if err := os.Symlink(outside, filepath.Join(dir, "link.go")); err != nil {
		t.Fatal(err)
	}

	got := map[string]PlacedFile{}
	for _, f := range Place(set, dir) {
		got[f.Path] = f
	}
	if f := got["same.go"]; f.Status != StatusSame || f.Comments[0].Line != 8 || f.Comments[0].Mapped != MapExact {
		t.Fatalf("same: %+v", f)
	}
	if f := got["missing.go"]; f.Status != StatusMissing || f.Local != "" || f.Comments[0].Mapped != MapGuess {
		t.Fatalf("missing: %+v", f)
	}
	if f := got["link.go"]; f.Status != StatusMissing {
		t.Fatalf("a symlink out of the folder was read: %+v", f)
	}
	m := got["moved.go"]
	if m.Status != StatusChanged || m.Local != filepath.Join(dir, "moved.go") {
		t.Fatalf("moved: %+v", m)
	}
	want := []struct {
		text      string
		line, end int
		mapped    string
	}{
		{"no excerpt", 3, 4, MapGuess},
		{"cut", 8, 8, MapMoved},
		{"gone", 6, 6, MapGuess},
		{"loop", 11, 13, MapMoved},
		{"ret", 16, 16, MapMoved},
		{"past the end", 17, 17, MapGuess},
	}
	for i, w := range want {
		c := m.Comments[i]
		if c.Text != w.text || c.Line != w.line || c.End != w.end || c.Mapped != w.mapped {
			t.Errorf("comment %d: got %q %d–%d %s, want %q %d–%d %s", i, c.Text, c.Line, c.End, c.Mapped, w.text, w.line, w.end, w.mapped)
		}
	}
	if m.Comments[3].OrigLine != 8 || m.Comments[3].OrigEnd != 10 {
		t.Errorf("original lines lost: %+v", m.Comments[3])
	}
}

func TestFindExcerptNearest(t *testing.T) {
	lines := strings.Split("}\nx\n}\ny\n}\n", "\n")
	if got := findExcerpt(lines, "}", 4); got != 3 {
		t.Fatalf("nearest: %d", got)
	}
	if got := findExcerpt(lines, "}", 2); got != 1 {
		t.Fatalf("tie goes earlier: %d", got)
	}
	if got := findExcerpt(lines, "  \n ", 1); got != 0 {
		t.Fatalf("blank excerpt matched: %d", got)
	}
}
