package comments

import (
	"bytes"
	"compress/flate"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"
)

// The shared fixtures (viewer/test/unit/comments.test.ts reads the same file):
//
//	valid:   a set, its canonical body (hex; both encoders must produce it byte for byte), a link
//	         made by Go (link_go) and one made by the viewer (link_ts); each side decodes both.
//	hostile: links both sides must refuse, with a piece of the expected message.
//
// Regenerate: go test ./internal/comments -run TestFixtures -update, then
// UPDATE=1 node --test viewer/test/unit/comments.test.ts (fills link_ts).
var update = flag.Bool("update", false, "rewrite testdata/fixtures.json (keeps link_ts)")

const fixturesPath = "testdata/fixtures.json"

type validCase struct {
	Name    string `json:"name"`
	Set     *Set   `json:"set"`
	BodyHex string `json:"body_hex"`
	LinkGo  string `json:"link_go"`
	LinkTS  string `json:"link_ts"`
}

type hostileCase struct {
	Name  string `json:"name"`
	Link  string `json:"link"`
	Error string `json:"error"`
}

type fixtures struct {
	Note    string        `json:"note"`
	Valid   []validCase   `json:"valid"`
	Hostile []hostileCase `json:"hostile"`
}

const (
	shaA = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b2b0b822cd15d6c15b0f00a08"
	shaB = "60303ae22b998861bce3b28f33eec1be758a213c86c93c076dbe9f558c11c752"
	snap = "2c26b46b68ffc68ff99b453c1d30413413422d706483bfa0f98a5e886266e7ae"
)

func validSets() []validCase {
	many := &Set{Source: Source{Kind: KindSnapshot, ID: snap}, Title: "many", Author: "max"}
	for i := 0; i < MaxFiles; i++ {
		f := File{Path: "pkg/f" + string(rune('a'+i)) + ".go", SHA256: shaA}
		for k := 0; k < MaxComments/MaxFiles; k++ {
			f.Comments = append(f.Comments, Comment{Line: 1 + k*10, End: 1 + k*10, Time: 1765800000 + int64(k), Text: "ok", Excerpt: ""})
		}
		many.Files = append(many.Files, f)
	}
	return []validCase{
		{Name: "snapshot, one comment", Set: &Set{
			Source: Source{Kind: KindSnapshot, ID: snap}, Title: "overlay", Author: "alice",
			Files: []File{{Path: "cmd/overlay/main.go", SHA256: shaA, Comments: []Comment{
				{Line: 12, End: 14, Time: 1765810800, Text: "This loop never exits when the channel closes.", Excerpt: "for {\n  msg := <-ch\n  send(msg)"},
			}}},
		}},
		{Name: "live, two files, unicode and tabs", Set: &Set{
			Source: Source{Kind: KindLive, ID: "abcdefghijklmnop2345", Manifest: shaB}, Title: "chat overlay — stream #42", Author: "Zoë 🦊",
			Files: []File{
				{Path: "internal/chat/filter.go", SHA256: shaA, Comments: []Comment{
					{Line: 3, End: 3, Time: 1765810800, Text: "typo: \"recieve\"", Excerpt: "// recieve messages"},
					{Line: 40, End: 52, Time: 1765810922, Text: "Could this be a map lookup?\n\n\tO(1) instead of O(n).\nSee https://go.dev/doc/effective_go#maps", Excerpt: "func banned(w string) bool {\n  for _, b := range list {\n    if b == w {"},
				}},
				{Path: "web/overlay.ts", SHA256: shaB, Comments: []Comment{
					{Line: 1, End: 1, Time: 1765811000, Text: "日本語のコメント ✓", Excerpt: "import { x } from './x';"},
				}},
			},
		}},
		{Name: "discord, no name, no title, no excerpt", Set: &Set{
			Source: Source{Kind: KindDiscord}, Title: "", Author: "",
			Files: []File{{Path: "README.md", SHA256: shaB, Comments: []Comment{{Line: 1, End: 1, Time: 0, Text: "nice", Excerpt: ""}}}},
		}},
		{Name: "markup stays text", Set: &Set{
			Source: Source{Kind: KindSnapshot, ID: snap}, Title: "<b>title</b>", Author: "<img src=x onerror=alert(1)>",
			Files: []File{{Path: "a/<script>.js", SHA256: shaA, Comments: []Comment{
				{Line: 2, End: 2, Time: 1765810800, Text: "<script>alert(1)</script> [x](javascript:alert(1)) <a href=\"javascript:alert(2)\">y</a>", Excerpt: "<iframe srcdoc=\"<script>alert(3)</script>\">"},
			}}},
		}},
		{Name: "edges of the limits", Set: &Set{
			Source: Source{Kind: KindLive, ID: strings.Repeat("a", 64), Manifest: shaA}, Title: strings.Repeat("t", MaxTitle), Author: strings.Repeat("é", MaxAuthor/2),
			Files: []File{{Path: strings.Repeat("d/", 100) + "x", SHA256: shaB, Comments: []Comment{
				{Line: MaxLine - MaxSpan, End: MaxLine, Time: MaxTime, Text: strings.Repeat("w", MaxText), Excerpt: strings.Repeat("e", MaxExcerpt)},
				{Line: 1, End: 1, Time: MaxTime + MaxDT, Text: "", Excerpt: ""},
			}}},
		}},
		{Name: "the most files and comments", Set: many},
	}
}

func deflate(b []byte) []byte {
	var z bytes.Buffer
	fw, _ := flate.NewWriter(&z, flate.BestCompression)
	fw.Write(b)
	fw.Close()
	return z.Bytes()
}

func unhex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func link(version byte, z []byte) string {
	return base64.RawURLEncoding.EncodeToString(append([]byte{version}, z...))
}

// body builds a body by hand (for hostile cases the encoder would refuse).
type body struct{ writer }

func (b *body) start(kind byte) *body { b.WriteByte(kind); return b }

func hostileCases() []hostileCase {
	good, _ := EncodeBody(validSets()[0].Set)
	goodLink := link(1, deflate(good))
	snapHash, _ := hex.DecodeString(snap)
	shaHash, _ := hex.DecodeString(shaA)
	// one file with one comment, as a body tail
	fileBody := func(path string, line, span uint64, text string) []byte {
		var w writer
		w.uvarint(1)
		w.str(path)
		w.Write(shaHash)
		w.uvarint(1)
		w.uvarint(line)
		w.uvarint(span)
		w.uvarint(0)
		w.str(text)
		w.str("")
		return w.Bytes()
	}
	head := func(author string) []byte {
		var w writer
		w.WriteByte(0)
		w.Write(snapHash)
		w.str("t")
		w.str(author)
		w.uvarint(1765810800)
		return w.Bytes()
	}
	mk := func(parts ...[]byte) string { return link(1, deflate(bytes.Join(parts, nil))) }
	var w writer
	w.uvarint(MaxFiles + 1)
	tooManyFiles := w.Bytes()
	var dup writer
	dup.uvarint(2)
	for i := 0; i < 2; i++ {
		dup.str("a.go")
		dup.Write(shaHash)
		dup.uvarint(1)
		dup.uvarint(1)
		dup.uvarint(0)
		dup.uvarint(0)
		dup.str("x")
		dup.str("")
	}
	var noComments writer
	noComments.uvarint(1)
	noComments.str("a.go")
	noComments.Write(shaHash)
	noComments.uvarint(0)
	var badSession writer
	badSession.WriteByte(1)
	badSession.str("ABCDEFGHIJKLMNOP")
	badSession.Write(shaHash)
	nonMinimal := append(head("a"), 0x81, 0x00) // "1 file" written as two bytes
	nonMinimal = append(nonMinimal, fileBody("a.go", 1, 0, "x")[1:]...)
	return []hostileCase{
		{Name: "empty", Link: "", Error: "empty"},
		{Name: "characters a link cannot have", Link: "AQ$$", Error: "damaged"},
		{Name: "base64 of impossible length", Link: "AQIDB", Error: "damaged"},
		{Name: "unknown format version", Link: link(2, deflate(good)), Error: "uses format 2"},
		{Name: "only the version byte", Link: link(1, nil), Error: "cut off"},
		{Name: "cut off", Link: goodLink[:len(goodLink)-6], Error: ""},
		{Name: "junk after the deflate stream", Link: link(1, append(deflate(good), 1, 2, 3)), Error: "damaged"},
		{Name: "not deflate at all", Link: link(1, []byte{0xff, 0xff, 0xff, 0xff, 0xff}), Error: "damaged"},
		{Name: "zip bomb (1 MiB of zeros)", Link: link(1, deflate(make([]byte, 1<<20))), Error: "too large once unpacked"},
		{Name: "just over the inflated cap", Link: link(1, deflate(append(append([]byte{}, good...), make([]byte, MaxInflated+1-len(good))...))), Error: "too large once unpacked"},
		{Name: "extra data after the body", Link: mk(good, []byte{0}), Error: "extra data"},
		{Name: "body cut off", Link: mk(good[:len(good)-3]), Error: "cut off"},
		{Name: "unknown source kind", Link: mk([]byte{7}), Error: "unknown kind"},
		{Name: "invalid session id", Link: mk(badSession.Bytes()), Error: "not valid"},
		{Name: "no files", Link: mk(head("a"), []byte{0}), Error: "no comments"},
		{Name: "too many files", Link: mk(head("a"), tooManyFiles), Error: "too large"},
		{Name: "file without comments", Link: mk(head("a"), noComments.Bytes()), Error: "no comments"},
		{Name: "same file twice", Link: mk(head("a"), dup.Bytes()), Error: "listed twice"},
		{Name: "path escapes the project", Link: mk(head("a"), fileBody("../etc/passwd", 1, 0, "x")), Error: "path is not valid"},
		{Name: "absolute path", Link: mk(head("a"), fileBody("/etc/passwd", 1, 0, "x")), Error: "path is not valid"},
		{Name: "line 0", Link: mk(head("a"), fileBody("a.go", 0, 0, "x")), Error: "line range"},
		{Name: "line too large", Link: mk(head("a"), fileBody("a.go", MaxLine+1, 0, "x")), Error: "too large"},
		{Name: "range too long", Link: mk(head("a"), fileBody("a.go", 1, MaxSpan+1, "x")), Error: "too large"},
		{Name: "number not in shortest form", Link: mk(nonMinimal), Error: "shortest form"},
		{Name: "name with a right-to-left override", Link: mk(head("evil‮gnp.exe"), fileBody("a.go", 1, 0, "x")), Error: "direction"},
		{Name: "name with a newline", Link: mk(head("a\nb"), fileBody("a.go", 1, 0, "x")), Error: "control"},
		{Name: "text with NUL", Link: mk(head("a"), fileBody("a.go", 1, 0, "x\x00y")), Error: "control"},
		{Name: "text with an escape sequence", Link: mk(head("a"), fileBody("a.go", 1, 0, "\x1b[2J")), Error: "control"},
		{Name: "text that is not UTF-8", Link: mk(head("a"), fileBody("a.go", 1, 0, "\xff\xfe")), Error: "UTF-8"},
		{Name: "text too long", Link: mk(head("a"), fileBody("a.go", 1, 0, strings.Repeat("x", MaxText+1))), Error: "too large"},
		{Name: "name with an Arabic letter mark", Link: mk(head("a\u061cb"), fileBody("a.go", 1, 0, "x")), Error: "direction"},
		// Incomplete Huffman codes: Go's compress/flate refuses them, so the viewer must too.
		{Name: "incomplete literal/length code", Link: link(1, unhex("05e00108000000802000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000000000000000000000a400")), Error: "damaged"},
		{Name: "incomplete distance code", Link: link(1, unhex("05e101080000008020000000000000000000000000000000000000000000000000200000000000000000000000000000000000000000000000000000000000000000000000000000006802")), Error: "damaged"},
		{Name: "incomplete code-length code", Link: link(1, unhex("05e00108000000802000000000000000000000000000000000000000000000000020000000000000000000000000000000000000000000000000000000000000000000000000000000a8")), Error: "damaged"},
		{Name: "payload over the character cap", Link: strings.Repeat("A", MaxPayloadChars+1), Error: "too long"},
	}
}

func loadFixtures(t *testing.T) *fixtures {
	t.Helper()
	b, err := os.ReadFile(fixturesPath)
	if err != nil {
		t.Fatal(err)
	}
	var f fixtures
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	return &f
}

func TestFixtures(t *testing.T) {
	if *update {
		old := map[string]string{}
		if b, err := os.ReadFile(fixturesPath); err == nil {
			var f fixtures
			if json.Unmarshal(b, &f) == nil {
				for _, c := range f.Valid {
					old[c.Name] = c.LinkTS
				}
			}
		}
		f := fixtures{Note: "Shared by internal/comments (Go) and viewer/test/unit/comments.test.ts. Regenerate: see comments_test.go."}
		for _, c := range validSets() {
			body, err := EncodeBody(c.Set)
			if err != nil {
				t.Fatalf("%s: %v", c.Name, err)
			}
			c.BodyHex = hex.EncodeToString(body)
			c.LinkGo, _ = Encode(c.Set)
			c.LinkTS = old[c.Name]
			f.Valid = append(f.Valid, c)
		}
		f.Hostile = hostileCases()
		b, _ := json.MarshalIndent(f, "", "  ")
		os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(fixturesPath, append(b, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := loadFixtures(t)
	if len(f.Valid) < 5 || len(f.Hostile) < 20 {
		t.Fatalf("fixtures look incomplete: %d valid, %d hostile", len(f.Valid), len(f.Hostile))
	}
	for _, c := range f.Valid {
		body, err := EncodeBody(c.Set)
		if err != nil {
			t.Fatalf("%s: encode: %v", c.Name, err)
		}
		if hex.EncodeToString(body) != c.BodyHex {
			t.Errorf("%s: the body differs from the fixture", c.Name)
		}
		if c.LinkTS == "" {
			t.Errorf("%s: no link_ts (run the viewer's unit test with UPDATE=1)", c.Name)
		}
		for which, l := range map[string]string{"go": c.LinkGo, "ts": c.LinkTS} {
			if l == "" {
				continue
			}
			got, err := Decode(l)
			if err != nil {
				t.Errorf("%s: decode link_%s: %v", c.Name, which, err)
				continue
			}
			if !reflect.DeepEqual(got, c.Set) {
				gj, _ := json.Marshal(got)
				wj, _ := json.Marshal(c.Set)
				t.Errorf("%s: link_%s decodes to\n%s\nwant\n%s", c.Name, which, gj, wj)
			}
		}
		l, _ := Encode(c.Set)
		if l != c.LinkGo {
			t.Errorf("%s: Go's link changed (compress/flate output differs?)", c.Name)
		}
	}
	for _, c := range f.Hostile {
		_, err := Decode(c.Link)
		if err == nil {
			t.Errorf("hostile %q: decoded", c.Name)
			continue
		}
		if !IsError(err) {
			t.Errorf("hostile %q: not a link error: %v", c.Name, err)
		}
		if !strings.Contains(err.Error(), c.Error) {
			t.Errorf("hostile %q: %q does not say %q", c.Name, err, c.Error)
		}
	}
}

func TestEncoderRefusesWhatDecoderWould(t *testing.T) {
	base := func() *Set {
		return &Set{Source: Source{Kind: KindSnapshot, ID: snap}, Author: "a", Files: []File{{Path: "a.go", SHA256: shaA, Comments: []Comment{{Line: 1, End: 1, Time: 1, Text: "x"}}}}}
	}
	for name, mut := range map[string]func(s *Set){
		"bad source":  func(s *Set) { s.Source.ID = "x" },
		"live no man": func(s *Set) { s.Source = Source{Kind: KindLive, ID: "abcdefghijklmnop"} },
		"bidi name":   func(s *Set) { s.Author = "a⁦b" },
		"bad path":    func(s *Set) { s.Files[0].Path = "a//b" },
		"end<line":    func(s *Set) { s.Files[0].Comments[0].End = 0 },
		"CR in text":  func(s *Set) { s.Files[0].Comments[0].Text = "a\r\nb" },
		"bad sha":     func(s *Set) { s.Files[0].SHA256 = "ABC" },
		"no files":    func(s *Set) { s.Files = nil },
		"dt too big": func(s *Set) {
			s.Files[0].Comments = append(s.Files[0].Comments, Comment{Line: 2, End: 2, Time: MaxDT + 2, Text: "y"})
		},
	} {
		s := base()
		mut(s)
		if _, err := Encode(s); err == nil {
			t.Errorf("%s: encoded", name)
		}
	}
	if _, err := Encode(base()); err != nil {
		t.Fatal(err)
	}
}

func TestPayloadOf(t *testing.T) {
	for in, want := range map[string]string{
		"https://code.latecommit.com/session/#c=AbC-_": "AbC-_",
		"  #c=xyz\n":                    "xyz",
		"c=xyz":                         "xyz",
		"AbCdEf":                        "AbCdEf",
		"https://x.test/#s=abc&c=zz":    "zz",
		"https://x.test/view/#live=abc": "",
		"https://x.test/#x=a;b&c=zz":    "zz", // as URLSearchParams reads it
	} {
		got, ok := PayloadOf(in)
		if got != want || ok != (want != "") {
			t.Errorf("PayloadOf(%q) = %q %v, want %q", in, got, ok, want)
		}
	}
}

func TestInflateCapIsCheap(t *testing.T) {
	// 64 MiB of zeros deflates to ~64 KiB; decoding must stop at the cap, not unpack it all.
	z := deflate(make([]byte, 64<<20))
	l := link(1, z)
	if len(l) <= MaxPayloadChars {
		t.Fatalf("expected a payload over the character cap, got %d", len(l))
	}
	if _, err := Decode(l); err == nil || !strings.Contains(err.Error(), "too long") {
		t.Fatalf("decode: %v", err)
	}
	allocs := testing.AllocsPerRun(3, func() { Inflate(z, MaxInflated) })
	if allocs > 200 {
		t.Fatalf("inflate allocations: %v", allocs)
	}
	if _, err := Inflate(z, MaxInflated); err == nil {
		t.Fatal("the bomb inflated")
	}
}

// TestMutatedLinks: random changes to a valid link are decoded or refused, never a panic.
func TestMutatedLinks(t *testing.T) {
	f := loadFixtures(t)
	base := []byte(f.Valid[1].LinkGo)
	const A = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	seed := uint32(11)
	rnd := func(n int) int { seed = seed*1103515245 + 12345; return int(seed>>8) % n }
	refused := 0
	for i := 0; i < 3000; i++ {
		s := append([]byte(nil), base...)
		for k, m := 0, 1+rnd(4); k < m; k++ {
			s[rnd(len(s))] = A[rnd(64)]
		}
		if _, err := Decode(string(s)); err != nil {
			if !IsError(err) {
				t.Fatalf("not a link error: %v", err)
			}
			refused++
		}
	}
	if refused < 2000 {
		t.Fatalf("only %d of 3000 refused", refused)
	}
}

func FuzzDecode(f *testing.F) {
	for _, c := range validSets() {
		l, _ := Encode(c.Set)
		f.Add(l)
	}
	f.Fuzz(func(t *testing.T, s string) {
		set, err := Decode(s)
		if err != nil {
			if !IsError(err) {
				t.Fatalf("not a link error: %v", err)
			}
			return
		}
		if err := Validate(set); err != nil {
			t.Fatalf("decoded an invalid set: %v", err)
		}
		if _, err := EncodeBody(set); err != nil {
			t.Fatal(err)
		}
	})
}
