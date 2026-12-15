// Package history is the streamer's local record of shares, kept on their own machine and
// written by both the Neovim plugin (Lua) and the codeshow CLI:
//
//	<state dir>/history.jsonl  one JSON event per line ("start", "stop", "ended"), appended,
//	                           bounded to the last MaxLines lines
//	<state dir>/active.json    the shares that are live until :Codeshow stop (at most one per
//	                           project root), rewritten atomically
//
// The state dir is $XDG_STATE_HOME/codeshow (when set and absolute), else
// ~/.local/state/codeshow (macOS too), %LOCALAPPDATA%\codeshow on Windows. Files are 0600, the
// folder 0700. Keys and tokens are never stored here.
package history

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

// MaxLines bounds history.jsonl: after an append the file keeps only the newest MaxLines lines.
const MaxLines = 1000

// Event names.
const (
	EventStart = "start"
	EventStop  = "stop"
	EventEnded = "ended"
)

// Event is one line of history.jsonl. Empty fields are omitted; unknown fields are ignored.
type Event struct {
	V          int    `json:"v"`
	T          string `json:"t"` // RFC 3339, UTC
	Event      string `json:"event"`
	Server     string `json:"server,omitempty"`
	Project    string `json:"project,omitempty"`
	Root       string `json:"root,omitempty"`
	Session    string `json:"session,omitempty"`
	Link       string `json:"link,omitempty"`
	Throwaway  bool   `json:"throwaway,omitempty"`
	Anonymous  bool   `json:"anonymous,omitempty"`
	Discord    bool   `json:"discord,omitempty"`
	FrozenLink string `json:"frozen_link,omitempty"`
	Deleted    bool   `json:"deleted,omitempty"`
	Reason     string `json:"reason,omitempty"`
}

// Time is the event's time (zero if missing or malformed).
func (e Event) Time() time.Time {
	t, err := time.Parse(time.RFC3339, e.T)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Share is one entry of active.json: a share that stays live until it is stopped.
type Share struct {
	Root      string `json:"root"`
	Server    string `json:"server"`
	Session   string `json:"session"`
	Link      string `json:"link,omitempty"`
	Title     string `json:"title,omitempty"`
	Throwaway bool   `json:"throwaway,omitempty"`
	Anonymous bool   `json:"anonymous,omitempty"`
	Started   string `json:"started,omitempty"`

	raw json.RawMessage // as read, so fields this version does not know survive a rewrite
}

// Dir is the state folder (see the package comment).
func Dir() string {
	if x := os.Getenv("XDG_STATE_HOME"); x != "" && filepath.IsAbs(x) {
		return filepath.Join(x, "codeshow")
	}
	if runtime.GOOS == "windows" {
		if a := os.Getenv("LOCALAPPDATA"); a != "" {
			return filepath.Join(a, "codeshow")
		}
	}
	home := os.Getenv("HOME")
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return filepath.Join(home, ".local", "state", "codeshow")
}

// HistoryFile and ActiveFile are the two files in Dir.
func HistoryFile() string { return filepath.Join(Dir(), "history.jsonl") }
func ActiveFile() string  { return filepath.Join(Dir(), "active.json") }

func ensureDir() error {
	d := Dir()
	if err := os.MkdirAll(d, 0o700); err != nil {
		return err
	}
	return os.Chmod(d, 0o700)
}

// Append adds an event (v and t are filled in when missing) and trims the file to MaxLines.
func Append(e Event) error {
	if e.V == 0 {
		e.V = 1
	}
	if e.T == "" {
		e.T = time.Now().UTC().Format(time.RFC3339)
	}
	e.Server = strings.TrimRight(e.Server, "/")
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := ensureDir(); err != nil {
		return err
	}
	f, err := os.OpenFile(HistoryFile(), os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	_, err = f.Write(append(b, '\n')) // one write: O_APPEND keeps concurrent writers' lines whole
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return trim()
}

// trim rewrites history.jsonl with its last MaxLines lines when it has more.
func trim() error {
	b, err := os.ReadFile(HistoryFile())
	if err != nil {
		return err
	}
	lines := bytes.SplitAfter(b, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	if len(lines) <= MaxLines {
		return nil
	}
	return writeAtomic(HistoryFile(), bytes.Join(lines[len(lines)-MaxLines:], nil))
}

// writeAtomic replaces p with b through a 0600 temp file in the same folder and a rename.
func writeAtomic(p string, b []byte) error {
	if err := ensureDir(); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".tmp*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after the rename
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// ReadEvents returns the events in file order. A missing file is no events; lines that are not
// a JSON object with an event name are skipped.
func ReadEvents() ([]Event, error) {
	f, err := os.Open(HistoryFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Event
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] != '{' {
			continue
		}
		var e Event
		if json.Unmarshal(line, &e) != nil || e.Event == "" {
			continue
		}
		out = append(out, e)
	}
	if err := sc.Err(); err != nil && !errors.Is(err, bufio.ErrTooLong) {
		return out, err
	}
	return out, nil
}

// Clear empties history.jsonl (active.json is kept: those shares are still live).
func Clear() error {
	if _, err := os.Stat(HistoryFile()); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return writeAtomic(HistoryFile(), nil)
}

type activeFile struct {
	V      int               `json:"v"`
	Shares []json.RawMessage `json:"shares"`
}

// Active returns the shares in active.json (none if it does not exist).
func Active() ([]Share, error) {
	b, err := os.ReadFile(ActiveFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return nil, nil
	}
	var af activeFile
	if err := json.Unmarshal(b, &af); err != nil {
		return nil, errors.New(ActiveFile() + ": " + err.Error())
	}
	var out []Share
	for _, r := range af.Shares {
		var s Share
		if json.Unmarshal(r, &s) != nil || s.Session == "" {
			continue
		}
		s.raw = r
		s.Server = strings.TrimRight(s.Server, "/")
		out = append(out, s)
	}
	return out, nil
}

func writeActive(shares []Share) error {
	af := activeFile{V: 1, Shares: []json.RawMessage{}}
	for _, s := range shares {
		r := s.raw
		if r == nil {
			var err error
			if r, err = json.Marshal(s); err != nil {
				return err
			}
		}
		af.Shares = append(af.Shares, r)
	}
	b, err := json.MarshalIndent(af, "", "  ")
	if err != nil {
		return err
	}
	return writeAtomic(ActiveFile(), append(b, '\n'))
}

// SetActive records s as the live share of its root (replacing any other share of that root
// or with the same session).
func SetActive(s Share) error {
	list, err := Active()
	if err != nil {
		return err
	}
	s.raw = nil
	s.Root = filepath.Clean(s.Root)
	s.Server = strings.TrimRight(s.Server, "/")
	if s.Started == "" {
		s.Started = time.Now().UTC().Format(time.RFC3339)
	}
	keep := list[:0]
	for _, x := range list {
		if x.Session != s.Session && !samePath(x.Root, s.Root) {
			keep = append(keep, x)
		}
	}
	return writeActive(append(keep, s))
}

// RemoveActive drops the share with that session id. It reports whether one was there.
func RemoveActive(session string) (bool, error) {
	list, err := Active()
	if err != nil {
		return false, err
	}
	keep, found := list[:0], false
	for _, x := range list {
		if x.Session == session {
			found = true
			continue
		}
		keep = append(keep, x)
	}
	if !found {
		return false, nil
	}
	return true, writeActive(keep)
}

// Kinds of entry.
const (
	KindLive     = "live"     // in active.json (or live on the server)
	KindSnapshot = "snapshot" // stopped: a frozen snapshot link
	KindDeleted  = "deleted"  // throwaway, stopped or ended: the code is gone
	KindDiscord  = "discord"  // a Discord Activity session: no link
	KindEnded    = "ended"    // ended by the server (idle timeout, takedown, stopped elsewhere)
	KindUnknown  = "unknown"  // started, not active, no stop recorded: may have ended
	KindGone     = "gone"     // checked: no longer on the server (set by the CLI's merge)
)

// Entry is one share, merged from its events and active.json.
type Entry struct {
	Time      time.Time // when it started
	Project   string
	Root      string
	Server    string
	Session   string
	Link      string // the best link: live while active, frozen after stop, "" if none
	Kind      string
	Throwaway bool
	Anonymous bool
	Discord   bool
	Reason    string // why the server ended it, if it did
	Live      string // the live link, even when Link is something else
	Frozen    string // the frozen link, if any
}

// Entries merges events and active shares into one entry per session, newest first.
func Entries(events []Event, active []Share) []Entry {
	type acc struct {
		Entry
		started, stopped, ended bool
	}
	by := map[string]*acc{}
	var order []*acc
	get := func(id string, t time.Time) *acc {
		if id != "" {
			if a, ok := by[id]; ok {
				return a
			}
		}
		a := &acc{}
		a.Session, a.Time = id, t
		order = append(order, a)
		if id != "" {
			by[id] = a
		}
		return a
	}
	fill := func(dst *string, v string) {
		if *dst == "" {
			*dst = v
		}
	}
	for _, e := range events {
		if e.Session == "" && e.Event != EventStart {
			continue // a stop we cannot tie to a share
		}
		t := e.Time()
		a := get(e.Session, t)
		if e.Event == EventStart && !t.IsZero() {
			a.Time = t
			a.started = true
		} else if a.Time.IsZero() || (!a.started && !t.IsZero() && t.Before(a.Time)) {
			a.Time = t
		}
		fill(&a.Project, e.Project)
		fill(&a.Root, e.Root)
		fill(&a.Server, strings.TrimRight(e.Server, "/"))
		if e.Link != "" {
			a.Live = e.Link
		}
		a.Throwaway = a.Throwaway || e.Throwaway
		a.Anonymous = a.Anonymous || e.Anonymous
		a.Discord = a.Discord || e.Discord
		switch e.Event {
		case EventStop:
			a.stopped = true
			if e.FrozenLink != "" {
				a.Frozen = e.FrozenLink
			}
			if e.Deleted {
				a.Throwaway = true
			}
		case EventEnded:
			a.ended = true
			fill(&a.Reason, e.Reason)
			if e.FrozenLink != "" {
				a.Frozen = e.FrozenLink
			}
			if e.Deleted {
				a.Throwaway = true
			}
		}
	}
	live := map[string]bool{}
	for _, s := range active {
		a := get(s.Session, parseTime(s.Started))
		if a.Time.IsZero() {
			a.Time = parseTime(s.Started)
		}
		fill(&a.Project, s.Title)
		fill(&a.Root, s.Root)
		fill(&a.Server, s.Server)
		if s.Link != "" {
			a.Live = s.Link
		}
		a.Throwaway = a.Throwaway || s.Throwaway
		a.Anonymous = a.Anonymous || s.Anonymous
		live[s.Session] = true
	}
	out := make([]Entry, 0, len(order))
	for _, a := range order {
		e := a.Entry
		switch {
		case live[e.Session]:
			e.Kind, e.Link = KindLive, e.Live
		case e.Discord:
			e.Kind = KindDiscord
		case (a.stopped || a.ended) && e.Throwaway:
			e.Kind = KindDeleted
		case e.Frozen != "":
			e.Kind, e.Link = KindSnapshot, e.Frozen
		case a.ended:
			e.Kind = KindEnded
		case a.stopped:
			e.Kind = KindEnded // stopped without a frozen link recorded
		default:
			e.Kind = KindUnknown
			if !e.Throwaway { // a throwaway with no end recorded (Neovim crashed): its code is gone or soon will be
				e.Link = e.Live
			}
		}
		if e.Project == "" && e.Root != "" {
			e.Project = filepath.Base(e.Root)
		}
		out = append(out, e)
	}
	// Newest first; equal times: the later-recorded share first.
	idx := make([]int, len(out))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool {
		a, b := out[idx[i]].Time, out[idx[j]].Time
		if !a.Equal(b) {
			return a.After(b)
		}
		return idx[i] > idx[j]
	})
	sorted := make([]Entry, len(out))
	for i, k := range idx {
		sorted[i] = out[k]
	}
	return sorted
}

func parseTime(s string) time.Time {
	t, _ := time.Parse(time.RFC3339, s)
	return t
}

// Contains reports whether dir is root or inside it, with symlinks resolved on both sides
// (case-insensitive on macOS and Windows).
func Contains(root, dir string) bool {
	if root == "" || dir == "" {
		return false
	}
	r, d := realpath(root), realpath(dir)
	if samePath(r, d) {
		return true
	}
	pre := r
	if !strings.HasSuffix(pre, string(filepath.Separator)) {
		pre += string(filepath.Separator)
	}
	if len(d) <= len(pre) {
		return false
	}
	if foldCase() {
		return strings.EqualFold(d[:len(pre)], pre)
	}
	return d[:len(pre)] == pre
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if foldCase() {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func foldCase() bool { return runtime.GOOS == "darwin" || runtime.GOOS == "windows" }

func realpath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	return filepath.Clean(p)
}
