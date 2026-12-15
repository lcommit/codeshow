package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/lcommit/codeshow/internal/capture"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/setup"
	"github.com/lcommit/codeshow/internal/userconfig"
)

// cmdSetup runs the setup TUI: everything ("setup"), the projects ("share") or the key ("login").
func cmdSetup(start string, args []string) error {
	fset := flag.NewFlagSet(start, flag.ExitOnError)
	theme := fset.String("theme", "", `"dark" or "light" (default: $CODESHOW_THEME, the config, $COLORFGBG, else dark; never asks the terminal)`)
	fromNvim := fset.Bool("from-nvim", false, "started by :Codeshow setup")
	cwd := fset.String("cwd", "", "project folder to offer (default: the current folder)")
	check := fset.Bool("check", false, "only report whether Neovim loads codeshow (no questions, changes nothing); exit 1 if not")
	parseArgs(fset, args)
	if *check {
		return checkNvim()
	}
	return setup.Run(setup.Options{Start: start, Theme: *theme, FromNvim: *fromNvim, Cwd: *cwd})
}

// checkNvim is `codeshow setup --check`: the Neovim step's probe, printed, with no changes.
func checkNvim() error {
	st := setup.ProbeNvim(context.Background())
	row := func(k, v string) { fmt.Printf("%-16s %s\n", k, v) }
	row("neovim", or(st.Nvim, "not found"))
	row("config", st.InitFile+map[bool]string{true: "", false: " (does not exist)"}[st.InitExists])
	row("plugin manager", or(st.Manager, "none detected"))
	row("packaged plugin", or(st.PluginDir(), "not found"))
	row("setup line", map[bool]string{true: "present", false: "absent"}[st.Added])
	if st.ProbeErr != "" {
		return errors.New(st.ProbeErr)
	}
	if !st.Loaded {
		row("loaded", "NO: run `codeshow setup` to connect Neovim")
		os.Exit(1)
	}
	row("loaded", "yes, from "+or(st.LoadedFrom, "?"))
	return nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// configJSON is what the Neovim plugin reads. It never contains the key.
type configJSON struct {
	Path    string `json:"path"`
	Exists  bool   `json:"exists"`
	Server  string `json:"server"`
	Theme   string `json:"theme"`
	KeyFile string `json:"key_file"`
	HasKey  bool   `json:"has_key"`
	// KeepSnapshot is the effective global keep_snapshot (default true); projects carry their
	// own keep_snapshot only when they override it.
	KeepSnapshot bool                 `json:"keep_snapshot"`
	Projects     []userconfig.Project `json:"projects"`
	Version      string               `json:"version"`
	// Discord: the effective relay for `:Codeshow discord` ("" = none configured), where its
	// token is kept, and whether there is one (never the token itself).
	DiscordServer string `json:"discord_server"`
	// SecretCheck: "ask" (default), "hold" or "off" (D152).
	SecretCheck      string `json:"secret_check"`
	DiscordTokenFile string `json:"discord_token_file"`
	HasDiscordToken  bool   `json:"has_discord_token"`
}

// cmdConfig: `codeshow config [--json]`, `codeshow config share|unshare <path> [--json]`,
// `codeshow config path`.
func cmdConfig(args []string) error {
	fset := flag.NewFlagSet("config", flag.ExitOnError)
	asJSON := fset.Bool("json", false, "print JSON (for the Neovim plugin)")
	rest := parseArgs(fset, args)
	if len(rest) > 0 {
		switch rest[0] {
		case "path":
			fmt.Println(userconfig.Path())
			return nil
		case "share", "unshare":
			if len(rest) != 2 {
				return fmt.Errorf("usage: codeshow config %s <file or folder> [--json]", rest[0])
			}
			res := userconfig.ShareFile(rest[1], rest[0] == "share")
			if *asJSON {
				return json.NewEncoder(os.Stdout).Encode(res)
			}
			if !res.OK {
				return errors.New(res.Reason)
			}
			verb := map[bool]string{true: "shared", false: "not shared"}[rest[0] == "share"]
			fmt.Printf("%s is %s (project %s)\n", res.Rel, verb, res.Project)
			return nil
		default:
			return fmt.Errorf("unknown: codeshow config %s (try: --json, path, share, unshare)", rest[0])
		}
	}
	c, exists, err := userconfig.Load()
	if err != nil {
		return err
	}
	out := configJSON{Path: userconfig.Path(), Exists: exists, Server: c.Server, Theme: c.Theme,
		KeyFile: userconfig.KeyFile(), HasKey: userconfig.ReadKey() != "", KeepSnapshot: c.Keep(), Projects: c.Projects, Version: versionString(),
		DiscordServer: c.Discord(), DiscordTokenFile: userconfig.DiscordTokenFile(), HasDiscordToken: readDiscordToken() != "", SecretCheck: c.SecretCheck}
	if out.SecretCheck == "" {
		out.SecretCheck = "ask"
	}
	if out.Projects == nil {
		out.Projects = []userconfig.Project{}
	}
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	if !exists {
		fmt.Printf("no settings yet (%s); run: codeshow setup\n", out.Path)
		return nil
	}
	os.Stdout.Write(userconfig.Render(c))
	return nil
}

// cmdCapture prints what screen-capture detection finds (debugging aid; the plugin polls it with
// --json for projects with auto_start).
func cmdCapture(args []string) error {
	fset := flag.NewFlagSet("capture", flag.ExitOnError)
	asJSON := fset.Bool("json", false, "print JSON")
	parseArgs(fset, args)
	fs, err := capture.Detect()
	if *asJSON {
		out := map[string]any{"active": capture.AnyActive(fs), "findings": fs}
		if fs == nil {
			out["findings"] = []capture.Finding{}
		}
		if err != nil {
			out["error"] = err.Error()
		}
		return json.NewEncoder(os.Stdout).Encode(out)
	}
	if err != nil {
		return err
	}
	if len(fs) == 0 {
		fmt.Println("no screen capture detected (best effort: see docs/DECISIONS.md D43)")
		return nil
	}
	for _, f := range fs {
		mark := "  "
		if f.Active {
			mark = "! "
		}
		fmt.Printf("%s%s  [%s]\n", mark, f.What, f.Source)
	}
	return nil
}

func versionString() string { return server.Version }
