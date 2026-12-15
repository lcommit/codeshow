package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/comments"
	"github.com/lcommit/codeshow/internal/userconfig"
)

// cmdComments is `codeshow comments [--json] [--dir DIR] <link|->` (D213): reads a viewer's
// comment link and prints the comments, matched against the files in DIR (default: the current
// folder). Nothing is sent anywhere: the link carries everything. :Codeshow open runs it with
// --json.
func cmdComments(args []string) error {
	fs := flag.NewFlagSet("comments", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print JSON (for the Neovim plugin)")
	dir := fs.String("dir", "", "compare with the files in this folder (default: the project you are in)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `usage: codeshow comments [--json] [--dir DIR] <comment link | ->

Prints the comments in a viewer's comment link (…#c=…), matched against the files in DIR:
"same" (the file is the one that was commented on), "changed" (lines mapped best-effort),
"missing". With "-" the link is read from standard input. Nothing is sent anywhere.
`)
	}
	rest := parseArgs(fs, args)
	if len(rest) != 1 {
		fs.Usage()
		os.Exit(2)
	}
	if *dir == "" {
		cwd, _ := os.Getwd()
		*dir = cwd
		if cfg, _, err := userconfig.Load(); err == nil {
			if r, ok := cfg.ProjectRoot(cwd); ok {
				*dir = r
			}
		}
	}
	*dir = userconfig.ExpandHome(*dir)
	link := rest[0]
	if link == "-" {
		b, err := io.ReadAll(io.LimitReader(bufio.NewReader(os.Stdin), 1<<20))
		if err != nil {
			return err
		}
		link = string(b)
	}
	out, err := readComments(link, *dir)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetEscapeHTML(false)
		if err != nil {
			enc.Encode(map[string]any{"ok": false, "error": err.Error()})
			return errQuiet
		}
		return enc.Encode(out)
	}
	if err != nil {
		return err
	}
	printComments(os.Stdout, out)
	return nil
}

type commentsOut struct {
	OK     bool                  `json:"ok"`
	Source comments.Source       `json:"source"`
	Title  string                `json:"title"`
	Author string                `json:"author"`
	Count  int                   `json:"count"`
	Dir    string                `json:"dir"`
	Files  []comments.PlacedFile `json:"files"`
}

func readComments(link, dir string) (*commentsOut, error) {
	payload, ok := comments.PayloadOf(link)
	if !ok {
		return nil, errors.New("this is not a comment link (it has no #c=…)")
	}
	set, err := comments.Decode(payload)
	if err != nil {
		return nil, err
	}
	return &commentsOut{OK: true, Source: set.Source, Title: set.Title, Author: set.Author, Count: set.Count(), Dir: dir,
		Files: comments.Place(set, dir)}, nil
}

func printComments(w io.Writer, c *commentsOut) {
	who := c.Author
	if who == "" {
		who = "a viewer"
	}
	src := ""
	switch c.Source.Kind {
	case comments.KindSnapshot:
		src = "snapshot " + c.Source.ID[:12]
	case comments.KindLive:
		src = "live session " + c.Source.ID
	default:
		src = "a Discord Activity session"
	}
	title := ""
	if c.Title != "" {
		title = fmt.Sprintf(" %q", c.Title)
	}
	n := "comments"
	if c.Count == 1 {
		n = "comment"
	}
	fmt.Fprintf(w, "%d %s by %s (name not verified, written by a viewer) on%s, %s\n", c.Count, n, who, title, src)
	for _, f := range c.Files {
		note := map[string]string{
			comments.StatusSame:    "your file is the one they commented on",
			comments.StatusChanged: "your file differs from the one they commented on: lines mapped best-effort",
			comments.StatusMissing: "not in " + c.Dir,
		}[f.Status]
		fmt.Fprintf(w, "\n%s  (%s)\n", f.Path, note)
		for _, cm := range f.Comments {
			lines := fmt.Sprintf("line %d", cm.Line)
			if cm.End > cm.Line {
				lines = fmt.Sprintf("lines %d–%d", cm.Line, cm.End)
			}
			switch {
			case cm.Mapped == comments.MapMoved && cm.Line != cm.OrigLine:
				lines += fmt.Sprintf(" (was %d)", cm.OrigLine)
			case cm.Mapped == comments.MapGuess && f.Status == comments.StatusChanged:
				lines += " (not found; the original line)"
			}
			fmt.Fprintf(w, "  %s · %s\n", lines, time.Unix(cm.Time, 0).Local().Format("2006-01-02 15:04"))
			for _, l := range strings.Split(cm.Excerpt, "\n") {
				if l != "" {
					fmt.Fprintf(w, "    │ %s\n", l)
				}
			}
			for _, l := range strings.Split(cm.Text, "\n") {
				fmt.Fprintf(w, "    %s\n", l)
			}
		}
	}
}
