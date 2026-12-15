// Package live is the real-time layer shared by the server and `codeshow agent` (D190–): the
// messages on the editor and viewer WebSockets, and the unsaved-buffer model both sides apply
// them to.
//
// A buffer is the streamer's unsaved text of one shared file, as lines (no line endings). It is
// sent once in full ("buf"), then as line-range edits ("edit": replace lines [S, E) with Lines),
// each with the next version number. A version gap or an edit that does not fit is answered with
// "resync", and the editor side sends the whole buffer again. Unsaved text is never part of a
// manifest or a frozen snapshot, so it is not hash-verified; the viewer says "unsaved".
package live

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
)

// Message types.
const (
	TBuf    = "buf"    // the whole buffer (editor → server → viewer)
	TEdit   = "edit"   // replace lines [S, E) with Lines (editor → server → viewer)
	TDrop   = "drop"   // the buffer is no longer live (saved, held back, closed, typing off)
	TSaved  = "saved"  // editor → server: the buffer was written with this sha256 (drop it once the manifest has it)
	TCursor = "cur"    // the cursor, selection and visible range
	TState  = "state"  // server → viewer: live.json
	TResync = "resync" // server → editor: send this buffer in full
	TLimit  = "limit"  // server → editor: a limit was hit (Error says which); the buffer is dropped
	TError  = "error"  // server → editor: a bad message; Error says why
	TPing   = "ping"
	TPong   = "pong"
	TReload = "reload" // server → viewer: re-read the state (the session changed outside the hub)
)

// Selection is the visual selection in the shared file (1-based lines and columns; Mode "v", "V"
// or "\x16" for blockwise, sent as "b").
type Selection struct {
	Line    int    `json:"line"`
	Col     int    `json:"col"`
	EndLine int    `json:"end_line"`
	EndCol  int    `json:"end_col"`
	Mode    string `json:"mode,omitempty"`
}

// Cursor is the streamer's position. Private: in a file that isn't shared (nothing else is sent).
// An empty cursor: nothing shared in view.
type Cursor struct {
	File    string     `json:"file,omitempty"`
	Line    int        `json:"line,omitempty"`
	Col     int        `json:"col,omitempty"`
	Top     int        `json:"top,omitempty"`
	Bottom  int        `json:"bottom,omitempty"`
	Sel     *Selection `json:"sel,omitempty"`
	Private bool       `json:"private,omitempty"`
}

// Msg is one message on either WebSocket (and in the HTTP fallback's batches).
type Msg struct {
	T      string   `json:"t"`
	Path   string   `json:"path,omitempty"`
	V      int64    `json:"v,omitempty"`
	S      int      `json:"s,omitempty"`
	E      int      `json:"e,omitempty"`
	Lines  []string `json:"lines,omitempty"`
	SHA256 string   `json:"sha256,omitempty"`
	Cursor *Cursor  `json:"cursor,omitempty"`
	// Dirty (server → viewer): the buffer differs from the file's saved version.
	Dirty *bool  `json:"dirty,omitempty"`
	Error string `json:"error,omitempty"`
	// State (server → viewer "state"): live.json, already encoded.
	State any `json:"state,omitempty"`
}

// Buffer is one unsaved buffer.
type Buffer struct {
	Lines []string
	V     int64
	Size  int // bytes of the text (lines + newlines)
}

// ErrResync: the message does not apply to this buffer (version gap, range out of bounds).
var ErrResync = errors.New("resync")

// Apply applies a buf or edit message, returning the buffer to use (a buf replaces it). A nil
// buffer accepts only a buf.
func Apply(b *Buffer, m *Msg) (*Buffer, error) {
	switch m.T {
	case TBuf:
		lines := append([]string(nil), m.Lines...)
		if len(lines) == 0 {
			lines = []string{""}
		}
		return &Buffer{Lines: lines, V: m.V, Size: size(lines)}, nil
	case TEdit:
		if b == nil || m.V != b.V+1 || m.S < 0 || m.E < m.S || m.E > len(b.Lines) {
			return b, ErrResync
		}
		removed := 0
		for _, l := range b.Lines[m.S:m.E] {
			removed += len(l) + 1
		}
		added := 0
		for _, l := range m.Lines {
			added += len(l) + 1
		}
		out := make([]string, 0, len(b.Lines)-(m.E-m.S)+len(m.Lines))
		out = append(out, b.Lines[:m.S]...)
		out = append(out, m.Lines...)
		out = append(out, b.Lines[m.E:]...)
		n := b.Size - removed + added
		if len(out) == 0 {
			out, n = []string{""}, 1 // Neovim's empty buffer: one empty line
		}
		b.Lines, b.V, b.Size = out, m.V, n
		return b, nil
	}
	return b, ErrResync
}

// EditSize is roughly how many bytes an edit adds (for limits checked before applying it).
func EditSize(m *Msg) int {
	n := 0
	for _, l := range m.Lines {
		n += len(l) + 1
	}
	return n
}

func size(lines []string) int {
	n := 0
	for _, l := range lines {
		n += len(l) + 1
	}
	return n
}

// Text is the buffer as file content, with a final newline (as Neovim writes it by default).
func (b *Buffer) Text() string {
	return strings.Join(b.Lines, "\n") + "\n"
}

// Matches reports whether the buffer's text has the given sha256 as written (with or without
// the final newline, so 'noeol' files count as saved too).
func (b *Buffer) Matches(sha string) bool {
	if sha == "" {
		return false
	}
	t := b.Text()
	if hash(t) == sha {
		return true
	}
	return hash(t[:len(t)-1]) == sha
}

func hash(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}
