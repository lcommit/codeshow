package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lcommit/codeshow/internal/setup"
	"github.com/lcommit/codeshow/internal/userconfig"
)

// errHits makes `codeshow check` exit 1 without another message.
var errHits = errors.New("")

// cmdCheck: `codeshow check [DIR] [--json]`: the plugin's go-live secret check, from the terminal.
// Prints path:line and the kind of token for each hit, never the value; exit 1 if there are hits.
func cmdCheck(args []string) error {
	fset := flag.NewFlagSet("check", flag.ExitOnError)
	asJSON := fset.Bool("json", false, "print JSON")
	fset.Usage = func() {
		fmt.Fprint(fset.Output(), "usage: codeshow check [DIR] [--json]\n\n"+
			"Looks for tokens (API keys, access tokens) in the files that would be shared from DIR\n"+
			"(default: the project you are in), the same check :Codeshow start makes before going live.\n"+
			"Prints path:line and the kind of token, never the value. Exit status 1 if anything is found.\n")
	}
	rest := parseArgs(fset, args)
	if len(rest) > 1 {
		fset.Usage()
		os.Exit(2)
	}
	cfg, _, err := userconfig.Load()
	if err != nil {
		return err
	}
	dir := ""
	if len(rest) == 1 {
		dir = userconfig.ExpandHome(rest[0])
	} else {
		cwd, _ := os.Getwd()
		dir = cwd
		if r, ok := cfg.ProjectRoot(cwd); ok {
			dir = r
		}
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		return fmt.Errorf("%s is not a folder", abs)
	}
	root := userconfig.Resolve(abs)
	if why := userconfig.UnsafeRoot(root); why != "" {
		return fmt.Errorf("refusing %s: %s", root, why)
	}
	res, err := setup.CheckProject(cfg, root)
	if err != nil {
		return err
	}
	if *asJSON {
		json.NewEncoder(os.Stdout).Encode(res)
	} else {
		printCheck(os.Stdout, res)
	}
	if len(res.Findings) > 0 {
		return errHits
	}
	return nil
}

func printCheck(w io.Writer, res *setup.CheckResult) {
	if len(res.Findings) == 0 {
		fmt.Fprintf(w, "No tokens found in the %d files that would be shared from %s.\n", res.Files, res.Root)
		fmt.Fprintln(w, "(codeshow knows common token formats only; a password or a token it doesn't recognise is not found.)")
		return
	}
	n := 0
	for _, f := range res.Findings {
		for _, h := range f.Hits {
			fmt.Fprintf(w, "%s:%d  %s\n", f.Rel, h.Line, h.Name)
			n++
		}
	}
	plural := func(k int, one, many string) string {
		if k == 1 {
			return one
		}
		return many
	}
	fmt.Fprintf(w, "\n%d of the %d files that would be shared from %s %s like %s contain secrets (%d %s; values not shown).\n",
		len(res.Findings), res.Files, res.Root, plural(len(res.Findings), "looks", "look"), plural(len(res.Findings), "it", "they"),
		n, plural(n, "hit", "hits"))
	fmt.Fprintln(w, ":Codeshow start will ask before they go live. To never share one: :Codeshow unshare <file>, `codeshow share`, or .gitignore it.")
}
