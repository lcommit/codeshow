// Package comments reads and writes viewer comment links (D210–D214):
//
//	<viewer>#c=<base64url( 0x01 ‖ deflate-raw(body) )>
//
// The link is the only copy of the comments: no server stores or receives them. The viewer
// (viewer/src/comments.ts) implements the same format; both are checked against
// testdata/comments/fixtures.json (the bodies byte for byte; each side decodes the other's links).
// The format is specified in docs/PROTOCOL.md ("Comment links").
package comments

import (
	"bytes"
	"compress/flate"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// FormatVersion is the first byte of every payload.
const FormatVersion = 1

// LinkBudget: Discord shows messages up to 2,000 characters; a link stays at or under this.
const LinkBudget = 1800

// Limits for decoding (sizes are UTF-8 bytes). The viewer has the same.
const (
	MaxPayloadChars = 16384
	MaxInflated     = 65536
	MaxFiles        = 20
	MaxComments     = 200
	MaxTitle        = 400
	MaxAuthor       = 128
	MaxPath         = 1024
	MaxText         = 4000
	MaxExcerpt      = 2000
	MaxLine         = 10_000_000
	MaxSpan         = 100_000
	MaxTime         = 1 << 34
	MaxDT           = 1 << 32
)

// Source kinds.
const (
	KindSnapshot = "snapshot"
	KindLive     = "live"
	KindDiscord  = "discord"
)

// Source says where the commented code is: a frozen snapshot (ID = its manifest hash), a live
// session (ID = session id, Manifest = the manifest the viewer was showing), or a Discord
// Activity session (no public source: excerpts only).
type Source struct {
	Kind     string `json:"kind"`
	ID       string `json:"id,omitempty"`
	Manifest string `json:"manifest,omitempty"`
}

// Comment is one note on a line range (1-based, inclusive).
type Comment struct {
	Line    int    `json:"line"`
	End     int    `json:"end"`
	Time    int64  `json:"time"` // unix seconds
	Text    string `json:"text"`
	Excerpt string `json:"excerpt"` // the annotated lines, trimmed ("\n"-separated); may be ""
}

// File is one commented file: its path and the sha256 of the exact content commented on.
type File struct {
	Path     string    `json:"path"`
	SHA256   string    `json:"sha256"`
	Comments []Comment `json:"comments"`
}

// Set is everything in one link.
type Set struct {
	Source Source `json:"source"`
	Title  string `json:"title"`
	Author string `json:"author"` // never verified
	Files  []File `json:"files"`
}

// Error is a link that cannot be read. Its message never contains payload text.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errf(format string, a ...any) error { return &Error{fmt.Sprintf(format, a...)} }

var (
	hex64   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	session = regexp.MustCompile(`^[a-z2-7]{16,64}$`)
	b64url  = regexp.MustCompile(`^[A-Za-z0-9_-]*$`)
)

func bidi(r rune) bool {
	return r == 0x061c || r == 0x200e || r == 0x200f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) || r == 0x2028 || r == 0x2029
}

// badLine: characters never allowed in one-line fields (name, title, path).
func badLine(r rune) bool {
	return r < 0x20 || (r >= 0x7f && r <= 0x9f) || bidi(r)
}

// badText: the same, but text and excerpts may have tabs and newlines.
func badText(r rune) bool {
	return r != '\t' && r != '\n' && badLine(r)
}

func checkLine(s string, max int, what string) error {
	if len(s) > max {
		return errf("the %s is too long", what)
	}
	if !utf8.ValidString(s) {
		return errf("the %s is not valid UTF-8", what)
	}
	if strings.IndexFunc(s, badLine) >= 0 {
		return errf("the %s contains control or direction characters", what)
	}
	return nil
}

func checkText(s string, max int, what string) error {
	if len(s) > max {
		return errf("a %s is too long", what)
	}
	if !utf8.ValidString(s) {
		return errf("a %s is not valid UTF-8", what)
	}
	if strings.IndexFunc(s, badText) >= 0 {
		return errf("a %s contains control or direction characters", what)
	}
	return nil
}

func safePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, `\`) {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// Validate checks a set against the format's rules (the same rules as decoding).
func Validate(s *Set) error {
	switch s.Source.Kind {
	case KindSnapshot:
		if !hex64.MatchString(s.Source.ID) {
			return errf("the snapshot id is not valid")
		}
	case KindLive:
		if !session.MatchString(s.Source.ID) || !hex64.MatchString(s.Source.Manifest) {
			return errf("the live session is not valid")
		}
	case KindDiscord:
	default:
		return errf("unknown source")
	}
	if err := checkLine(s.Title, MaxTitle, "title"); err != nil {
		return err
	}
	if err := checkLine(s.Author, MaxAuthor, "name"); err != nil {
		return err
	}
	if len(s.Files) < 1 {
		return errf("the comment link has no comments")
	}
	if len(s.Files) > MaxFiles {
		return errf("too many files (at most %d)", MaxFiles)
	}
	seen := map[string]bool{}
	total := 0
	var base int64 = -1
	for _, f := range s.Files {
		if err := checkLine(f.Path, MaxPath, "file path"); err != nil {
			return err
		}
		if !safePath(f.Path) {
			return errf("a file path is not valid")
		}
		if seen[f.Path] {
			return errf("a file is listed twice")
		}
		seen[f.Path] = true
		if !hex64.MatchString(f.SHA256) {
			return errf("a file hash is not valid")
		}
		if len(f.Comments) < 1 {
			return errf("a file has no comments")
		}
		total += len(f.Comments)
		if total > MaxComments {
			return errf("too many comments (at most %d)", MaxComments)
		}
		for _, c := range f.Comments {
			if c.Line < 1 || c.End < c.Line || c.End-c.Line > MaxSpan || c.End > MaxLine {
				return errf("a comment has an invalid line range")
			}
			if c.Time < 0 {
				return errf("a comment has an invalid time")
			}
			if err := checkText(c.Text, MaxText, "comment"); err != nil {
				return err
			}
			if err := checkText(c.Excerpt, MaxExcerpt, "context excerpt"); err != nil {
				return err
			}
			if base < 0 || c.Time < base {
				base = c.Time
			}
		}
	}
	if base > MaxTime {
		return errf("a comment has an invalid time")
	}
	for _, f := range s.Files {
		for _, c := range f.Comments {
			if c.Time-base > MaxDT {
				return errf("a comment has an invalid time")
			}
		}
	}
	return nil
}

// ---- body ----------------------------------------------------------------------------------------

type writer struct{ bytes.Buffer }

func (w *writer) uvarint(n uint64) {
	for n >= 0x80 {
		w.WriteByte(byte(n) | 0x80)
		n >>= 7
	}
	w.WriteByte(byte(n))
}

func (w *writer) str(s string) {
	w.uvarint(uint64(len(s)))
	w.WriteString(s)
}

func (w *writer) hash(h string) {
	b, _ := hex.DecodeString(h)
	w.Write(b)
}

// EncodeBody returns the canonical uncompressed body.
func EncodeBody(s *Set) ([]byte, error) {
	if err := Validate(s); err != nil {
		return nil, err
	}
	var w writer
	switch s.Source.Kind {
	case KindSnapshot:
		w.WriteByte(0)
		w.hash(s.Source.ID)
	case KindLive:
		w.WriteByte(1)
		w.str(s.Source.ID)
		w.hash(s.Source.Manifest)
	default:
		w.WriteByte(2)
	}
	w.str(s.Title)
	w.str(s.Author)
	var base int64 = -1
	for _, f := range s.Files {
		for _, c := range f.Comments {
			if base < 0 || c.Time < base {
				base = c.Time
			}
		}
	}
	w.uvarint(uint64(base))
	w.uvarint(uint64(len(s.Files)))
	for _, f := range s.Files {
		w.str(f.Path)
		w.hash(f.SHA256)
		w.uvarint(uint64(len(f.Comments)))
		for _, c := range f.Comments {
			w.uvarint(uint64(c.Line))
			w.uvarint(uint64(c.End - c.Line))
			w.uvarint(uint64(c.Time - base))
			w.str(c.Text)
			w.str(c.Excerpt)
		}
	}
	return w.Bytes(), nil
}

type reader struct {
	b []byte
	i int
}

var errCut = errf("the comment link is cut off")

func (r *reader) byte() (byte, error) {
	if r.i >= len(r.b) {
		return 0, errCut
	}
	r.i++
	return r.b[r.i-1], nil
}

func (r *reader) uvarint(max uint64, what string) (uint64, error) {
	var n uint64
	for k := 0; k < 8; k++ {
		x, err := r.byte()
		if err != nil {
			return 0, err
		}
		if k > 0 && x == 0 {
			return 0, errf("the comment link is malformed (a number is not in its shortest form)")
		}
		n |= uint64(x&0x7f) << (7 * k)
		if n > max {
			return 0, errf("the comment link has a %s that is too large", what)
		}
		if x < 0x80 {
			return n, nil
		}
	}
	return 0, errf("the comment link has a %s that is too large", what)
}

func (r *reader) str(max int, what string) (string, error) {
	n, err := r.uvarint(uint64(max), what)
	if err != nil {
		return "", err
	}
	if r.i+int(n) > len(r.b) {
		return "", errCut
	}
	s := r.b[r.i : r.i+int(n)]
	r.i += int(n)
	if !utf8.Valid(s) {
		return "", errf("the comment link has a %s that is not valid UTF-8", what)
	}
	return string(s), nil
}

func (r *reader) hash() (string, error) {
	if r.i+32 > len(r.b) {
		return "", errCut
	}
	h := hex.EncodeToString(r.b[r.i : r.i+32])
	r.i += 32
	return h, nil
}

// DecodeBody parses and validates an uncompressed body.
func DecodeBody(b []byte) (*Set, error) {
	r := &reader{b: b}
	s := &Set{}
	kind, err := r.byte()
	if err != nil {
		return nil, err
	}
	switch kind {
	case 0:
		s.Source.Kind = KindSnapshot
		if s.Source.ID, err = r.hash(); err != nil {
			return nil, err
		}
	case 1:
		s.Source.Kind = KindLive
		if s.Source.ID, err = r.str(64, "session id"); err != nil {
			return nil, err
		}
		if !session.MatchString(s.Source.ID) {
			return nil, errf("the live session in the comment link is not valid")
		}
		if s.Source.Manifest, err = r.hash(); err != nil {
			return nil, err
		}
	case 2:
		s.Source.Kind = KindDiscord
	default:
		return nil, errf("the comment link names an unknown kind of source")
	}
	if s.Title, err = r.str(MaxTitle, "title"); err != nil {
		return nil, err
	}
	if s.Author, err = r.str(MaxAuthor, "name"); err != nil {
		return nil, err
	}
	base, err := r.uvarint(MaxTime, "time")
	if err != nil {
		return nil, err
	}
	nf, err := r.uvarint(MaxFiles, "number of files")
	if err != nil {
		return nil, err
	}
	total := 0
	for i := 0; i < int(nf); i++ {
		var f File
		if f.Path, err = r.str(MaxPath, "file path"); err != nil {
			return nil, err
		}
		if f.SHA256, err = r.hash(); err != nil {
			return nil, err
		}
		nc, err := r.uvarint(uint64(MaxComments-total), "number of comments")
		if err != nil {
			return nil, err
		}
		total += int(nc)
		for k := 0; k < int(nc); k++ {
			var c Comment
			line, err := r.uvarint(MaxLine, "line number")
			if err != nil {
				return nil, err
			}
			span, err := r.uvarint(MaxSpan, "line range")
			if err != nil {
				return nil, err
			}
			dt, err := r.uvarint(MaxDT, "time")
			if err != nil {
				return nil, err
			}
			c.Line, c.End, c.Time = int(line), int(line+span), int64(base+dt)
			if c.Text, err = r.str(MaxText, "comment"); err != nil {
				return nil, err
			}
			if c.Excerpt, err = r.str(MaxExcerpt, "context excerpt"); err != nil {
				return nil, err
			}
			f.Comments = append(f.Comments, c)
		}
		s.Files = append(s.Files, f)
	}
	if r.i != len(r.b) {
		return nil, errf("the comment link has extra data at the end")
	}
	if err := Validate(s); err != nil {
		return nil, err
	}
	return s, nil
}

// ---- payload -------------------------------------------------------------------------------------

// Encode returns the c= value: base64url(version ‖ deflate-raw(body)).
func Encode(s *Set) (string, error) {
	body, err := EncodeBody(s)
	if err != nil {
		return "", err
	}
	var z bytes.Buffer
	z.WriteByte(FormatVersion)
	fw, _ := flate.NewWriter(&z, flate.BestCompression)
	fw.Write(body)
	fw.Close()
	return base64.RawURLEncoding.EncodeToString(z.Bytes()), nil
}

// Decode reads a c= value, refusing anything over the limits (the inflated size is capped, so a
// small link cannot unpack into a large body).
func Decode(payload string) (*Set, error) {
	if payload == "" {
		return nil, errf("the comment link is empty")
	}
	if len(payload) > MaxPayloadChars {
		return nil, errf("the comment link is too long")
	}
	if !b64url.MatchString(payload) || len(payload)%4 == 1 {
		return nil, errf("the comment link is damaged (it has characters a link cannot have)")
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, errf("the comment link is damaged (it has characters a link cannot have)")
	}
	if len(raw) < 2 {
		return nil, errCut
	}
	if raw[0] != FormatVersion {
		return nil, errf("this comment link uses format %d, which this codeshow does not know (it reads format %d); a newer codeshow may open it", raw[0], FormatVersion)
	}
	body, err := Inflate(raw[1:], MaxInflated)
	if err != nil {
		return nil, err
	}
	return DecodeBody(body)
}

// Inflate unpacks raw deflate data, at most max bytes; data after the end of the stream is an error.
func Inflate(z []byte, max int) ([]byte, error) {
	br := bytes.NewReader(z)
	fr := flate.NewReader(br)
	defer fr.Close()
	body, err := io.ReadAll(io.LimitReader(fr, int64(max)+1))
	if len(body) > max {
		return nil, errf("the comment link is too large once unpacked")
	}
	if err != nil {
		return nil, errf("the comment link is damaged (it could not be unpacked)")
	}
	if br.Len() != 0 {
		return nil, errf("the comment link is damaged (it could not be unpacked)")
	}
	return body, nil
}

// PayloadOf finds the c= value in a link, a fragment ("#c=…", "c=…") or a bare value.
func PayloadOf(link string) (string, bool) {
	s := strings.TrimSpace(link)
	frag := s
	hash := strings.IndexByte(s, '#')
	if hash >= 0 {
		frag = s[hash+1:]
	}
	// Like the browser's URLSearchParams: a malformed other parameter (a ";", a bad escape) does
	// not hide c= (ParseQuery keeps the pairs it could read).
	if q, _ := url.ParseQuery(frag); q.Has("c") {
		return q.Get("c"), true
	}
	if hash < 0 && s != "" && b64url.MatchString(s) {
		return s, true
	}
	return "", false
}

// ---- for readers -----------------------------------------------------------------------------------

// Count is the number of comments in all files.
func (s *Set) Count() int {
	n := 0
	for _, f := range s.Files {
		n += len(f.Comments)
	}
	return n
}

// Sorted returns the files sorted by path (their comments by line), for printing.
func (s *Set) Sorted() []File {
	out := append([]File(nil), s.Files...)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	for i := range out {
		cs := append([]Comment(nil), out[i].Comments...)
		sort.SliceStable(cs, func(a, b int) bool { return cs[a].Line < cs[b].Line })
		out[i].Comments = cs
	}
	return out
}

// IsError reports whether err is a link error (as opposed to an I/O problem).
func IsError(err error) bool {
	var e *Error
	return errors.As(err, &e)
}
