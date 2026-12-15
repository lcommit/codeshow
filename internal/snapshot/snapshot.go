// Package snapshot implements the content-addressed snapshot format shared by the server, the
// Pages exporter and the viewer (docs/SNAPSHOT-FORMAT.md): blobs named by the sha256 of their
// bytes and a manifest whose own sha256 is the snapshot id.
package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Version is the only manifest version this package reads and writes.
const Version = 1

// File is one manifest entry.
type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest is the snapshot description. Field order is the serialisation order.
type Manifest struct {
	Version int    `json:"version"`
	Title   string `json:"title"`
	Started string `json:"started,omitempty"`
	Ended   string `json:"ended,omitempty"`
	Files   []File `json:"files"`
}

// Hash returns the lowercase hex sha256 of b.
func Hash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// IsHash reports whether s is 64 lowercase hex characters.
func IsHash(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// ValidPath reports whether p is a safe manifest path: relative, '/'-separated, no empty, '.'
// or '..' segments, no backslash, NUL or other control characters, at most 4096 bytes.
func ValidPath(p string) bool {
	if p == "" || len(p) > 4096 || strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// FormatTime renders t the way manifests store times (RFC 3339, UTC, seconds).
func FormatTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }

// Validate checks version, entries, sort order, duplicates and file/folder clashes. It sorts
// nothing: Encode sorts, Validate is for manifests read back from bytes.
func (m *Manifest) Validate() error {
	if m.Version != Version {
		return fmt.Errorf("unsupported manifest version %d", m.Version)
	}
	files := make(map[string]bool, len(m.Files))
	for i, f := range m.Files {
		if !ValidPath(f.Path) {
			return fmt.Errorf("invalid path %q", f.Path)
		}
		if !IsHash(f.SHA256) {
			return fmt.Errorf("%s: invalid sha256", f.Path)
		}
		if f.Size < 0 {
			return fmt.Errorf("%s: negative size", f.Path)
		}
		if i > 0 && m.Files[i-1].Path >= f.Path {
			return fmt.Errorf("files are not sorted or contain a duplicate at %q", f.Path)
		}
		files[f.Path] = true
	}
	for _, f := range m.Files {
		segs := strings.Split(f.Path, "/")
		for i := 1; i < len(segs); i++ {
			if dir := strings.Join(segs[:i], "/"); files[dir] {
				return fmt.Errorf("%q is used as both a file and a folder", dir)
			}
		}
	}
	return nil
}

// Encode sorts the files, validates, and returns the canonical bytes and their hash (the id).
func (m *Manifest) Encode() ([]byte, string, error) {
	if m.Version == 0 {
		m.Version = Version
	}
	if m.Files == nil {
		m.Files = []File{}
	}
	sort.Slice(m.Files, func(i, j int) bool { return m.Files[i].Path < m.Files[j].Path })
	if err := m.Validate(); err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, "", err
	}
	b := bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
	return b, Hash(b), nil
}

// Decode parses manifest bytes and checks them against the expected id (if non-empty).
func Decode(b []byte, id string) (*Manifest, error) {
	if id != "" && Hash(b) != id {
		return nil, errors.New("manifest hash mismatch")
	}
	var m Manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("manifest: %w", err)
	}
	if err := m.Validate(); err != nil {
		return nil, err
	}
	return &m, nil
}

// Lookup returns the entry for path, using binary search on the sorted file list.
func (m *Manifest) Lookup(path string) (File, bool) {
	i := sort.Search(len(m.Files), func(i int) bool { return m.Files[i].Path >= path })
	if i < len(m.Files) && m.Files[i].Path == path {
		return m.Files[i], true
	}
	return File{}, false
}

// HasBlob reports whether any entry references the blob hash.
func (m *Manifest) HasBlob(sha string) bool {
	for _, f := range m.Files {
		if f.SHA256 == sha {
			return true
		}
	}
	return false
}

// TotalSize is the sum of all entry sizes.
func (m *Manifest) TotalSize() int64 {
	var n int64
	for _, f := range m.Files {
		n += f.Size
	}
	return n
}

// CleanText removes control characters (C0, DEL, C1: terminal escape sequences) and Unicode
// bidirectional overrides from user-supplied text such as titles and excluded-file names, so it
// cannot hide or reorder lines in a terminal review or a web page.
func CleanText(s string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f):
			return -1
		case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069, r == 0x200e, r == 0x200f, r == 0x061c:
			return -1
		}
		return r
	}, s)
}
