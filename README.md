# codeshow

Let the people watching your stream browse the code you are working on, read-only, in their
browser: a file tree, tabs and the code, on a desktop or a phone.

- **While you're live**, the viewer follows what you have open in Neovim: the file, your cursor
  and selection, and what you type, as you type it (marked "unsaved" until you save).
- **Following / Browsing:** viewers click "Following" to switch to "Browsing" and look around on
  their own; one click resumes following.
- **When you stop**, the session becomes a frozen, content-addressed snapshot (`#s=<sha256>`).
  Its link keeps working, and the browser checks every file against its hash.

Three pieces:

| | |
|---|---|
| **codeshow.nvim** | The Neovim plugin (Neovim 0.10+ and `curl`). It ships in the same package as the program (macOS, Linux); the repository also works as a plugin-manager plugin (Windows too). |
| **codeshow server** | One Go binary, `codeshow serve`. Run it anywhere, or use a server someone hosts. |
| **Viewer** | A small static web app (about 400 KB gzipped, 120 KB for the first load on a phone): a file explorer, tabs and CodeMirror, with a docked layout on desktops and a drawer + tab strip on phones. The server serves it. |

## Quick start

### 1. Install (macOS or Linux)

```sh
brew install lcommit/codeshow/codeshow                       # macOS, or Linux with Homebrew
sudo apt install ./codeshow_<version>_amd64.deb                       # Debian, Ubuntu (file from the release page)
sudo dnf copr enable lcommit/codeshow && sudo dnf install codeshow   # Fedora
```

One package holds the `codeshow` program and the Neovim plugin. On Linux the plugin goes to
`/usr/share/nvim/site/pack/codeshow/start/codeshow`, where Neovim finds it with no
configuration. Homebrew's folder is not one Neovim looks in, so step 2 adds one line for you.
How the packages are built and published: [docs/PACKAGING.md](docs/PACKAGING.md). No Windows
for now.

### 2. Run setup

```sh
codeshow setup
```

> **If you are live, recording or sharing your screen, stop first.** Setup warns you when it
> can tell (OBS, a screen recording, a screen share), and shows the caution either way.

A few screens, each one re-runnable later:
- **Neovim:** checks whether Neovim loads codeshow. If not, it shows the one line it would add to
  your `init.lua`, makes a backup and adds it only when you say so (never twice).
- **Server:** a hosted server, your own, or one on this computer. The address is checked live.
- **Key:** "Sign in with your browser" on hosted servers, or paste it / read it from the
  clipboard. The key is never shown, not even as dots, and is saved to a file only you can read.
- **What to share:** your projects (never your home folder) and, per project, which folders and
  files. Secret files are greyed out with the reason and can't be picked; files that look like
  they contain a token are flagged (`config.py:3 OpenAI API key`) so you can untick them.

Your answers live in `~/.config/codeshow/config.toml`. `codeshow share` jumps back to the
projects, `codeshow login` to the key, `codeshow setup --check` tells you whether Neovim loads the
plugin, `codeshow check` lists files you would share that look like they contain a token. You can also run all of it from Neovim: `:Codeshow setup`.

### 3. Go live

```vim
:Codeshow start        " shares the project, prints the viewer link and copies it
:Codeshow share        " share the file you are in, if it isn't yet (:Codeshow unshare undoes it)
:Codeshow status       " connected / offline, queued N / last push / what is not shared or held back
:Codeshow typing off   " stop showing unsaved typing (saves still go live); :Codeshow typing on
:Codeshow stop         " freezes the snapshot; open viewer tabs switch to it
```

Put the link in your stream description.

**A share lasts until `:Codeshow stop`.** Quit Neovim whenever you like: the share stays live
and viewers see "The streamer's editor is closed. Showing the last saved code" (at once when
Neovim quits; within about a minute if it crashed). Open Neovim in that project again and it
picks the share up by itself, same link, and sends what you changed meanwhile
(`codeshow: still live at … (resumed)`). `:Codeshow stop` in any Neovim, or `codeshow stop` in a
terminal, ends it.

### Find a link again

```vim
:Codeshow link         " copies the link again: the live one, or this project's last snapshot
:Codeshow history      " every share from this computer, newest first; choose one to copy its link
```

In a terminal: `codeshow history` (alias `codeshow hist`; `--json`, `--project DIR`, `-n N`,
`--clear`) also asks your server, so shares from another computer show up and links that no
longer work are marked; `codeshow link [DIR]` prints and copies the latest link for a project.
The history is kept on your computer in `~/.local/state/codeshow/` (`$XDG_STATE_HOME`), readable
only by you: servers, folders, links and times, never your key and never your code. Throwaway
sessions are listed as deleted: their code is gone.

### Throwaway sessions

For a stream you don't want kept: `:Codeshow start --throwaway` (or `keep_snapshot = false` in
`config.toml`; `codeshow setup` asks "Keep a snapshot after the stream?"). The session is live
while you stream and **deleted** when you stop, leave it idle for 30 minutes, or after 12 hours:
no snapshot, nothing kept, and its link then shows "This stream's code session
has ended". Viewers see a "throwaway" badge. A server can also let people **without a key or an
account** start one (`[throwaway] anonymous = true`, off by default, with tight limits):
`:Codeshow start` offers it when no key is set up. See docs/SELF-HOSTING.md. A throwaway session
with your key survives quitting Neovim like any share; one without a key (its token only ever
lives in Neovim's memory) is deleted when Neovim quits.
 Opening a file you didn't choose to share sends
nothing, not even its name: viewers see "the streamer is in a file that isn't shared", and
Neovim offers `:Codeshow share`. For your statusline: `require("codeshow").statusline()`
(`● live`, `◌ queued 3`, `⚠ offline · 3 queued`, `○ off`).

On a flaky connection nothing blocks:
- saves queue up and coalesce;
- the plugin retries in the background;
- it catches up within seconds of the server coming back.

The measured numbers are in docs/screens/phase3-*-results.json: a 30 s outage, `:w` under 7 ms,
caught up in about 5 s.

### In Discord

Show your code in a **Discord Activity** instead of a link: `codeshow setup` → **Discord** (enter
the relay address you were given), then `:Codeshow discord` in Neovim. The first time, your
browser signs you in with Discord. Start the codeshow Activity in a voice channel, and everyone in
it sees your code live. Discord sessions are always throwaway (deleted when you stop, when idle,
or within 24 hours), and only people in that Activity can see them. Running the relay (a Discord
application plus `codeshow serve` in Discord mode): [docs/DISCORD.md](docs/DISCORD.md).

## Servers

**A hosted server** (someone runs `codeshow serve --hosted` for you): choose it in
`codeshow setup` and sign in with your browser. You can also create keys yourself in its
dashboard, under **Access keys** (shown once).

**Your own server**, single-user, one command:

```sh
codeshow serve --public-url https://codeshow.example.com/   # behind TLS; see docs/SELF-HOSTING.md
```

The first start creates your key (`cs_live_…`). It is printed once, or written to
`<data>/initial-key` when the server runs as a service. Docker and systemd samples are in
`deploy/` and the `Dockerfile`. To try it on one machine, `codeshow serve` alone listens on
`http://127.0.0.1:7773`, or pick "run one on this computer" in `codeshow setup`.

## Manual setup (plugin manager, no package)

If you install the plugin with a plugin manager instead, you set it up yourself.

1. Install the plugin, e.g. with lazy.nvim:

   ```lua
   {
     "lcommit/codeshow",              -- this repository
     cmd = "Codeshow",
     opts = { server = "https://codeshow.example.com" },
   }
   ```

   packer, vim-plug and native packages work too (`:help codeshow-install`).
2. Store the key on the machine where you run Neovim:

   ```sh
   mkdir -p ~/.config/codeshow && (umask 077; cat > ~/.config/codeshow/key)   # paste the key, Enter, Ctrl-D
   ```

   Or set `CODESHOW_KEY` in Neovim's environment, or pass `opts.key` (a string or a function,
   e.g. one that reads your password manager). The plugin shows only a prefix
   (`cs_live_abc123…`). It passes the key to curl through a private file, never through the
   command line, and never logs it.
3. Run `:checkhealth codeshow`. It checks Neovim, curl, git, the server and the key (prefix only).

Without the `codeshow` program the plugin works from `setup()` options alone; with it, the
settings file from `codeshow setup` is read too, and `opts` override it. Binaries for every
platform: `scripts/build-release.sh`.

## What viewers get

The link `https://server/#live=<session>` opens the viewer on your project.
- **Layout:** on a desktop or tablet, the explorer on the left and the files as tabs that can be
  split and dragged; on a phone, a file drawer, a scrollable tab strip and the code full-width.
- **Following:** the viewer opens your file in a preview tab, scrolls to where you are, and
  shades your visible lines and cursor. The next jump replaces the preview tab unless the viewer
  pinned it (double-click or the pin button).
- **Browsing:** the header button toggles to Browsing, which stops the jumps; one click resumes.
  Opening another file yourself switches to Browsing too.
- **Live typing:** what you type shows up within a fraction of a second, before you save, with
  your cursor and visual selection. The tab gets a dot and the pane says "Unsaved changes, live as
  the streamer types (not verified until saved)"; on `:w` the saved file (hash-verified) takes over. Live typing needs the codeshow
  program next to the plugin (`codeshow agent` keeps one WebSocket per Neovim); with the plugin
  alone, saves and the cursor go live as before. Scrolling away pauses following; one click on
  the button resumes it. A typed token is held back before it is sent (below).
- **Saves** appear in their open tabs.
- **When you stop**, the page switches to the frozen link `#s=<sha256>`, keeping the open tabs
  (a throwaway session shows "This stream's code session has ended" instead).
- **Report** (hosted servers): a header link that reports a session to the operator.
- Dark and light themes follow the system setting; find in file (Ctrl/Cmd+F or the search
  button); soft wrap toggle (on by default on phones).
- **Comments:** viewers can send you annotated code (below).

### Viewers can send you annotated code

A viewer selects lines (click or drag the line numbers; on a phone, long-press a line), writes a
plain-text note, adds more in any file of the session, and presses **Share**: one link, e.g.
`https://code.latecommit.com/session/#c=AXWQv2…`. Drafts stay in their browser until then.

- **Nothing is stored on the server.** The comments, line ranges, the (unverified) name, each
  file's sha256 and a short excerpt of the commented lines are compressed into the link's
  `#fragment`, which browsers never send. A few comments make a link of 300–900 characters; the
  viewer keeps it at most 1,800 so it fits in a Discord message (dropping the excerpts first, and
  saying so, when it has to).
- **Opening it** shows the files with every comment under its lines; each file is fetched by its
  sha256 and checked ("Verified"). If the code is gone (a throwaway session) or has changed, the
  excerpts saved in the link are shown. A banner says the comments are by a viewer and the name
  is not verified; comments are plain text.
- **In Neovim**, `:Codeshow open <link>` shows them as diagnostics on your files (moved to the
  right lines if you edited the file since); `codeshow comments <link>` prints them.

## What is never shared

- gitignored files and `.git/`
- `.env*`, `*.pem`, `*.key`, `id_*`, `secrets*`, `credentials*`, and similar
- files over 1 MB, binaries and symlinks
- any file that contains a private key block

The plugin skips them, and the server refuses the secret names and private keys again
(`:help codeshow-exclusions`). While your
cursor is in a file that isn't shared, viewers are not told its name.

**Tokens in ordinary files** (`API_KEY = "sk-…"` in `config.py`): before going live, codeshow
looks for common token formats (GitHub, OpenAI, Anthropic, AWS, Slack, Stripe and more) in what it
is about to share, and asks:

```
ARE YOU SURE YOU WANT TO GO LIVE?

These shared files look like they contain secrets:
  config.py:3  OpenAI API key

  deploy/release.sh:3  GitHub token

Nothing has been sent yet. Your choice holds for this session only.

  1  Go live without these files  (default: Enter)
  2  Go live anyway
  3  Cancel  (Esc)
```

It names the file, line and kind of token, never the value. Unsaved typing is checked the same
way before each edit leaves Neovim: a token you type holds that buffer back ("held back your
typing in config.py: line 3 looks like a GitHub token"; viewers see the saved version). A token
saved while live holds that file back (`:Codeshow allow <file>` shares it anyway); `codeshow check` runs the same search in a
terminal. Limits, honestly: a password or a token format it doesn't know is shared like any other
text; a file git tracks is shared even if `.gitignore` lists it; a folder outside git has no
`.gitignore`. See `:help codeshow-secrets`.

## Running a server for other people

`codeshow serve --hosted` adds:
- accounts (GitHub sign-in and/or email magic links);
- a dashboard: keys that are shown once and stored hashed, with expiry, scopes, rotate and
  revoke; your sessions and snapshots; account deletion;
- quotas and rate limits;
- an abuse-report form;
- admin pages and `codeshow admin …` (suspend, quotas, takedowns).

See [docs/HOSTED.md](docs/HOSTED.md) and [docs/SECURITY.md](docs/SECURITY.md).

## Publishing a snapshot to GitHub Pages (optional)

`codeshow publish` copies a frozen snapshot and the viewer into a Pages branch and pushes it
(the viewer goes to `view/`; the site root gets the landing page from `[publish] site_dir`, or a
small page that forwards old `/#s=…` links to `view/`).
`codeshow live` exposes the read-only viewer listener through `tailscale funnel`. Both run only
after a full-screen review: summary, file list, excluded files, a checklist and a confirm.
No flag skips the review.

## Documentation

- [SELF-HOSTING](docs/SELF-HOSTING.md): run your own server (single-user)
- [HOSTED](docs/HOSTED.md): run a server with signup (OAuth app, SMTP, limits, moderation,
  backups, upgrades)
- [SECURITY](docs/SECURITY.md): what is protected and how, and how to report a problem
- [DISCORD](docs/DISCORD.md): codeshow as a Discord Activity (streamers, and setting up the relay);
  [DISCORD-RELAY](docs/DISCORD-RELAY.md): the relay's HTTP contract
- [PROTOCOL](docs/PROTOCOL.md), [SNAPSHOT-FORMAT](docs/SNAPSHOT-FORMAT.md): for other clients
- [STREAM-INTEGRATION](docs/STREAM-INTEGRATION.md): hooking codeshow into streaming tools
- [OPERATIONS](docs/OPERATIONS.md): the author's own deployment
- [PACKAGING](docs/PACKAGING.md): building the packages; publishing the tap, apt and Copr repositories
- [DECISIONS](docs/DECISIONS.md): why things are the way they are
- `:help codeshow` for the plugin

## Repository

- `lua/`, `plugin/`, `doc/`: the Neovim plugin
- `cmd/codeshow`, `internal/`: the server and CLI (`internal/web` is the hosted-mode UI)
- `viewer/`: the viewer (TypeScript, esbuild; [viewer/README.md](viewer/README.md))
- `deploy/`, `Dockerfile`, `scripts/build-release.sh`: systemd, launchd and hosted config
  samples, the container image, cross-compiles
- `packaging/`, `scripts/package.sh`: the .deb/.rpm (nfpm) and the Homebrew formula
  ([docs/PACKAGING.md](docs/PACKAGING.md))
- `site/`, `scripts/build-site.sh`: the landing page for GitHub Pages ([site/README.md](site/README.md))
- `test/e2e/`: end-to-end tests with real Neovim and a real browser; `viewer/test/`: viewer
  unit and browser tests

## Tests

```sh
go test ./...                       # server, store, hosted mode (fake GitHub, captured email), isolation, review flows
node test/e2e/full.mjs single       # Neovim + Chromium, single-user: follow, browse, 30 s outage, freeze, sub-path
node test/e2e/full.mjs hosted       # the same with two signed-up accounts: isolation, revoke mid-session, takedown
node test/e2e/realtime.mjs direct   # live typing + cursor: latency p95, typed token held back, outage, plugin without the program
CADDY=caddy node test/e2e/realtime.mjs caddy   # the same through deploy/site/Caddyfile (path-routed, WebSockets)
test/e2e/nvim-smoke.sh              # headless Neovim → server, secrets never uploaded
go test ./test/plugin -run Secret   # the go-live question, holds while live, :Codeshow allow (real Neovim + server)
(cd test/e2e/onboarding && go run . -bin "$(command -v codeshow)" -mode single)   # install → setup → :Codeshow start (also -mode hosted)
scripts/package.sh && test/packaging/linux-install.sh   # build the packages; install them in Debian + Fedora containers
(cd viewer && npm test)              # viewer unit tests: tree, hash verification, tabs/follow, live session
node viewer/test/e2e.mjs            # viewer in Chromium, Firefox, WebKit, iPhone 13/SE, Pixel 7, iPad
node viewer/test/e2e-throwaway.mjs  # throwaway sessions: badge, follow, ended page, content gone
node viewer/test/e2e-discord.mjs    # the Discord Activity in a fake Discord (SDK frames, proxy, CSP, polling fallback)
node viewer/test/e2e-comments.mjs   # viewer comments: select → comment → share → open, verified / gone / tampered, XSS, no leaks
go test ./internal/comments ./test/plugin -run 'Fixtures|Comments'   # comment links: Go ⇄ TS fixtures, :Codeshow open
scripts/build-site.sh && node site/test/e2e.mjs   # landing page: 3 desktop browsers, 3 phones, axe, forwarding
```

The Discord tests use a fake Discord (`internal/discord/discordtest`, `go run ./test/fakediscord`);
`go test ./test/plugin -run Discord` drives `:Codeshow discord` in headless Neovim.

The browser tests need Playwright: set `PLAYWRIGHT_DIR` to a folder with `node_modules/playwright`
and its browsers in `browsers/` (default `~/.cache/codeshow-lite/playwright`).

MIT licence. The viewer bundles MIT-licensed libraries (dockview, CodeMirror); the program uses
coder/websocket (ISC); see NOTICE.
