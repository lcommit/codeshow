// Command codeshow: the codeshow server and its CLI.
//
//	codeshow serve [--hosted]   run the server (single-user, or multi-tenant with --hosted)
//	codeshow admin …            accounts, keys, quotas, takedowns (hosted operators)
//	codeshow keys new|list|revoke
//	codeshow sessions           list sessions and frozen snapshots
//	codeshow end [session]      freeze a live session (via the server API; operators)
//	codeshow publish            export a frozen snapshot to GitHub Pages (full-screen review)
//	codeshow live               expose the read-only viewer API with tailscale funnel (review)
//	codeshow setup|share|login      the setup TUI (streamers)
//	codeshow config [--json]        the streamer's settings (read by the Neovim plugin)
//	codeshow capture [--json]       is the screen being captured? (best effort)
//	codeshow check [DIR]            tokens in the files that would be shared (never the values)
//	codeshow discord login|logout|status   Discord sign-in for the codeshow Activity
//	codeshow history|hist           your past and live shares (local history + your server's list)
//	codeshow link [DIR]             the latest link of a project, copied to the clipboard
//	codeshow stop [DIR]             stop the live share of a project (not "end": that is all sessions)
//	codeshow comments <link>        print a viewer's comment link (#c=…), matched against your files
//	codeshow version
package main

import (
	"fmt"
	"os"

	"github.com/lcommit/codeshow/internal/server"
	_ "github.com/lcommit/codeshow/internal/termguard" // before bubbletea: no terminal queries
)

const usage = `codeshow — let stream viewers browse your code (read-only, in their browser)

Streamers:
  codeshow setup                    set everything up: Neovim, server, key, what to share
  codeshow share                    change what you share (projects, files, auto-start)
  codeshow login                    get a key (browser sign-in, or paste without echo)
  codeshow config [--json]          show your settings; config share|unshare <path>
  codeshow capture [--json]         is your screen being captured? (best effort)
  codeshow check [DIR] [--json]     look for tokens in the files you would share (prints
                                    path:line and the kind of token, never the value; exit 1 if any)
  codeshow discord login|logout|status   sign in with Discord for the codeshow Activity
                                    (what :Codeshow discord runs; the token stays in a 0600 file)
  codeshow history [--json] [--project DIR] [-n 20] [--clear]
                                    your shares, newest first: live, snapshot, deleted, ended
                                    (also "codeshow hist"; checks your server's list when it can)
  codeshow link [DIR] [--print]     the latest link of the project in DIR (live, else the frozen
                                    snapshot), copied to the clipboard
  codeshow stop [DIR]               stop the live share of the project in DIR (keeps a frozen
                                    snapshot; a throwaway share is deleted)
  codeshow comments [--json] [--dir DIR] <link>
                                    print the comments in a viewer's comment link (…#c=…), matched
                                    against your files (nothing is sent anywhere)

Servers:
  codeshow serve [--hosted] [flags] run the server (ingest API + viewer + live/frozen snapshots;
                                    --hosted adds accounts, sign-in, dashboard and admin pages)
  codeshow keys new [--name N] [--expires 720h]
  codeshow keys list
  codeshow keys revoke <id|prefix>
  codeshow sessions                 list sessions and frozen snapshots
  codeshow admin <command>          accounts, keys, quotas, takedowns, reports ("codeshow admin" for help)
  codeshow end [session-id]         freeze a live session (all live sessions if none given)
  codeshow publish                  export a frozen snapshot to GitHub Pages (interactive review)
  codeshow live [off]               turn tailscale funnel on/off for the read-only viewer listener
  codeshow version

Common flags: --config FILE (default ~/.config/codeshow/server.toml), --data DIR.
Run "codeshow <command> -h" for a command's flags.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(args)
	case "keys", "key":
		err = cmdKeys(args)
	case "sessions":
		err = cmdSessions(args)
	case "end":
		err = cmdEnd(args)
	case "stop":
		err = cmdStop(args)
	case "history", "hist":
		err = cmdHistory(args)
	case "link":
		err = cmdLink(args)
	case "admin":
		err = cmdAdmin(args)
	case "publish":
		err = cmdPublish(args)
	case "live":
		err = cmdLive(args)
	case "setup", "share", "login":
		err = cmdSetup(cmd, args)
	case "config":
		err = cmdConfig(args)
	case "capture":
		err = cmdCapture(args)
	case "check":
		err = cmdCheck(args)
	case "comments":
		err = cmdComments(args)
	case "agent":
		err = cmdAgent(args)
	case "discord":
		err = cmdDiscord(args)
	case "version", "--version", "-v":
		fmt.Println("codeshow", server.Version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "codeshow: unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err == errHits || err == errQuiet {
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "codeshow:", err)
		os.Exit(1)
	}
}
