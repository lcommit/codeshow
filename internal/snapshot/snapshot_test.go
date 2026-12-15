package snapshot

import (
	"strings"
	"testing"
)

func TestEncodeCanonical(t *testing.T) {
	m := &Manifest{Title: "demo <&>", Started: "2026-12-14T09:00:00Z", Files: []File{
		{Path: "b.go", SHA256: strings.Repeat("b", 64), Size: 2},
		{Path: "a/x.go", SHA256: strings.Repeat("a", 64), Size: 1},
	}}
	b, id, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := `{"version":1,"title":"demo <&>","started":"2026-12-14T09:00:00Z","files":[{"path":"a/x.go","sha256":"` +
		strings.Repeat("a", 64) + `","size":1},{"path":"b.go","sha256":"` + strings.Repeat("b", 64) + `","size":2}]}`
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
	if id != Hash(b) || !IsHash(id) {
		t.Fatal("id is not the sha256 of the bytes")
	}
	// Same content in another order → same id.
	m2 := &Manifest{Title: "demo <&>", Started: "2026-12-14T09:00:00Z", Files: []File{m.Files[1], m.Files[0]}}
	if _, id2, _ := m2.Encode(); id2 != id {
		t.Fatal("encoding is not deterministic")
	}
	back, err := Decode(b, id)
	if err != nil || len(back.Files) != 2 {
		t.Fatal(err)
	}
	if _, err := Decode(append(b, ' '), id); err == nil {
		t.Fatal("tampered manifest accepted")
	}
}

func TestValidate(t *testing.T) {
	h := strings.Repeat("0", 64)
	bad := [][]File{
		{{Path: "../x", SHA256: h}},
		{{Path: "/abs", SHA256: h}},
		{{Path: "a//b", SHA256: h}},
		{{Path: "a/./b", SHA256: h}},
		{{Path: "a\\b", SHA256: h}},
		{{Path: "a\x00b", SHA256: h}},
		{{Path: "a\nb", SHA256: h}},
		{{Path: "x", SHA256: "XYZ"}},
		{{Path: "x", SHA256: h, Size: -1}},
		{{Path: "x", SHA256: h}, {Path: "x", SHA256: h}},
		{{Path: "a", SHA256: h}, {Path: "a/b", SHA256: h}},
	}
	for i, files := range bad {
		m := &Manifest{Files: files}
		if _, _, err := m.Encode(); err == nil {
			t.Errorf("case %d accepted: %+v", i, files)
		}
	}
	ok := &Manifest{Files: []File{{Path: "dir/a b/ü.txt", SHA256: h}}}
	if _, _, err := ok.Encode(); err != nil {
		t.Fatal(err)
	}
}
