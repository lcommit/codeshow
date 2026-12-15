package live

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"testing"
)

func TestApply(t *testing.T) {
	b, err := Apply(nil, &Msg{T: TEdit, V: 1})
	if !errors.Is(err, ErrResync) || b != nil {
		t.Fatal("an edit without a buffer must ask for a resync")
	}
	b, _ = Apply(nil, &Msg{T: TBuf, V: 3, Lines: []string{"a", "b", "c"}})
	if b.Text() != "a\nb\nc\n" || b.Size != 6 {
		t.Fatalf("buf: %q %d", b.Text(), b.Size)
	}
	// Replace line 2, insert two lines after line 1, delete everything.
	for _, c := range []struct {
		m    Msg
		want string
	}{
		{Msg{T: TEdit, V: 4, S: 1, E: 2, Lines: []string{"B!"}}, "a\nB!\nc\n"},
		{Msg{T: TEdit, V: 5, S: 1, E: 1, Lines: []string{"x", "y"}}, "a\nx\ny\nB!\nc\n"},
		{Msg{T: TEdit, V: 6, S: 0, E: 5}, "\n"},
	} {
		if b, err = Apply(b, &c.m); err != nil || b.Text() != c.want || b.Size != len(c.want) {
			t.Fatalf("v%d: %q %d %v", c.m.V, b.Text(), b.Size, err)
		}
	}
	for _, m := range []Msg{
		{T: TEdit, V: 8, S: 0, E: 0},  // version gap
		{T: TEdit, V: 7, S: 0, E: 2},  // past the end
		{T: TEdit, V: 7, S: 1, E: 0},  // backwards
		{T: TEdit, V: 7, S: -1, E: 0}, // negative
		{T: "nope", V: 7},
	} {
		if _, err := Apply(b, &m); !errors.Is(err, ErrResync) {
			t.Errorf("%+v applied", m)
		}
	}
	if b.V != 6 {
		t.Fatal("a refused edit changed the version")
	}
}

func TestMatches(t *testing.T) {
	b, _ := Apply(nil, &Msg{T: TBuf, Lines: []string{"x", "y"}})
	h := func(s string) string { x := sha256.Sum256([]byte(s)); return hex.EncodeToString(x[:]) }
	if !b.Matches(h("x\ny\n")) || !b.Matches(h("x\ny")) || b.Matches(h("x\ny\n\n")) || b.Matches("") {
		t.Fatal("Matches")
	}
}
