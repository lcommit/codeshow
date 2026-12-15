package main

// Streamer commands over the local share history (internal/history): `codeshow history`,
// `codeshow link` and `codeshow stop`. The key is sent to the streamer's own server and never
// printed, logged or stored.

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/lcommit/codeshow/internal/history"
	"github.com/lcommit/codeshow/internal/userconfig"
)

// errQuiet: exit 1, the command already said why.
var errQuiet = errors.New("")

// row is a history entry with what the server said about it.
type row struct {
	history.Entry
	OnServer *bool  // nil: not checked
	Source   string // "local" or "server"
}

// streamerServer is the server the streamer shares to: $CODESHOW_SERVER, else config.toml.
func streamerServer() string {
	s := os.Getenv("CODESHOW_SERVER")
	if s == "" {
		if c, _, err := userconfig.Load(); err == nil && c != nil {
			s = c.Server
		}
	}
	return strings.TrimRight(strings.TrimSpace(s), "/")
}

// apiStatus is apiCall with a timeout and the HTTP status (the key never appears in errors).
func apiStatus(method, url, key string, timeout time.Duration, out any) (int, error) {
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	res, err := (&http.Client{Timeout: timeout}).Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode >= 300 {
		var e struct{ Error string }
		_ = json.Unmarshal(b, &e)
		if e.Error == "" {
			e.Error = http.StatusText(res.StatusCode)
		}
		return res.StatusCode, fmt.Errorf("HTTP %d %s", res.StatusCode, e.Error)
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return res.StatusCode, fmt.Errorf("unexpected reply: %v", err)
		}
	}
	return res.StatusCode, nil
}

type serverSession struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Started    string `json:"started"`
	Ended      bool   `json:"ended"`
	Link       string `json:"link"`
	FrozenLink string `json:"frozen_link"`
	Throwaway  bool   `json:"throwaway"`
}

func serverSessions(base, key string) ([]serverSession, error) {
	var list struct {
		Sessions []serverSession `json:"sessions"`
	}
	if _, err := apiStatus("GET", base+"/api/v1/sessions", key, 5*time.Second, &list); err != nil {
		return nil, err
	}
	return list.Sessions, nil
}

func localRows() ([]row, error) {
	ev, err := history.ReadEvents()
	if err != nil {
		return nil, err
	}
	act, err := history.Active()
	if err != nil {
		return nil, err
	}
	var rows []row
	for _, e := range history.Entries(ev, act) {
		rows = append(rows, row{Entry: e, Source: "local"})
	}
	return rows, nil
}

// mergeServer checks the local rows for that server against its list and adds the sessions
// only the server knows (shares from another computer). Rows for other servers, Discord and
// anonymous shares (not the key's account) stay unchecked.
func mergeServer(rows []row, base string, list []serverSession) []row {
	on := map[string]serverSession{}
	for _, s := range list {
		on[s.ID] = s
	}
	seen := map[string]bool{}
	yes, no := true, false
	for i := range rows {
		r := &rows[i]
		if r.Server != base || r.Session == "" || r.Discord || r.Anonymous {
			continue
		}
		seen[r.Session] = true
		s, ok := on[r.Session]
		if !ok {
			r.OnServer = &no
			if r.Kind != history.KindDeleted {
				r.Kind, r.Link = history.KindGone, ""
			}
			continue
		}
		r.OnServer = &yes
		switch {
		case !s.Ended:
			r.Kind, r.Link = history.KindLive, firstNonEmpty(r.Live, s.Link)
		case s.FrozenLink != "":
			r.Kind, r.Link, r.Frozen = history.KindSnapshot, s.FrozenLink, s.FrozenLink
		default:
			r.Kind, r.Link = history.KindEnded, ""
		}
	}
	for _, s := range list {
		if seen[s.ID] {
			continue
		}
		t, _ := time.Parse(time.RFC3339, s.Started)
		e := history.Entry{Time: t, Project: s.Title, Server: base, Session: s.ID, Throwaway: s.Throwaway, Live: s.Link}
		switch {
		case !s.Ended:
			e.Kind, e.Link = history.KindLive, s.Link
		case s.FrozenLink != "":
			e.Kind, e.Link, e.Frozen = history.KindSnapshot, s.FrozenLink, s.FrozenLink
		default:
			e.Kind = history.KindEnded
		}
		rows = insertByTime(rows, row{Entry: e, OnServer: &yes, Source: "server"})
	}
	return rows
}

func insertByTime(rows []row, r row) []row {
	i := 0
	for i < len(rows) && !rows[i].Time.Before(r.Time) {
		i++
	}
	rows = append(rows, row{})
	copy(rows[i+1:], rows[i:])
	rows[i] = r
	return rows
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func kindText(r row) string {
	switch r.Kind {
	case history.KindLive:
		if r.Throwaway {
			return "live now (throwaway)"
		}
		return "live now"
	case history.KindSnapshot:
		return "snapshot"
	case history.KindDeleted:
		return "throwaway — deleted"
	case history.KindDiscord:
		return "Discord (no link)"
	case history.KindEnded:
		if r.Reason != "" {
			return "ended on the server (" + clean(r.Reason) + ")"
		}
		return "ended on the server"
	case history.KindGone:
		return "gone from the server"
	}
	return "may have ended"
}

func projectText(r row) string {
	p := clean(r.Project)
	if p == "" {
		p = "(untitled)"
	}
	if r.Source == "server" {
		p += " (from the server)"
	}
	return p
}

// when is a short local time: "today 17:02", "yesterday 09:15", "Dec 3 17:02", "2025-12-03".
func when(t, now time.Time) string {
	if t.IsZero() {
		return "?"
	}
	t, now = t.Local(), now.Local()
	day := func(t time.Time) string { return t.Format("2006-01-02") }
	switch {
	case day(t) == day(now):
		return "today " + t.Format("15:04")
	case day(t.AddDate(0, 0, 1)) == day(now):
		return "yesterday " + t.Format("15:04")
	case t.Year() == now.Year():
		return t.Format("Jan 2 15:04")
	}
	return t.Format("2006-01-02")
}

// clean drops control and formatting characters (titles come from the server and the plugin).
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, s)
}

func absDir(arg string) (string, error) {
	if arg == "" {
		arg = "."
	}
	d, err := filepath.Abs(arg)
	if err != nil {
		return "", err
	}
	if r, err := filepath.EvalSymlinks(d); err == nil {
		d = r
	}
	return d, nil
}

func cmdHistory(args []string) error {
	fset := flag.NewFlagSet("history", flag.ExitOnError)
	asJSON := fset.Bool("json", false, "print a JSON array")
	project := fset.String("project", "", "only shares of the project in this folder")
	n := fset.Int("n", 20, "show at most this many shares (0 = all)")
	clear := fset.Bool("clear", false, "empty the local history (live shares are kept)")
	if pos := parseArgs(fset, args); len(pos) > 0 {
		return fmt.Errorf("history: unexpected argument %q", pos[0])
	}
	if *clear {
		if err := history.Clear(); err != nil {
			return err
		}
		fmt.Println("cleared the local history (" + history.HistoryFile() + "); live shares are untouched and links still work")
		return nil
	}
	rows, err := localRows()
	if err != nil {
		return err
	}
	if base := streamerServer(); base != "" {
		if key, err := clientKey(); err == nil && key != "" {
			if list, err := serverSessions(base, key); err != nil {
				fmt.Fprintf(os.Stderr, "codeshow: could not check %s (%v); showing the local history only\n", base, err)
			} else {
				rows = mergeServer(rows, base, list)
			}
		}
	}
	if *project != "" {
		dir, err := absDir(*project)
		if err != nil {
			return err
		}
		keep := rows[:0]
		for _, r := range rows {
			if history.Contains(r.Root, dir) {
				keep = append(keep, r)
			}
		}
		rows = keep
	}
	more := 0
	if *n > 0 && len(rows) > *n {
		more, rows = len(rows)-*n, rows[:*n]
	}
	if *asJSON {
		type jsonEntry struct {
			Time     string `json:"time"`
			Project  string `json:"project"`
			Root     string `json:"root"`
			Server   string `json:"server"`
			Session  string `json:"session"`
			Kind     string `json:"kind"`
			Link     string `json:"link"`
			OnServer *bool  `json:"on_server"`
			Source   string `json:"source"`
		}
		out := []jsonEntry{}
		for _, r := range rows {
			t := ""
			if !r.Time.IsZero() {
				t = r.Time.UTC().Format(time.RFC3339)
			}
			out = append(out, jsonEntry{t, r.Project, r.Root, r.Server, r.Session, r.Kind, r.Link, r.OnServer, r.Source})
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	if len(rows) == 0 {
		if *project != "" {
			fmt.Println("no shares of that project yet")
		} else {
			fmt.Println("no shares yet (each :Codeshow start in Neovim is recorded here)")
		}
		return nil
	}
	now := time.Now()
	var buf strings.Builder
	tw := tabwriter.NewWriter(&buf, 0, 4, 2, ' ', 0)
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", when(r.Time, now), projectText(r), kindText(r), clean(r.Link))
	}
	tw.Flush()
	for _, l := range strings.SplitAfter(buf.String(), "\n") {
		if l != "" {
			fmt.Println(strings.TrimRight(l, " \n"))
		}
	}
	if more > 0 {
		fmt.Fprintf(os.Stderr, "(%d older; -n 0 shows all)\n", more)
	}
	return nil
}

// usable: a live share or a frozen snapshot with a link.
func pickLink(rows []row, match func(row) bool) *row {
	for _, kind := range []string{history.KindLive, history.KindSnapshot} {
		for i := range rows {
			if rows[i].Kind == kind && rows[i].Link != "" && match(rows[i]) {
				return &rows[i]
			}
		}
	}
	return nil
}

func cmdLink(args []string) error {
	fset := flag.NewFlagSet("link", flag.ExitOnError)
	printOnly := fset.Bool("print", false, "only print the link (do not copy it to the clipboard)")
	pos := parseArgs(fset, args)
	if len(pos) > 1 {
		return errors.New("usage: codeshow link [DIR] [--print]")
	}
	arg := ""
	if len(pos) == 1 {
		arg = pos[0]
	}
	dir, err := absDir(arg)
	if err != nil {
		return err
	}
	rows, err := localRows()
	if err != nil {
		return err
	}
	// Ask the server (5 s at most) so a share it ended or deleted while Neovim was closed is not
	// handed out as live. Unreachable: the local history alone, said so.
	if base := streamerServer(); base != "" {
		if key, err := clientKey(); err == nil && key != "" {
			if list, err := serverSessions(base, key); err != nil {
				fmt.Fprintf(os.Stderr, "codeshow: could not check %s (%v); from the local history only\n", base, err)
			} else {
				rows = mergeServer(rows, base, list)
			}
		}
	}
	r := pickLink(rows, func(r row) bool { return history.Contains(r.Root, dir) })
	if r == nil {
		r = pickLink(rows, func(row) bool { return true })
		if r == nil {
			return errors.New("no link yet: start a share in Neovim with :Codeshow start")
		}
		fmt.Fprintf(os.Stderr, "no link for %s; the newest link is from another project:\n", dir)
	}
	fmt.Println(r.Link)
	note := fmt.Sprintf("%s · %s · %s", projectText(*r), kindText(*r), when(r.Time, time.Now()))
	if !*printOnly {
		if err := copyClipboard(r.Link); err != nil {
			note += " (not copied: " + err.Error() + ")"
		} else {
			note += " (copied to the clipboard)"
		}
	}
	fmt.Fprintln(os.Stderr, note)
	return nil
}

// copyClipboard puts s on the clipboard ($CODESHOW_CLIPBOARD_WRITE overrides, for tests).
func copyClipboard(s string) error {
	var name string
	var args []string
	switch {
	case os.Getenv("CODESHOW_CLIPBOARD_WRITE") != "":
		name = os.Getenv("CODESHOW_CLIPBOARD_WRITE")
	case runtime.GOOS == "darwin":
		name = "pbcopy"
	case runtime.GOOS == "windows":
		name = "clip.exe"
	case os.Getenv("WAYLAND_DISPLAY") != "":
		name = "wl-copy"
	case os.Getenv("DISPLAY") != "":
		if _, err := exec.LookPath("xclip"); err == nil {
			name, args = "xclip", []string{"-selection", "clipboard"}
		} else {
			name, args = "xsel", []string{"--clipboard", "--input"}
		}
	default:
		return errors.New("no clipboard here")
	}
	if _, err := exec.LookPath(name); err != nil {
		return fmt.Errorf("%s not found", name)
	}
	c := exec.Command(name, args...)
	c.Stdin = strings.NewReader(s)
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s failed", name)
	}
	return nil
}

func cmdStop(args []string) error {
	fset := flag.NewFlagSet("stop", flag.ExitOnError)
	pos := parseArgs(fset, args)
	if len(pos) > 1 {
		return errors.New("usage: codeshow stop [DIR]")
	}
	arg := ""
	if len(pos) == 1 {
		arg = pos[0]
	}
	dir, err := absDir(arg)
	if err != nil {
		return err
	}
	act, err := history.Active()
	if err != nil {
		return err
	}
	var sh *history.Share
	for i := range act { // the deepest project containing dir
		if history.Contains(act[i].Root, dir) && (sh == nil || len(act[i].Root) > len(sh.Root)) {
			sh = &act[i]
		}
	}
	if sh == nil {
		fmt.Fprintf(os.Stderr, "codeshow: no live share for %s\n", dir)
		if len(act) > 0 {
			fmt.Fprintln(os.Stderr, "live shares of other projects:")
			for _, s := range act {
				fmt.Fprintf(os.Stderr, "  %s  %s  (codeshow stop %s)\n", clean(firstNonEmpty(s.Title, filepath.Base(s.Root))), clean(s.Root), clean(s.Root))
			}
		}
		return errQuiet
	}
	name := clean(firstNonEmpty(sh.Title, filepath.Base(sh.Root)))
	if sh.Server == "" {
		return fmt.Errorf("the share of %s has no server recorded", name)
	}
	if sh.Anonymous {
		return fmt.Errorf("the share of %s is anonymous (no key owns it): stop it in Neovim with :Codeshow stop", name)
	}
	if cur := streamerServer(); cur != sh.Server {
		// The key belongs to the configured server: never send it to another one.
		if cur == "" {
			cur = "no server"
		}
		return fmt.Errorf("the share of %s is on %s, but codeshow is set up for %s: not stopped (your key is only sent to that server; "+
			"to stop it, run with CODESHOW_SERVER=%s and that server's key in CODESHOW_KEY)", name, clean(sh.Server), clean(cur), clean(sh.Server))
	}
	key, err := clientKey()
	if err != nil {
		return err
	}
	ev := history.Event{Event: history.EventStop, Server: sh.Server, Project: filepath.Base(sh.Root), Root: sh.Root, Session: sh.Session, Throwaway: sh.Throwaway}
	var res struct {
		Final   string `json:"final"`
		Link    string `json:"link"`
		Deleted string `json:"deleted"`
	}
	code, err := apiStatus("POST", sh.Server+"/api/v1/sessions/"+sh.Session+"/end", key, 15*time.Second, &res)
	if code == 404 {
		// Gone, or not this key's account: ask the server what the key can see.
		if _, lerr := serverSessions(sh.Server, key); lerr != nil {
			return fmt.Errorf("stop %s: %v; and %s did not accept the key (%v): the share is still recorded as live", name, err, sh.Server, lerr)
		}
	}
	switch {
	case err == nil:
		if _, err := history.RemoveActive(sh.Session); err != nil {
			return err
		}
		if res.Deleted != "" || sh.Throwaway {
			ev.Deleted = true
			_ = history.Append(ev)
			fmt.Fprintf(os.Stderr, "stopped %s: a throwaway share, so its code is deleted from the server\n", name)
			fmt.Println("deleted")
			return nil
		}
		ev.FrozenLink = res.Link
		_ = history.Append(ev)
		fmt.Fprintf(os.Stderr, "stopped %s; the frozen snapshot:\n", name)
		fmt.Println(res.Link)
		return nil
	case code == 404 || code == 409 || code == 410 || code == 451:
		if _, err := history.RemoveActive(sh.Session); err != nil {
			return err
		}
		ev.Event, ev.Deleted = history.EventEnded, sh.Throwaway
		ev.Reason = "already gone when stopped"
		if code == 451 {
			ev.Reason = "taken down"
		}
		_ = history.Append(ev)
		fmt.Printf("the share of %s had already ended on the server (%s); removed it from the live shares\n", name, ev.Reason)
		return nil
	}
	return fmt.Errorf("stop %s: %v (the share is still recorded as live)", name, err)
}
