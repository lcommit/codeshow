package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"strings"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/huh"

	"github.com/lcommit/codeshow/internal/exclude"
	"github.com/lcommit/codeshow/internal/funnel"
	"github.com/lcommit/codeshow/internal/publish"
	"github.com/lcommit/codeshow/internal/review"
	"github.com/lcommit/codeshow/internal/snapshot"
	"github.com/lcommit/codeshow/internal/store"
	"github.com/lcommit/codeshow/viewer"
)

func viewerFS(dir string) fs.FS {
	if dir != "" {
		return os.DirFS(dir)
	}
	return viewer.Embedded
}

// cmdPublish: choose a frozen snapshot, review, then push it to the Pages repository.
// Deliberately no flag skips the review (owner rule).
func cmdPublish(args []string) error {
	fset := flag.NewFlagSet("publish", flag.ExitOnError)
	load := commonFlags(fset)
	snap := fset.String("snapshot", "", "preselect a frozen snapshot by hash (the review is still shown)")
	if pos := parseArgs(fset, args); len(pos) > 0 {
		return fmt.Errorf("publish: unexpected argument %q (use --snapshot)", pos[0])
	}
	if !review.Interactive() {
		return review.ErrNotInteractive
	}
	c, err := load()
	if err != nil {
		return err
	}
	st, err := store.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	hash := strings.ToLower(*snap)
	if hash == "" {
		finals, err := st.ListFinal(ctx, 0)
		if err != nil {
			return err
		}
		if len(finals) == 0 {
			return errors.New("no frozen snapshots yet (end a live session first)")
		}
		opts := make([]huh.Option[string], len(finals))
		for i, f := range finals {
			opts[i] = huh.NewOption(fmt.Sprintf("%s  %-30s %4d files  %s", f.Created.Local().Format("2006-01-02 15:04"), snapshot.CleanText(f.Title), f.Files, f.Hash[:12]), f.Hash)
		}
		err = huh.NewForm(huh.NewGroup(huh.NewSelect[string]().
			Title("Which frozen snapshot do you want to publish?").
			Options(opts...).Value(&hash))).
			WithProgramOptions(tea.WithAltScreen()).Run()
		if err != nil {
			return review.ErrCancelled
		}
	}
	if !snapshot.IsHash(hash) {
		return fmt.Errorf("%q is not a snapshot hash", hash)
	}
	rules := exclude.Default()
	rules.Extra = c.Exclude
	plan, err := publish.NewPlan(ctx, st, c.Publish, hash, viewerFS(c.Publish.ViewerDir), rules)
	if err != nil {
		return err
	}
	approval, err := review.Run(plan.Summary)
	if err != nil {
		return err
	}
	return publish.Execute(ctx, plan, approval, os.Stdout)
}

// cmdLive: `codeshow live` reviews and turns on tailscale funnel for the read-only listener;
// `codeshow live off` turns it off.
func cmdLive(args []string) error {
	fset := flag.NewFlagSet("live", flag.ExitOnError)
	load := commonFlags(fset)
	pos := parseArgs(fset, args)
	if len(pos) > 1 || (len(pos) == 1 && pos[0] != "off") {
		return fmt.Errorf("usage: codeshow live [off] [--config FILE]")
	}
	c, err := load()
	if err != nil {
		return err
	}
	ctx := context.Background()
	if len(pos) == 1 {
		return funnel.Off(ctx, c.Funnel, os.Stdout)
	}
	if !review.Interactive() {
		return review.ErrNotInteractive
	}
	st, err := store.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	plan, err := funnel.NewPlan(ctx, c, st)
	if err != nil {
		return err
	}
	approval, err := review.Run(plan.Summary)
	if err != nil {
		return err
	}
	return funnel.Execute(ctx, plan, approval, os.Stdout)
}
