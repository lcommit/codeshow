# viewer

The codeshow viewer: a small static web app that shows a live session or a frozen snapshot
read-only, and checks every byte against its sha256 before showing it. It works from any
sub-path (e.g. GitHub Pages at `/codeshow/`) and talks only to its own origin.

- **Desktop/tablet (≥ 768 px wide and ≥ 500 px tall):** [dockview](https://dockview.dev) (MIT): the explorer panel on
  the left, one panel per open file; split and drag as you like (not persisted).
- **Phone (and phones in landscape):** a header (title, LIVE badge, Following/Browsing), a slide-out file drawer, a
  horizontally scrollable tab strip, the code full-width. Touch targets ≥ 44 px, safe-area insets,
  pinch-zoom allowed, soft wrap on by default.
- **Code:** [CodeMirror 6](https://codemirror.net) (MIT), read-only; language packs are separate
  chunks loaded on first use; find in file; the streamer's visible range and cursor line are
  shaded.

```
src/main.ts      entry: reads #s=<id> / #live=<session>, site.json, picks the layout
src/site.ts      site.json "data": where snapshots/ and live/ are (Pages: the viewer in view/, data in ../)
src/verify.ts    sha256 checks: manifest against the link/live.json, blobs against the manifest
src/live.ts      live.json long-poll, reconnect/backoff, end → final snapshot
src/tabs.ts      tab model (preview tabs) and Follow/Browse logic (no DOM; unit-tested)
src/tree.ts      file tree and filter (no DOM; unit-tested)
src/app.ts       the app: source, tabs, panes, explorer, header, status banner
src/editor.ts    one read-only CodeMirror view per tab
src/explorer.ts  filter box + tree
src/desktop.ts   dockview layout (a separate chunk: phones never load it)
src/phone.ts     phone layout
src/langs.ts     file name → language pack
src/text.ts      binary-file check, sizes (no DOM; unit-tested)
src/comments.ts  comment links (#c=): the codec, limits, excerpts, the 1,800-char fit (unit-tested; same fixtures as Go)
src/inflate.ts   a strict raw-inflate with a cap (decoding comment links)
src/notes.ts     comments drawn in CodeMirror (highlighted lines, notes under them, the line selection)
src/annotate.ts  writing comments: selection bar, composer, drafts in localStorage, share dialog
src/commentpage.ts  opening a comment link: banner, files verified by sha256 or excerpts, prev/next
web/             index.html (with the CSP), style.css, favicon
build.mjs        esbuild → dist/ (content-hashed names, LICENSES.txt, BUILD-INFO.txt, size report)
test/unit/       node --test (TypeScript run directly by Node ≥ 22.18)
test/e2e.mjs     Playwright against a scratch `codeshow serve` behind a /codeshow/ proxy
test/e2e-throwaway.mjs  the same for throwaway sessions (badge, follow, ended page, 404s)
test/e2e-comments.mjs   comments: select → comment → share → open; gone, tampered, XSS, no payload in requests
```

## The Discord Activity

`src/discord.ts` (entry) + `src/activity.ts` (logic, unit-tested) + `web/discord.html` are the
codeshow Discord Activity: the same viewer (`src/boot.ts` mounts it for both pages) with
`@discord/embedded-app-sdk` 2.5.0, built into `dist/discord/` and served by the relay at
`/discord/` (docs/DISCORD.md, docs/DISCORD-RELAY.md). Inside Discord every request goes to
`/.proxy/…` on the page's own origin with the Activity's bearer token; no cookies, no SSE (live
updates long-poll, falling back to polling when held requests keep failing).
`test/e2e-discord.mjs` runs it inside a fake Discord client and proxy.

## Build

```sh
viewer/build.sh            # npm ci (pinned by package-lock.json) + node build.mjs → viewer/dist
```

Needs Node.js 20+ (22.18+ to run the unit tests). `go build -tags embedviewer ./cmd/codeshow`
then embeds `viewer/dist` in the binary; without the tag the server serves `--viewer-dir`.

## Try it locally

```sh
ID=$(node viewer/test/make-snapshot.mjs viewer/test/fixtures/sample-project /tmp/cs-snaps)
node viewer/test/serve.mjs viewer/dist 8460 codeshow /tmp/cs-snaps &
open "http://127.0.0.1:8460/codeshow/#s=$ID"
```

## Test

```sh
(cd viewer && npm run check && npm test)   # typecheck + unit tests
node viewer/test/e2e.mjs                   # all browsers/devices; or name projects:
node viewer/test/e2e.mjs desktop-chromium iphone-se extras
node viewer/test/e2e-throwaway.mjs         # throwaway sessions (anonymous server, real deletion)
node viewer/test/e2e-discord.mjs           # the Discord Activity in a fake Discord (chromium webkit firefox extras)
```

The e2e test needs Playwright (`PLAYWRIGHT_DIR`, default `~/.cache/codeshow-lite/playwright`,
with chromium, firefox and webkit installed into `browsers/`). It writes
`docs/screens/lite-results.json` and `docs/screens/lite-*.png`.
