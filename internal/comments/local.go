package comments

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
)

// Local file states.
const (
	StatusSame    = "same"    // the local file is the commented content (same sha256)
	StatusChanged = "changed" // it differs: lines are mapped best-effort
	StatusMissing = "missing" // no such file under the folder
)

// How a comment's lines were found in a changed file.
const (
	MapExact = "exact" // same file: the lines are the commented ones
	MapMoved = "moved" // the excerpt was found (at the same or other lines)
	MapGuess = "guess" // not found (or no excerpt): the original line numbers, clamped
)

// PlacedComment is a comment with its lines in the local file.
type PlacedComment struct {
	Comment
	OrigLine int    `json:"orig_line"`
	OrigEnd  int    `json:"orig_end"`
	Mapped   string `json:"mapped"`
}

// PlacedFile is a commented file matched against a local folder.
type PlacedFile struct {
	Path     string          `json:"path"`
	SHA256   string          `json:"sha256"`
	Local    string          `json:"local"` // absolute path ("" when missing)
	Status   string          `json:"status"`
	Comments []PlacedComment `json:"comments"`
}

// MaxLocalFile: larger local files are not read for mapping (they count as changed).
const MaxLocalFile = 16 << 20

// Place matches each file of s against root (paths are relative to it) and maps comment lines
// into the local file when it differs from the commented content. Files that would resolve
// outside root (a symlink, for instance) are treated as missing.
func Place(s *Set, root string) []PlacedFile {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		absRoot = root
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		realRoot = absRoot
	}
	var out []PlacedFile
	for _, f := range s.Sorted() {
		pf := PlacedFile{Path: f.Path, SHA256: f.SHA256, Status: StatusMissing}
		local := filepath.Join(absRoot, filepath.FromSlash(f.Path))
		var data []byte
		if real, err := filepath.EvalSymlinks(local); err == nil && within(realRoot, real) {
			if st, err := os.Stat(real); err == nil && st.Mode().IsRegular() && st.Size() <= MaxLocalFile {
				if b, err := os.ReadFile(real); err == nil {
					data = b
					pf.Local = local
				}
			} else if err == nil && st.Mode().IsRegular() {
				pf.Local = local
				pf.Status = StatusChanged
			}
		}
		if data != nil {
			sum := sha256.Sum256(data)
			if hex.EncodeToString(sum[:]) == f.SHA256 {
				pf.Status = StatusSame
			} else {
				pf.Status = StatusChanged
			}
		}
		lines := splitLines(data)
		for _, c := range f.Comments {
			pc := PlacedComment{Comment: c, OrigLine: c.Line, OrigEnd: c.End, Mapped: MapExact}
			switch pf.Status {
			case StatusSame:
			case StatusChanged:
				if at := findExcerpt(lines, c.Excerpt, c.Line); at > 0 {
					pc.Mapped = MapMoved
					pc.Line, pc.End = at, at+(c.End-c.Line)
				} else {
					pc.Mapped = MapGuess
				}
				if n := len(lines); n > 0 {
					pc.Line = min(pc.Line, n)
					pc.End = max(pc.Line, min(pc.End, n))
				}
			default:
				pc.Mapped = MapGuess
			}
			pf.Comments = append(pf.Comments, pc)
		}
		out = append(out, pf)
	}
	return out
}

func within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	s := strings.TrimSuffix(string(b), "\n")
	ls := strings.Split(s, "\n")
	for i, l := range ls {
		ls[i] = strings.TrimSuffix(l, "\r")
	}
	return ls
}

// norm is how excerpt lines and local lines are compared: tabs as two spaces (as in excerpts),
// surrounding whitespace removed.
func norm(s string) string {
	return strings.TrimSpace(strings.ReplaceAll(s, "\t", "  "))
}

// findExcerpt returns the 1-based line where the excerpt's lines start in lines, the match
// nearest to near (earlier on a tie), or 0. A line that ends in "…" was cut: it matches a line
// that starts with the rest. An excerpt with no non-blank line is never matched.
func findExcerpt(lines []string, excerpt string, near int) int {
	if strings.TrimSpace(excerpt) == "" {
		return 0
	}
	ex := strings.Split(excerpt, "\n")
	for i := range ex {
		ex[i] = norm(ex[i])
	}
	match := func(at int) bool { // at: 0-based
		if at+len(ex) > len(lines) {
			return false
		}
		for k, e := range ex {
			l := norm(lines[at+k])
			if cut, ok := strings.CutSuffix(e, "…"); ok {
				if !strings.HasPrefix(l, strings.TrimSpace(cut)) {
					return false
				}
			} else if l != e {
				return false
			}
		}
		return true
	}
	best, bestDist := 0, -1
	for at := 0; at < len(lines); at++ {
		if match(at) {
			d := at + 1 - near
			if d < 0 {
				d = -d
			}
			if bestDist < 0 || d < bestDist {
				best, bestDist = at+1, d
			}
		}
	}
	return best
}
