// Package review holds the full-screen Huh reviews that gate everything public: publishing a
// snapshot to GitHub Pages and turning on tailscale funnel. Owner rule: no flag or
// non-interactive path skips a review. Executors take an Approval, which only this package can
// mint, and which is bound to the exact summary the person saw (Summary.ID).
package review

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	_ "github.com/lcommit/codeshow/internal/termguard" // before bubbletea: no terminal queries
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"
	"golang.org/x/term"
)

// Summary is what the person reviews.
type Summary struct {
	Title     string      // e.g. "Publish to GitHub Pages"
	Warning   string      // one line, shown first
	Facts     [][2]string // label, value
	Lists     []List      // e.g. files, excluded files
	Checklist []string    // every item must be ticked
	Problems  []string    // pre-flight failures: if any, the review can only be cancelled
	Confirm   string      // final question
	Action    string      // affirmative button label
}

// List is a titled list shown in the review.
type List struct {
	Title string
	Items []string
	Empty string
}

// ID binds an approval to exactly this content.
func (s *Summary) ID() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00", s.Title, s.Warning)
	for _, f := range s.Facts {
		fmt.Fprintf(h, "%s=%s\x00", f[0], f[1])
	}
	for _, l := range s.Lists {
		fmt.Fprintf(h, "%s:%s\x00", l.Title, strings.Join(l.Items, "\x01"))
	}
	fmt.Fprintf(h, "%s\x00%s", strings.Join(s.Checklist, "\x01"), strings.Join(s.Problems, "\x01"))
	return hex.EncodeToString(h.Sum(nil))
}

// Approval is proof that a person approved a Summary in the interactive review.
type Approval struct {
	id string
}

// Approves reports whether this approval is for the summary with the given ID.
func (a Approval) Approves(id string) bool { return a.id != "" && a.id == id }

// ErrNotInteractive is returned when there is no terminal to review on.
var ErrNotInteractive = errors.New("this command needs an interactive terminal: everything public goes through a full-screen review, and there is no non-interactive mode by design")

// ErrCancelled is returned when the person did not approve.
var ErrCancelled = errors.New("cancelled: nothing was published")

// Interactive reports whether stdin and stdout are terminals.
func Interactive() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
}

const maxListItems = 400

func renderList(l List) string {
	if len(l.Items) == 0 {
		return l.Empty
	}
	items := l.Items
	more := ""
	if len(items) > maxListItems {
		more = fmt.Sprintf("\n… and %d more", len(items)-maxListItems)
		items = items[:maxListItems]
	}
	return strings.Join(items, "\n") + more
}

// Run shows the review full-screen and returns an Approval if the person ticked every
// checklist item and confirmed. Pre-flight problems make approval impossible.
func Run(s *Summary) (Approval, error) {
	if !Interactive() {
		return Approval{}, ErrNotInteractive
	}
	var facts strings.Builder
	for _, f := range s.Facts {
		fmt.Fprintf(&facts, "%-14s %s\n", f[0]+":", f[1])
	}
	groups := []*huh.Group{
		huh.NewGroup(huh.NewNote().
			Title(s.Title).
			Description("⚠ " + s.Warning + "\n\n" + facts.String()).
			Next(true).NextLabel("Review details")),
	}
	for _, l := range s.Lists {
		groups = append(groups, huh.NewGroup(huh.NewNote().
			Title(fmt.Sprintf("%s (%d)", l.Title, len(l.Items))).
			Description(renderList(l)).
			Height(22).
			Next(true).NextLabel("Next")))
	}
	if len(s.Problems) > 0 {
		var cancel bool
		groups = append(groups, huh.NewGroup(
			huh.NewNote().Title("Pre-flight check FAILED").Description("✗ "+strings.Join(s.Problems, "\n✗ ")),
			huh.NewConfirm().Title("This cannot be approved. Close?").Affirmative("Close").Negative("Close").Value(&cancel),
		))
		form := huh.NewForm(groups...).WithProgramOptions(tea.WithAltScreen())
		_ = form.Run()
		return Approval{}, fmt.Errorf("pre-flight check failed: %s", strings.Join(s.Problems, "; "))
	}
	var ticked []int
	opts := make([]huh.Option[int], len(s.Checklist))
	for i, c := range s.Checklist {
		opts[i] = huh.NewOption(c, i)
	}
	var confirmed bool
	groups = append(groups,
		huh.NewGroup(huh.NewMultiSelect[int]().
			Title("Pre-flight checklist").
			Description("Tick every item (x or space), then enter.").
			Options(opts...).
			Value(&ticked).
			Validate(func(v []int) error {
				if len(v) != len(s.Checklist) {
					return fmt.Errorf("tick all %d items to continue (or ctrl+c to cancel)", len(s.Checklist))
				}
				return nil
			})),
		huh.NewGroup(huh.NewConfirm().
			Title(s.Confirm).
			Affirmative(s.Action).
			Negative("Cancel").
			Value(&confirmed)),
	)
	form := huh.NewForm(groups...).WithProgramOptions(tea.WithAltScreen())
	if err := form.Run(); err != nil {
		if errors.Is(err, huh.ErrUserAborted) {
			return Approval{}, ErrCancelled
		}
		return Approval{}, err
	}
	if !confirmed || len(ticked) != len(s.Checklist) {
		return Approval{}, ErrCancelled
	}
	return Approval{id: s.ID()}, nil
}
