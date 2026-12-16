# Decisions

Unattended build; nobody was available to ask, so each choice is recorded here with the reason.
Newest phase last.

## Phase 1 — viewer bundle (2026-12-14)

### D1. code-oss pinned at `1.149.1` (commit `b26542a0…`), built from source
- Latest tags on 2026-12-14 were 1.150.0 and 1.149.1. A `.1` patch release is the more settled
  build, so 1.149.1. Pinned by tag *and* commit in `viewer/build.sh`; the script refuses a
  checkout at a different commit.
- Shallow clone at `~/.cache/codeshow-build/vscode` (not in the repo).
- Toolchain is pinned and private to `~/.cache/codeshow-build/tools`: Node 24.22.3 (what
  `.nvmrc` at the tag requires; the Mac has Node 22 globally, left untouched), checksum-verified
  against nodejs.org SHASUMS256, and pnpm 12.16.0 (the tag's `packageManager`). VS Code moved
  from npm to pnpm; `ELECTRON_SKIP_BINARY_DOWNLOAD` / `PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD` avoid
  downloads we don't need.
- Build target: `gulp vscode-web-min` (the official minified web build). A from-source build was
  possible, so no prebuilt fallback was needed. Full build ≈ 1–2 min after `pnpm install`.

### D2. Our own embedder page instead of the server's `workbench.html`
At this version the `web` target ships only the workbench module
(`out/vs/workbench/workbench.web.main.internal.js`, exports `create()`); the browser shell
(`vs/code/browser/workbench/workbench.js`) exists only in the `server-web` target. Like
vscode.dev, we embed: `viewer/web/index.html` is the whole shell. It
- derives every URL from the page's own folder, so the bundle works under any sub-path
  (`/codeshow/` on Pages) without rebuilding;
- reads `#s=<manifest sha256>`, fetches and verifies the manifest *before* booting (clear error
  page on mismatch / 404 / non-https), then calls `create()` with a one-folder
  `workspaceProvider` for `codeshow://<id>/<title-slug>`;
- passes settings as `configurationDefaults` (telemetry off, AI features off, experiments off,
  trust prompt off, README opened if present, `codeshow.snapshotBase` = `<page>/snapshots/`).
`#live=` shows a placeholder message in phase 1 (live mode is phase 3).

### D3. product.json: overrides, not a fork
`viewer/product.overrides.json` is merged over the tag's `product.json` before the build
(`null` deletes a key). Branding `codeshow`; no `extensionsGallery` (no marketplace, nothing to
install from); `enableTelemetry: false` and no telemetry/experiment endpoints;
`builtInExtensions`/`webBuiltInExtensions` emptied (otherwise the build downloads js-debug etc.
from the marketplace); `webviewContentExternalBaseUrlTemplate` and `webEndpointUrlTemplate`
removed so webviews and the extension-host iframe come from our own origin, not
`vscode-cdn.net`.
**Kept** `defaultChatAgent` and `onboarding*`: the 1.149 workbench throws at startup
("Onboarding requires a default chat agent product configuration") without them. No Copilot
extension is bundled and `chat.disableAIFeatures` is on. The e2e test asserts that a full session
makes **zero requests to any host other than the static server**.

### D4. Built-in extensions: allow-list via a one-line build patch
`viewer/extensions.allow` lists what ships: grammars for ~45 languages, a few themes, Seti
file icons, references-view, search-result, markdown preview. Removing extension folders breaks
the gulpfile (it hardcodes tsconfig paths), so `viewer/patches/0001-web-extensions-allow-list.patch`
adds a filter on `CODESHOW_WEB_EXTENSIONS` to the web packaging step. The checkout is reset after
each build. Not shipped: git/GitHub, auth, debug, npm/tasks helpers, emmet, JSON/CSS/HTML/TS
language servers, notebooks, copilot, simple-browser.

### D5. The `codeshow` extension is a real built-in (plain JS, no bundler)
`viewer/extension/` is copied to `extensions/codeshow` before the build, so it lands in the
build-time built-in list (cannot be uninstalled or disabled from the UI). Plain CommonJS with
only `require('vscode')`, packaged as-is by the build. It uses two API proposals that
built-ins may use, `fileSearchProvider2` (Ctrl/Cmd+P) and `textSearchProvider2` (find in files);
both registrations are guarded so a future tag without them still serves files.
`codeshow.snapshotBase` has `application` scope so a snapshot's own `.vscode/settings.json`
cannot redirect it.

### D6. Snapshot layout `snapshots/<id>/{manifest.json, blobs/<sha256>}` (see SNAPSHOT-FORMAT.md)
Self-contained folder per snapshot, matching the SPEC's "snapshots/<hash>/". Blobs are not shared
across snapshots on disk; git already stores identical content once, so the Pages repo does not
grow from duplicates (the deployed site does, which is fine at code sizes). The id is the sha256
of the manifest *bytes as served*; the viewer never re-serialises, so producer quirks can only
cause a loud mismatch. Manifest entries are validated (relative, no `..`/empty segments, no
duplicates, no file/folder clash) and every blob is checked when read. A mismatch is never
shown: error page (manifest) or error dialog + red status bar item (blob).

### D7. "Read-only, no terminal/tasks/debug/install" — how it is achieved
- Read-only: the file system provider is registered `isReadonly` and rejects every write; the
  editor shows "This is a read-only codeshow snapshot." Verified in e2e (typing is ignored).
- Terminal: there is no terminal backend in a server-less web workbench; "Create New Terminal"
  is not even offered (probed with Playwright).
- Debug: no debugger extensions are shipped ("Start Debugging" not offered).
- Extensions: no gallery, no "Install from VSIX" command offered.
- Tasks: the "Tasks: Run Task" command still exists (core contribution), but there are no task
  providers and no process/terminal backend to run anything. Known cosmetic gap: the activity
  bar still shows the (empty) Source Control / Run and Debug / Extensions icons. Hiding core view
  containers would need patching workbench source; not worth carrying a patch for in phase 1.

### D8. Size trims
Bundle measured at 94 MB before trims, 68 MB after (Pages limit used: < 100 MB, files < 100 MB):
- dropped `out/vs/sessions` (46 MB, the separate Agents window, never loaded by our embedder);
- dropped tree-sitter grammars except css/ini/regex (used only by opt-in experimental editor
  settings, the terminal and chat, all absent/off; `editor.experimental.treeSitterTelemetry`
  is forced off);
- dropped `nls.*.json` build metadata, source maps and their `sourceMappingURL` comments
  (which pointed at Microsoft's CDN), PWA manifest/icons with Microsoft-styled artwork.
The e2e test checks for console errors and failed requests after these trims (none).

### D9. Repo does not contain the built bundle
`viewer/dist/` is git-ignored; `viewer/build.sh` regenerates it. Publishing (phase 3) copies a
fresh build into the gh-pages checkout. `.nojekyll` is written into the bundle for Pages.

### D10. Test tooling
Playwright 1.66 + headless Chromium installed under `~/.cache/codeshow-build/playwright`
(not in the repo). `viewer/test/serve.mjs` imitates Pages: serves only under `/codeshow/`,
redirects `/codeshow` → `/codeshow/`, no directory listings.

## Phase 2 — the generic core (2026-12-14)

The CHANGE of 2026-12-14 (generalise: anyone installs the plugin, anyone runs a server, hosted
mode later) overrides the single-user parts of the SPEC. Phase 2 builds single-user mode; the
schema and API are shaped for hosted mode (accounts, scoped keys, per-account ownership checks).

### D11. One Go module at the repo root; the repo root is also the Neovim plugin
`github.com/lcommit/codeshow` (guessed from the launchd label; change the module path if
the repo lives elsewhere). `cmd/codeshow` + `internal/{snapshot,exclude,store,server,config,review,publish,funnel}`.
The plugin lives at `lua/codeshow/`, `plugin/codeshow.lua`, `doc/codeshow.txt`, so
`{ "OWNER/codeshow", opts = {…} }` works with lazy.nvim, and packer, vim-plug and native packages
work too. Licence MIT ("The codeshow authors"), with a NOTICE for code-oss.

### D12. API shape (docs/PROTOCOL.md)
- Ingest: `/api/v1/…` with `Authorization: Bearer cs_live_…`. Sessions, a missing-blobs query,
  blob batches as simple frames (`<sha256> <size>\n<bytes>`…) so a whole project uploads in a few
  requests rather than one curl per file, a full manifest `PUT`, a `PATCH` with `{base, set, delete}`
  (409 if `base` is stale, then the client sends everything), cursor `PUT`, `end`.
- The server builds the manifest itself (canonical bytes, SNAPSHOT-FORMAT.md), so a client cannot
  produce a malformed snapshot. Live manifests use the same format as frozen ones (no `ended`),
  and the viewer verifies them the same way.
- Viewer read API, public-by-link: `/live/<id>/live.json` (long-poll with `?after=<seq>&wait=<s>`),
  `/live/<id>/events` (SSE, same JSON), `/snapshots/<hash>/manifest.json` and
  `/snapshots/<hash>/blobs/<sha>`. A blob is served only through a manifest that lists it.
- The viewer uses long-poll, not SSE: one code path, works through every proxy, and reconnects
  naturally. SSE is there for other clients.
- Session ids are 128 random bits (lowercase base32, 26 characters). Unknown ids, and other accounts'
  ids, both get 404.
- Freeze: `end` re-issues the last manifest with `ended` set, stores it as final (immutable), and
  deletes the session's live manifests. The server keeps only the 3 newest live manifests per
  session while it is live, so a long stream does not grow the database at one manifest per save.
  Blobs are not garbage-collected yet (they are small text files; GC comes with hosted quotas).
- Idle sessions are frozen after `idle_end` (12 h), so a streamer who quits Neovim without
  `:Codeshow stop` still ends up with a frozen snapshot. The plugin does not block Neovim's exit
  to end a session.

### D13. Exclusions: same rules in Lua and Go, enforced on both sides
The SPEC list (`.env*`, `*.pem`, `*.key`, `id_*`, `secrets*`, `credentials*`, `.git/`, gitignored,
> 1 MB, binaries) plus close relatives: `*.p12 *.pfx *.jks *.keystore *.kdbx *.asc *.gpg
*.tfstate* *.tfvars .netrc _netrc .npmrc .pypirc .pgpass .htpasswd .git-credentials *.ovpn
*.mobileprovision`, folders `.ssh .gnupg .aws .azure .kube .docker .hg .svn`, symlinks, and any file
containing a PEM/OpenSSH/PGP **private key block** (catches a key pasted into `notes.txt`).
`id_*` is applied literally (it also excludes e.g. `id_test.go`); safe over clever. Binary = a
NUL byte in the first 8000 bytes (git's rule).
Server side: manifest paths are checked against the same rules (422 lists them), and every blob
is checked for size, binary content and private keys before it is stored. The cursor never
reveals the name of an excluded file. `TestRulesMatchLua` fails if the two lists drift apart.
Gitignore is client-only (the server cannot know it): `git ls-files --cached --others
--exclude-standard`, and `git check-ignore` for files first seen on `:w`. Outside git, a walk skips
`node_modules`, `target`, `dist`, `build`, `.venv` and similar.

### D14. Plugin sync engine: desired state + one pump, not an operation queue
The plugin keeps the desired state (files → sha, cursor, end-requested) and the last
acknowledged server state. A single pump runs one request chain at a time and always sends the
current difference. So edits coalesce ("queued N" counts differences, not saves; 30 saves during
the outage test became 2 queued changes) and an outage costs nothing but a few catch-up requests.
Backoff runs from 1 s, doubling to `max_backoff` (30 s), with ±20 % jitter. 401/403 stop and
notify once. 409 base-mismatch falls back to a full manifest. 422 marks the rejected files
excluded and carries on. 404 starts a new session.
Hashing uses `vim.fn.sha256` in ~8 ms slices (`vim.schedule`) with an mtime/size cache, so even
the first scan never freezes the editor. All network I/O is curl via `vim.system`.

### D15. Key handling in the plugin
Order: `opts.key` (string or function), then `$CODESHOW_KEY`, then `~/.config/codeshow/key`
(`$XDG_CONFIG_HOME`, `%APPDATA%` on Windows). `:checkhealth` warns if that file is readable by
others. The key reaches curl through a 0600 header file in Neovim's private temp dir
(`-H @file`), never through argv, which other local users can read with `ps`. The file is deleted
on stop or exit. Status and health show only the first 14 characters (`cs_live_xxxxxx…`).

### D16. Server key storage
Keys are `cs_live_` + 256 random bits (base32). Only sha256(key) is stored. The lookup is by
that hash and is followed by a constant-time compare. Revoked or expired keys, and suspended
accounts, all get 401. Scopes are `push-live` and `read-private` (the latter for hosted mode).
First run: the admin key is printed once if stderr is a terminal. Otherwise (launchd, systemd,
Docker) it goes to `<data>/initial-key` (0600) and the log shows only the prefix: printing it to a
service log would leak it into log files.

### D17. Viewer served by the server; Pages stays an optional export
`codeshow serve` serves the viewer from `--viewer-dir`, or from the binary itself when built with
`-tags embedviewer` (`viewer/embed.go` embeds `viewer/dist`, ~76 MB binaries). A self-hoster
needs nothing else. Live links point at the server (`https://server/#live=<id>`). On end, open
tabs switch to `https://server/#s=<final>`: the extension runs `vscode.openFolder`, which reaches
the page's `workspaceProvider.open`, which sets the hash. GitHub Pages is a separate, permanent
copy made by `codeshow publish`. Public read routes send `Access-Control-Allow-Origin: *` so a
Pages-hosted viewer could read a server's live API later. Blobs are served with
`Content-Security-Policy: sandbox` and `nosniff`, so an uploaded HTML file can never run on the
viewer's origin.

### D18. Live mode in the viewer
`#live=<id>` → folder `codeshow://live-<id>/<title>`. The extension long-polls live.json and loads
each new manifest as a verified Snapshot (a shared, content-addressed blob cache). It fires
`onDidChangeFile` (Changed/Created/Deleted) with per-file mtimes, so VS Code reloads open
editors (it skips reloads when mtime and size are unchanged).
Follow mode opens the streamer's file, scrolls to their top line (VS Code keeps up to 5 lines
above for its sticky-scroll header), selects their cursor, shades their visible range and marks
the cursor line. The status bar shows "Following"/"Browsing": one click toggles. Opening another
file yourself switches to Browsing automatically. A late visitor to an ended live link is
redirected to the frozen URL.

### D19. Publishing and funnel are gated by a review that cannot be bypassed
`internal/review` shows a full-screen Huh form:
1. a summary (repo, branch, folder/title, file count, size, the public link);
2. the file list;
3. the excluded-files list;
4. a pre-flight checklist where every item must be ticked;
5. a Confirm defaulting to Cancel.

Executors (`publish.Execute`, `funnel.Execute`) require a `review.Approval`, which only
`review.Run` can create, and which is bound to the sha256 of the summary that was shown. There are
no flags to skip it. Without a terminal the commands refuse (`ErrNotInteractive`). Pre-flight
failures make approval impossible: excluded paths in the snapshot, missing or corrupt blobs, a
checkout pointing at another remote, a funnel port already in use, or a funnel target that
answers the ingest API.
`codeshow live` funnels only the **read-only listener** (`public_listen`, a second port routing
the viewer, live and snapshot paths but not `/api/`). Turning funnel off (`codeshow live off`)
needs no review. Tests drive the real binary through a pty against a local bare git repo and a
stub `tailscale` that records its arguments.

### D20. Config
TOML at `--config`, else `$CODESHOW_CONFIG`, else `~/.config/codeshow/server.toml` if present. Then
`CODESHOW_*` env, then flags. Unknown keys are an error (typos must not silently turn a setting
off). Subcommands accept flags before or after positional words (`codeshow live off --config X`).
Go's flag package alone ignored `--config` there; see D22.

### D21. Owner deployment
Binary `~/.local/bin/codeshow` (embedded viewer); data `~/Library/Application Support/codeshow`;
launchd `com.example.codeshow` on `127.0.0.1:7773`, plus the read-only listener on
`127.0.0.1:7774` (localhost only; for a future funnel); `tailscale serve --bg --https=8451
http://127.0.0.1:7773` (tailnet only). Details and undo commands are in OPERATIONS.md. Funnel is
not enabled. On this Mac all three funnel-capable ports (443, 8443, 10000) are already taken by
other services, so `codeshow live` refuses in pre-flight until the owner frees one.

### D22. Incident during testing (recorded for honesty)
An early version of the funnel test ran `codeshow live off --config <test config>`. Go's flag
parsing stopped at `off`, so the test config was ignored and the default `tailscale` CLI ran:
`tailscale funnel --https=443 off`. It hung and was killed within minutes.
`tailscale serve status --json` afterwards showed all 9 existing serve entries unchanged and
funnel never enabled (no `AllowFunnel`). Fixes:
- interspersed flag parsing (`parseArgs`), plus a regression test;
- every test that runs the binary puts a logging `tailscale` shadow stub first on `PATH` and
  fails if it is ever called;
- test servers use a scratch `XDG_CONFIG_HOME`.

## Phase 3 — hosted mode, full verification, docs (2026-12-14)

### D23. Hosted mode is the same binary with a server-rendered web UI
`codeshow serve --hosted` (or `hosted = true`) adds `internal/web`: sign-in, dashboard, admin,
terms and abuse pages as plain HTML forms rendered with `html/template`. There is no JavaScript at
all, so the CSP can be `default-src 'none'` with one hashed `<style>`. The pages live next to the
viewer under the same public URL (`/home`, `/signin`, `/auth/…`, `/dashboard`, `/admin`,
`/terms`, `/abuse`), and every link is built from `public_url`, so a sub-path deployment
(`https://host/codeshow/`) works. Hosted mode refuses to start without `public_url`, because OAuth
redirects and email links must be absolute. The ingest and viewer APIs are unchanged; single-user
mode simply doesn't mount the web UI.

### D24. Identities: GitHub user id or email address; no account linking
- A GitHub account is keyed by its numeric id. The login is display-only and updated at each
  sign-in, because logins can be renamed and ids cannot. Only the `read:user` scope is requested,
  the GitHub token is used once and never stored, and GitHub emails are ignored (unverified, and
  they would collide with email identities).
- An email account is keyed by the lower-cased address.
- The two kinds are never linked: the same person signing in both ways gets two accounts. Linking
  is a feature with real security edges (proving control of both identities), and nothing needs
  it yet.
- Signup is open by default when at least one provider is configured; `[auth] signup = false`
  closes it. With no provider configured, signup is off and accounts come from
  `codeshow admin users add`.
- Admins come from the `codeshow admin role` CLI, or from `[auth] admins = ["github-id:ID",
  "email:ADDR"]` (numeric GitHub ids since the review, D39), applied at sign-in. Account 1 (created on first run) is the operator's admin and
  signs in with `codeshow admin login-link admin`, which prints a one-time link that reuses the
  magic-link confirm page.

### D25. Browser sessions and CSRF
- **Session cookie:** a random 256-bit token; only its sha256 is stored. It is HttpOnly and
  SameSite=Lax. Lax rather than Strict because it must survive the top-level redirect back from
  GitHub; Lax still blocks cross-site POSTs.
- **Cookie name and lifetime:** over https the cookie is Secure with a `__Host-` prefix (or
  `__Secure-` under a sub-path, since `__Host-` requires Path=/). It lasts 30 days
  (`[auth] session_ttl`).
- **Sign-in, sign-out, suspension:** each sign-in mints a fresh token, so there is no session
  fixation. Sign-out deletes the row, so copies of the cookie die too. Suspension deletes all of
  the account's browser sessions.
- **Every POST** needs a CSRF token:
  - signed in: the session's own random token;
  - before sign-in (email form, magic-link confirm, abuse form): a double-submit cookie
    (SameSite=Strict).
  Tokens are compared in constant time.
- **Same-origin check:** independently of the token, any POST whose `Origin` is not the public
  origin, or whose `Sec-Fetch-Site` is cross-site, is refused.
- **Pages** are `no-store`, `frame-ancestors 'none'` and `X-Frame-Options: DENY`, with
  `Referrer-Policy: no-referrer` (the magic-link token is in a URL; see D27), HSTS over https, and
  `form-action 'self'`.

### D26. GitHub OAuth state
`/auth/github` stores a random state (hashed, 10 minutes, single use) and also puts it in a
cookie scoped to `/auth/github`. The callback needs both: the cookie must equal the `state`
parameter (constant-time), and the stored state must be consumable. The stored state is consumed
even when the cookie check fails, so:
- a captured callback URL opened in a victim's browser is refused (login CSRF);
- a replayed callback is refused;
- a forged state never matches.
`TestOAuthStateIsBoundAndSingleUse` covers all three. A provider error or denial leads back to
the sign-in page; no account is created.

### D27. Email magic links
- **Issuing:** POST an address and the server stores a random 256-bit token (hashed) for 15
  minutes (`link_ttl`). The mail contains `public_url/auth/email/verify?token=…`.
- **Using:** the GET shows a confirm button, and only the POST consumes the token, atomically and
  once (`TestLoginTokenSingleUseUnderRace`). That way mail scanners that prefetch links cannot
  burn the token or sign anybody in.
- **No account enumeration:** the response is identical whether or not the address has an
  account, and with signup closed unknown addresses get no mail.
- **Limits:** sign-in attempts per IP (`auth_per_hour`) and 5 links per address per hour.
  Addresses are parsed strictly (no CR/LF; the mail builder also refuses header injection).
- **Mail transport:** SMTP uses implicit TLS on 465, otherwise STARTTLS. It refuses to send
  credentials without TLS. `capture_dir` writes `.eml` files (0600) instead of sending; the tests
  and the e2e run use that.
- **Known trade-off:** the token is in a URL (inherent to magic links). It is short-lived and
  single-use, the confirm page sends no referrer, and the server logs never contain query
  strings.

### D28. Blob ownership is per account; files on disk are shared
Phase 2 stored blobs globally and answered "missing blobs" globally. In hosted mode that would be
an **oracle**: account B could learn whether anyone had uploaded a given file (say, a well-known
`.env` template with a guessable secret). B could also put a hash it had never uploaded into its
own manifest and then read the content through its own snapshot. Now:
- **Ownership:** an `account_blobs` row records that an account uploaded a blob. Missing-blob
  queries and manifest checks consult only the caller's rows. The bytes must always be uploaded
  (proof of possession), even if the file already exists on disk.
- **Storage quota:** per-account storage is the sum of the account's own blobs.
- **Garbage collection:** `manifest_blobs` indexes which blobs each manifest uses. GC removes
  ownership no manifest of that account uses (after a grace period, so blobs uploaded just before
  their manifest survive), then removes files nobody owns. It runs every 10 minutes, right after
  deletions in the web UI, and on demand (`codeshow admin gc`). A process mutex orders file
  creation against deletion. Only the server process deletes files, unless an operator runs
  `admin gc` by hand.
- **Migration:** phase-2 databases upgrade in place (schema version 2 in `meta`). Every existing
  blob becomes account 1's and every manifest is indexed (`TestMigrateFromV1`).

### D29. Scopes; private snapshots deferred
- `push-live`: start sessions, upload, set manifests and cursor, end. It can also list its
  account's sessions.
- `read-private`: read the account's own data through the API (`GET /api/v1/sessions`,
  `/api/v1/usage`, `/api/v1/whoami`), but never push. It suits dashboards and stream tooling that
  should not be able to write.

Private snapshots (viewable only with a read key) are **deferred**. The viewer is a static page
that may be hosted on Pages, so a read key would have to travel in the URL (forbidden: "no key in
URLs"), or in a cookie that only works on the server's own origin and only for the owner.
Neither gives a sound design for "my viewers but not the public". Every link is therefore
public-by-link: live ids are 128 random bits, snapshot ids are 256-bit content hashes. The
dashboard says so.

### D30. Limits (config `[limits]`; per-account overrides with `codeshow admin quota`)

| limit | single-user default | hosted default | when hit |
|---|---|---|---|
| `storage_per_account` | unlimited | 500 MB | 413 "storage quota exceeded (…)" |
| `live_sessions` per account | unlimited | 3 | 409 "too many live sessions (n of m); end one first" |
| `keys_per_account` (active) | unlimited | 20 | dashboard refuses |
| `max_files` / `max_bytes` per project | 20000 / 200 MB | same | 413 |
| `viewers_per_session` (waiting long-polls/SSE) | 1000 | 300 | 429 + Retry-After |
| `key_rate` (req/s per key, burst 10×) | 50 | 20 | 429 + Retry-After |
| `ip_rate` (API/live/snapshots, per IP, burst 20×) | 200 | 50 | 429 + Retry-After |
| `auth_per_hour` (sign-in/report attempts per IP) | 60 | 20 | 429 page |
| `signups_per_hour` (whole server) | – | 30 | "too many new accounts" |

- **Mode defaults:** single-user is your own server, so its quotas are off. Hosted defaults are
  conservative.
- **Status codes:** the codes were picked for the plugin. 429 means "keep it queued and retry"
  (new `throttled` state). 409 and 413 stop the session with the server's message, because
  retrying cannot help.
- **Client IP:** taken from `X-Forwarded-For` only when the direct peer is in `trusted_proxies`
  (default localhost), and then the right-most untrusted hop is used.
- **Implementation:** limiters are in-memory token buckets (one process, so no coordination is
  needed).

### D31. Abuse reports and takedowns
- **Reporting:** the viewer gets a "Report" status-bar item when the server provides a `report`
  URL in `site.json` (D35). It opens `/abuse` with the snapshot or session filled in. Anyone can
  file a report, subject to CSRF protection and a per-IP limit.
- **Takedown:** an admin takes content down from the report list, the admin page or
  `codeshow admin takedown <link|session|hash>`. The session is ended if live. Every read of it
  (live.json, SSE, manifest, blobs) answers **451**, and pushes to it answer 451. The owner sees
  "taken down (reason)" in the dashboard. Open reports about the same session are resolved
  automatically. Data is kept for review until the owner or an admin deletes it, and
  `restore` undoes a takedown.
- **CLI changes reach a running server:** the admin CLI is a separate process that writes to the
  same SQLite database. It bumps a change epoch in `meta`. The server polls that epoch every 2 s
  and drops its live-state cache, so viewers waiting on a long-poll get the 451 within seconds
  (`TestTakedownFromAnotherProcessReachesViewers`).

### D32. Manifests are revalidated, not cached as immutable (found by the e2e run)
The first hosted e2e run failed "takedown shows 451": the browser had cached the manifest as
`immutable` for a year, and kept showing a snapshot after its takedown. Deleted snapshots had the
same problem. Manifests are now served `Cache-Control: no-cache` with `ETag: "<hash>"`, so every
load is a cheap 304 revalidation, and a takedown or deletion reaches everyone on their next load.
Blobs stay immutable: the viewer only reaches them through a manifest. Static copies exported
to Pages are outside the server's control; a takedown cannot reach those.

### D33. Plugin `max_backoff` default 30 s → 10 s (found by the e2e run)
With 30 s, the plugin caught up **31 s** after a 30-s outage ended: the backoff had reached its
cap just as the server returned. For a streamer that is a long time for viewers to see stale code.
With 10 s, catch-up measured **4.8–4.9 s** in both modes. A retry every ~10 s per offline client
costs nothing (one curl).

### D34. The plugin reports rejections plainly
- **401/403** names the key prefix and the server's reason ("key has been revoked", "key has
  expired", "account is suspended"; the server now distinguishes them, which only the token
  holder can learn). Then the plugin stops sending: state `unauthorized`, edits stay local, and
  `:Codeshow start` with a good key resumes.
- **429** moves to a `throttled` state, keeps changes queued and retries.
- `:checkhealth` shows the server's reason too.

### D35. Viewer additions
- `index.html` fetches an optional `site.json` from its own folder. `codeshow serve` provides
  `{mode, home, report, terms}`; GitHub Pages has none, so nothing changes there.
- With a `report` URL the extension shows the Report item.
- A link without a snapshot redirects to the hosted home page.
- HTTP 451 shows "taken down by the server operator" and 429 shows a retry message.
- The viewer bundle was rebuilt (`viewer/build.sh`, 68 MB, 1653 files).

### D36. End-to-end harness: Neovim driven over its RPC socket
`test/e2e/full.mjs single|hosted` runs everything for real:
- the binary;
- headless Neovim instances with the plugin;
- the viewer bundle behind a `/codeshow/` sub-path proxy;
- headless Chromium;
- in hosted mode, a fake GitHub OAuth provider (an authorize page the test fills in, a token
  endpoint and `/user`) and email captured to files.

The script plays the streamer through `nvim --server SOCK --remote-expr` (`test/e2e/rpc.lua`).
Every RPC round trip is itself a responsiveness probe, measured from outside Neovim. An in-editor
10 ms timer measures event-loop gaps.

### D37. Account deletion
Deletion is self-service in the dashboard: the user types the account name to confirm. It
removes the account, its keys, sessions, live and frozen snapshots, browser sessions and blob
ownership, all through `ON DELETE CASCADE`. GC then removes files nobody else owns; files another
account also uploaded stay (`TestTenantIsolation`). Waiting viewers of its live sessions get 404.
Admins can delete an account with `codeshow admin delete-user <user> --confirm <name>`.

### D38. The key's curl header file exists only while a request is in flight (found while testing)
Phase 2 wrote one 0600 header file per session into Neovim's private temp dir and deleted it on
`:Codeshow stop` or on exit. If Neovim was *killed* (SIGTERM/SIGKILL, a crash), the file stayed
behind; while writing the docs a test Neovim left one. It was 0600 in a 0700 per-user dir, so only
the same user could read it, but it was still a secret on disk with no reason to be there. Now each
request writes its own header file and deletes it as soon as curl exits. The key is still never in
argv. The e2e runs check for leftover files after a SIGKILL and find none.

### D39. Independent review fixes (2026-12-14)
An independent review found and fixed the following. Each fix has a test that fails on the old
code.
- **Secrets**:
  - Name patterns now apply to folder names too (`secrets/`, `credentials/`, `.env/`).
  - Any `-----BEGIN … PRIVATE KEY` header, and PuTTY key files, count as private keys.
  - `*_history` and `application_default_credentials.json` are excluded.
  - The plugin never shares the codeshow key file itself.
  - It refuses to share the home folder, a folder above it, or a filesystem root.
  - If git fails inside a git repo, the plugin no longer walks the folder (which ignored
    `.gitignore`). A `check-ignore` failure (inside a submodule, beyond a symlink) means
    "don't share".
  - Files reached through a symlinked folder that leads outside the project are refused.
  - The cursor never names a file that was just excluded.
- **Auth**:
  - `[auth] admins` takes `github-id:<numeric id>` or `email:` entries; a GitHub login can be
    renamed and registered by someone else. The old `github:LOGIN` form is a config error.
  - Expired keys can't be rotated (that bypassed the key limit).
  - The magic-link rate limit counts per (address, client) plus a looser per-address cap, so a
    stranger can't lock someone out of email sign-in.
  - `Origin: null` is accepted only with `Sec-Fetch-Site: same-origin`. Chrome sends `null` for
    same-site posts from our no-referrer pages.
  - The OAuth binding cookie is `__Host-` over https.
  - Sign-in links are sent without STARTTLS only to a relay on this machine.
- **Server**:
  - A manifest's file sizes must match the uploaded blobs (they were trusted, which bypassed the
    per-project byte limit).
  - Titles and excluded names are cleaned of control characters and bidi overrides; they could
    hide lines in the publish review.
  - An ended session's `live.json` names its final manifest, because the live ones are pruned.
    The viewer goes straight to the frozen snapshot instead of retrying a 404 forever.
- **Publish**:
  - Pre-flight refuses a checkout that isn't clean and on the Pages branch.
  - Execute runs `git clean`, and before committing it aborts if anything other than the viewer
    bundle and the reviewed snapshot is staged.
  - The push goes to the reviewed URL, not `origin`, so a `pushurl` can't redirect it.
- **Viewer**:
  - Webviews (Markdown preview) used to load from Microsoft's `vscode-cdn.net`. They now load from
    the bundle (`webviewEndpoint`).
  - VS Code requires webviews on a separate, hash-named origin, so with a same-origin endpoint the
    preview stays blank by design. It leaks nothing. A self-hoster with a wildcard domain could
    serve them properly later.
  - `$(icon)` codes in a live title are not rendered.
- **Plugin robustness**:
  - git missing no longer throws mid-start.
  - `:Codeshow stop` after an error (e.g. quota) freezes what the server already accepted instead
    of retrying the refused upload forever.

## Onboarding phase 1: setup, sign-in, sharing in Neovim (2026-12-14)

Goal (owner's words): install, run one command, and sharing just works; keys never on screen;
never share the home folder; files you did not choose stay private. Built: `config.toml` +
`codeshow config --json`, `internal/capture` + `codeshow capture`, loopback browser sign-in (CLI and
hosted server), the `codeshow setup` / `share` / `login` TUI, the Neovim hookup step, and the
plugin changes. Packaging and the full verification run are phase 2.

### D40. Layout
`internal/userconfig` (config.toml, share rules, key file), `internal/capture`, `internal/cliauth`
(CLI half of sign-in), `internal/web/cli.go` (server half), `internal/setup` (TUI, Neovim hookup,
server probe, local service, clipboard, test push), `internal/termguard` (D44),
`cmd/codeshow/onboard.go` (`setup`, `share`, `login`, `config`, `capture`).

### D41. Browser sign-in hands over a one-time code, not the key
The SPEC says the server "redirects the key to the loopback". It doesn't: the redirect carries a
one-time **code**, and the CLI exchanges code + PKCE verifier for the key in a direct POST
(`/cli/token`). So the key is never in a URL, browser history, a page, or a proxy log, and a
stolen redirect is useless (no verifier). Details:
- `state` (256 bits) is checked in constant time by the loopback listener; a wrong state is
  answered 400 and the CLI keeps waiting (another local user guessing the port can't end or
  hijack the sign-in). The listener only answers `GET /callback` with `Host: 127.0.0.1:<port>`
  (no DNS rebinding).
- The code is 256 bits, stored hashed, 5 minutes, and **burnt on its first exchange attempt
  whatever the outcome**, so it cannot be retried with guessed verifiers.
- The approve page is a POST with the session CSRF token, refuses cross-site posts (as every
  form), names the computer ("Create a key for codeshow on <host>?"; the name is stripped of
  control/bidi characters), and allows `form-action http://127.0.0.1:<port>` in its CSP only (the
  redirect after a form post is subject to form-action).
- Signed out: the request is remembered in a 15-minute cookie holding only a re-validated
  `cli/authorize?…` path; after GitHub or email sign-in the browser returns to the approve page.
- The key: scope push-live, no expiry, named "codeshow on <host>", revocable in the dashboard;
  the key limit applies. Port must be ≥ 1024.
- Single-user servers have no accounts, so no browser sign-in there: paste, clipboard, or (for
  a server setup installs on this computer) its first-run key.
Tests: `internal/web/cli_test.go` (signed in, sign-in-first, deny, wrong state, foreign Host,
stolen code with a wrong verifier burns it, replay, CSRF/cross-site, input validation, key and
code never in the server log).

### D42. Typing or pasting a key shows nothing
- Paste: a custom Bubble Tea input that renders no characters, no dots, no length (bubbles'
  textinput was not used: even EchoNone moves a cursor). Shape check first (`cs_live_…`), then
  `GET /api/v1/whoami`; only a key the server accepts (and that can push) is saved.
- Clipboard: read with pbpaste / wl-paste / xclip / xsel, never displayed. If it doesn't look like
  a key it is left alone and nothing is sent. If it does, the clipboard is cleared right away
  (pbcopy with empty input, `wl-copy --clear`, xclip from /dev/null, `xsel --clear`) and the
  screen says which tool did it, or says plainly to clear it by hand.
- Shown: the first 10 characters (`cs_live_ab…`). Saved: the existing key file, 0600 in a 0700
  folder, atomically. Never in config.toml, never logged, never in argv.
- The setup pty tests assert the key (and any 12-character prefix of it) never appears in the
  raw output bytes.

### D43. Screen-capture detection is best effort and never blocks
- Each finding names what was seen. **Active** findings (OBS, Streamlabs, Ecamm, Loom, Screen
  Studio, `screencapture -v`, the macOS capture toolbar, Zoom's `CptHost` sharing helper, Linux
  recorders, ffmpeg with a grab input, an active PipeWire screen-cast node) turn the caution into
  the red warning and can trigger auto-start. **Weak** ones (Zoom/Teams/Discord/Slack running,
  QuickTime open) are only mentioned: they are open most of the day, and treating them as "live"
  would make the warning meaningless and auto-start fire constantly.
- macOS: there is no public API that tells one app another app is capturing the screen
  (ScreenCaptureKit and `CGPreflightScreenCaptureAccess` only cover the calling app; the menu-bar
  recording indicator has no API). So processes only (`ps`), pure Go, no cgo.
- Linux: `/proc` and `pw-dump`: `Video/Source` nodes from a portal or compositor (xdpw, gnome-shell,
  mutter, kwin, …), not cameras (v4l2/libcamera), that are running or linked.
- Known false negatives (documented, accepted): screen sharing from a browser tab (Meet,
  StreamYard, Discord in a browser), Discord/Teams sharing (only "weak"), X11 capture by tools not
  listed, OBS renamed or in a Flatpak with an unexpected process name, remote capture (capture
  card, second machine).
- Evidence on this Mac: `screencapture -v` exits at once from this unattended session (no Screen
  Recording permission for it), so it could not produce a real recording. Instead a real process
  named `OBS` was started and stopped: `codeshow capture --json` reported
  `{"active":true,"findings":[{"what":"OBS is running",…}]}` while it ran and
  `{"active":false,"findings":[]}` after. The pw-dump fixtures are written in pw-dump's format by
  hand (no Linux machine here); the owner's Linux laptop is the real check.
- `$CODESHOW_CAPTURE_FAKE` replaces detection in tests ("none", or "!OBS is running;Discord").

### D44. No terminal queries at all (the Ghostty bug)
The SPEC blamed glamour's auto style. The pty test found a second, bigger source: **bubbletea
v1's package `init()` calls `lipgloss.HasDarkBackground()`**, which sends OSC 11 *and* a DSR
cursor query when the program starts, for every `codeshow` command, before `main` runs. That is
almost certainly the owner's Ghostty bug (the publish review had it too). Fix:
`internal/termguard`, which depends only on lipgloss and pins the background in its own `init`.
Go initialises ready packages in import-path order, and ".../codeshow/internal/termguard" sorts
before "github.com/charmbracelet/bubbletea", so it always runs first. Then `setup.Pin` sets the
real choice (flag, `$CODESHOW_THEME`, which the plugin sets from 'background', config,
`$COLORFGBG`, else dark). (Phase 1 also gave glamour a fixed style; glamour is gone since D56.) The setup pty tests fail on any OSC 4/10/11, DA1/DA2, DSR,
XTVERSION, kitty-keyboard or DECRQM sequence in the output; they failed before the fix.

### D45. config.toml
- `~/.config/codeshow/config.toml` (`$XDG_CONFIG_HOME`, also on macOS, so there is one place).
  Generated with explanatory comments; the user's own comments are not kept when setup rewrites
  it (values are). Unknown keys are an error. `~/` is expanded. 0600.
- Per project: `only`, `exclude`, `share`, `auto_start`. Rule: built-in secret rules and
  .gitignore always win; then the most specific matching `share`/`exclude` entry; then `only`;
  then shared. "Most specific" lets `:Codeshow share` share one file inside an excluded folder
  and `:Codeshow unshare` hide one file inside a shared folder. A Go test feeds Go's answers for
  72 cases to the Lua copy so the two cannot drift.
- The plugin reads it via `codeshow config --json` and does **not** parse TOML itself: arrays of
  tables are not a "trivial subset". `:checkhealth` says file settings need the program. Options
  passed to `setup()` override the file.

### D46. The Neovim hookup line goes at the TOP, guarded
- Probe: a real `nvim --headless` with the user's config (NVIM_APPNAME honoured, 20 s limit)
  reports whether `:Codeshow` exists. If not, and the packaged plugin is found, setup shows a
  diff of ONE line and adds it on confirm, after backing the file up (`init.lua.codeshow-backup`,
  or with a timestamp if that exists). The line is
  `if (vim.uv or vim.loop).fs_stat("<site>") then vim.opt.packpath:append("<site>") end -- codeshow: …`
  (an `isdirectory()` equivalent for init.vim), so it is harmless after an uninstall.
- At the top, not the bottom: an error or an early `return` later in init.lua would skip it.
  Packages under 'packpath' load after init, so the top works.
- Idempotent by a marker; follows a symlinked init file (dotfile managers) instead of replacing
  the link; creates init.lua if there is no config.
- Plugin managers (lazy.nvim, packer, vim-plug, paq, mini.deps, rocks, pckr, vim.pack) are detected
  by scanning the config, and left alone: lazy.nvim resets 'packpath' and loads plugins itself, so
  the line would not work there anyway. Setup shows `{ dir = "<plugin>", lazy = false }` (review: not `cmd = "Codeshow"`, which would leave auto-start and the private-file hint off until the first command).
- The site folder is searched next to the binary first (unresolved, so Homebrew's stable
  `/opt/homebrew/share/nvim/site`, not the versioned Cellar path), then the usual prefixes.

### D47. Server step
- Choices: keep the current one, a hosted server, your own server, or "run one on this
  computer". Addresses must be https (http only for localhost). `/site.json` now also says
  `server` and `version`, so the address is validated live before any key is asked for.
- "Run one on this computer": if something already answers on 127.0.0.1:7773 it is used (on the
  owner's Mac that is the existing launchd service; setup never touches it). Otherwise, on
  confirm, a launchd agent `dev.codeshow.serve` / `systemd --user` unit `codeshow.service` runs
  `codeshow serve --listen 127.0.0.1:7773`, and the server's first-run key file is read and then
  deleted (the key file holds it from then on). Not run for real in phase 1 (it would start a
  second service on this Mac); `$CODESHOW_SERVICE_CMD` replaces launchctl/systemctl in tests.

### D48. What-to-share screen
Lists what the plugin would consider (git-tracked + untracked-not-ignored, or a walk outside
git) with the built-in reason next to anything that is never shared, greyed and not selectable.
Content checks (private keys, binaries) happen when sharing, not in this list, to keep it fast.
Space toggles a file or folder; "o" switches between "everything except what you untick" (new
files are shared) and "only what is ticked" (new files elsewhere are not). The selection is
saved as the smallest set of folder/file entries. Auto-start is asked right after adding a
project, default No. `$HOME`, anything above it and filesystem roots are refused on screen with
the reason (also through symlinks).

### D49. Files you did not choose stay private, names included
- Not chosen (by `only`/`exclude`) → not uploaded and **not listed** in the manifest's
  informational `excluded` list either (secret-rule exclusions inside the chosen scope are still
  listed, as before). Saving such a file sends nothing.
- In such a file, or outside the project, the cursor update is `{"private": true}` and nothing
  else; the server keeps only that flag (it also turns a cursor naming an excluded path into
  it). The viewer's status bar shows "Following · private file" with "The streamer is in a file
  that isn't shared".
- Neovim shows one line, once per buffer per session, not stored in :messages, cut to fit, so it
  never blocks: "codeshow: not shared — :Codeshow share to share it" (or the secret rule's
  reason, or "outside the shared project"). A new, unsaved file in the project gets no hint.
- gitignored files cannot be shared with `:Codeshow share` (refused with the reason): ignored
  files are where local secrets and build output live, and "always wins" must mean always.

### D50. `:Codeshow share` / `unshare`
They run `codeshow config share|unshare --json <path>`, which checks the never-shared rules,
updates the project's entry (adding the project only if something actually changes) and saves;
the plugin then rescans with the new rules and uploads (or deletes from the live manifest) at
once. Unsharing cannot recall what viewers already opened; the message says so. Without the
program, share/unshare work for the current session only and say so.

### D51. Statusline, setup from Neovim, first start
- `require("codeshow").statusline()`: `● live`, `◌ queued N`, `◌ offline`/`throttled`, `○ off`,
  `✗ key rejected`/`error` (the SPEC's three plus the failure states).
- `:Codeshow setup` / `:Codeshow login` run the same program in a floating terminal with
  `CODESHOW_THEME` from 'background'; settings are reloaded when it exits.
- `:Codeshow start` with no server offers `codeshow setup`, with no key offers `codeshow login`
  (`vim.ui.select`), instead of an error.

### D52. Auto-start
Polls `codeshow capture --json` every 15 s (`capture_interval`), only while some project has
`auto_start = true`, Neovim is in it and not sharing yet (or sharing because of auto-start).
Starts on an Active finding. Stops after two quiet polls in a row (the stream ended); never on a
single blip. A manual `:Codeshow stop` while capture continues is respected: no restart until the
capture has ended. A manual `:Codeshow start` is never stopped automatically. At startup the
settings are read asynchronously, so Neovim does not wait for the program.

### D53. `DELETE /api/v1/sessions/{id}` (push scope, own sessions only)
For setup's "Try it" (push one file, read it back through the viewer API, delete the session).
The dashboard already had the same action.

### D54. Viewer bundle
`viewer/extension/extension.js` changed (private-file status). `viewer/dist` holds a byte-identical
copy of that file (checked before copying), so it was refreshed by copying rather than a full
code-oss rebuild. The owner's deployed binary (embedded viewer) is untouched.

### D55. Test seams (environment variables)
`CODESHOW_CAPTURE_FAKE`, `CODESHOW_CLIPBOARD_READ`/`_CLEAR`, `CODESHOW_BROWSER`,
`CODESHOW_SERVICE_CMD`, `CODESHOW_PLUGIN_SITE`, `CODESHOW_USER_CONFIG`. They let tests run with a
scratch HOME and never touch the real clipboard, browser, launchd/systemd or Neovim config.
Whoever controls a user's environment already controls that user, so they add no exposure.

## Onboarding phase 2: packaging and the full verification (2026-12-14)

Built: the .deb/.rpm (nfpm), the Homebrew formula, the Copr spec, `scripts/package.sh`,
`scripts/apt-repo.sh`, docs/PACKAGING.md, `codeshow setup --check`, the README quick start, and
two test drivers (`test/packaging/`, `test/e2e/onboarding/`). Glamour removed. Nothing was
published.

### D56. No glamour (SPEC CHANGE 2026-12-14 12:20)
The SPEC's CHANGE section dropped glamour/Glow. Phase 1 had used it for the welcome and summary
screens; they are now plain text styled with Lip Gloss (`setup.Prose`: a title line, bullets,
**bold** and `code` spans, wrapped to the width). glamour, its styles and its dependencies
(goldmark, chroma, …) are gone from go.mod/go.sum. The no-terminal-queries rule (D44) and its pty
test stay; the glamour-specific test became a test that `Prose` leaves no markup behind.

### D57. Linux: the plugin in /usr/share/nvim/site, verified
Neovim's default 'packpath' includes `$XDG_DATA_DIRS/nvim/site`, and an unset `$XDG_DATA_DIRS`
means `/usr/local/share:/usr/share`. Verified, not assumed: in clean Debian trixie (Neovim
0.10.4) and Fedora (Neovim 0.13.0) containers, arm64 and amd64 (emulated), a new user with no
Neovim config at all and `XDG_DATA_DIRS` unset gets `:Codeshow`, `:help codeshow` (doc/tags is
generated at package time) and `:checkhealth codeshow` straight after `apt install`/`dnf
install`. The .rpm owns `pack/codeshow` and `pack/codeshow/start` explicitly; without that,
removing it left the two empty folders behind (found by the removal check).

### D58. Installing never touches $HOME; `codeshow setup` does the Neovim part
The owner asked that "the brew command adds to the lua script". Package managers forbid it:
.deb/.rpm scriptlets run as root (whose $HOME is not the user's, and there may be several
users), and Homebrew builds in a sandbox and must not write outside its prefix. So the install
only prints the next step (apt/dnf post-install message, Homebrew `caveats`: "run `codeshow
setup`"), and the first screen of `codeshow setup` adds the one guarded line (D46). On Linux it
finds that Neovim already loads the plugin (D57) and adds nothing.

### D59. Packages carry prebuilt static binaries
- nfpm (pinned v2.49.2, run with `go run` if not installed) rather than goreleaser: one small
  YAML for both formats, no release-pipeline assumptions. `scripts/package.sh` substitutes the
  version, arch and paths itself because nfpm does not expand variables in `contents`.
- The Homebrew formula downloads per-OS/arch tarballs instead of building from source: viewer/dist
  (the code-oss build) is not in git and takes long to build, and a binary formula needs no Go
  toolchain. It has no `depends_on "neovim"`: streamers may have Neovim from elsewhere (bob,
  AppImage, source), and a hard dependency would pull a second one.
- Versions: the tag, else `0.1.0-dev.<commit>`; `-` becomes `~` in .deb/.rpm so pre-releases sort
  before the release.

### D60. Publishing: tap, signed static apt repository, Copr from a repackaging spec
- Tap: `lcommit/homebrew-codeshow`, so `brew install lcommit/codeshow/codeshow`.
- apt: a Launchpad PPA would have to build from source without network, so instead
  `scripts/apt-repo.sh` writes a signed static repository (apt-ftparchive, `InRelease` +
  `Release.gpg`, `signed-by` keyring) for GitHub Pages or any static host.
- Copr builds only from source RPMs, so `packaging/rpm/codeshow.spec.in` repackages the release
  tarballs (both arches in one SRPM, `ExclusiveArch: x86_64 aarch64`); no network or Go in the
  Copr build.
- All three verified locally with throwaway keys (test/packaging/repos-test.sh): apt installs from
  the signed repo and refuses a tampered `InRelease`; the spec builds an SRPM and an RPM that
  installs and is loaded by Neovim. The owner's steps are in docs/PACKAGING.md; nothing was
  created or published.

### D61. `codeshow setup --check`
Prints the Neovim step's probe (Neovim, init file, plugin manager, packaged plugin, setup line,
loaded or not) without asking or changing anything; exit 1 if Neovim does not load codeshow.
For users ("is it hooked up?"), the docs and the package tests.

### D62. Paths on screen use ~, and the browser fallback address is short
The pty frames showed two real problems:
- Long paths were cut at the terminal edge ("…/hom"). Setup now shows `$HOME` as `~` (also: a
  streamer's account name is not on screen) and wraps long messages. Display only; files are
  still written with absolute paths, and the init.lua line shown is exactly the line added.
- The "if no browser opened, open this address yourself" URL (state, challenge, name, port) was
  longer than a line, so it was cut and could not be copied. The loopback listener now also
  serves `http://127.0.0.1:<port>/go/<random>`, a redirect to the full authorize URL; that is
  what is shown. It answers only for exactly that host (no DNS-rebinding names) and the path is
  unguessable; it reveals nothing the full URL on screen did not already show.
- The summary says which folders are shared ("only src") instead of "only 1 folder(s)/file(s)".

### D63. The end-to-end onboarding driver is its own Go module
`test/e2e/onboarding` drives the installed program (`-bin`) through `codeshow setup` in a pty and
dumps every screen through a terminal emulator (charmbracelet/x/vt) to
docs/screens/onboarding-*.txt. Being a separate module keeps the emulator out of codeshow's
dependencies. A recording reverse proxy in front of the scratch server sees every request the
plugin makes, which is how "the server never sees the private file's name or content" is proved
rather than inferred from the server's state. Hosted mode uses a fake GitHub and Playwright as
the "browser" (`$CODESHOW_BROWSER`).


### D64. Review fixes (independent review of the onboarding branch)
- **Sub-folder starts kept the project's choices out (a leak).** `:Codeshow start <dir>` with
  `<dir>` inside a configured project used no rules at all, so files the streamer had left out
  were uploaded. The plugin now builds the rules for the folder it shares
  (`config.rules_for`): the containing project's rules with the sub-folder as a prefix, plus the
  rules of any project configured inside it (the deepest one decides, as in `codeshow config
  share`). Regression test in `test/plugin/onboarding.lua` (2b); it fails on the old code.
- **Pasted keys are cleared from the clipboard** when the clipboard still holds exactly the key,
  so a stray paste later on stream cannot show it.
- **Clipboard tools have a 3 s timeout** (they run on the TUI's update loop).
- **init.lua edit:** the temporary file is created next to the real (symlink-resolved) file, so
  a dotfiles repo on another filesystem works; a UTF-8 BOM stays first.
- **lazy.nvim snippet** is `{ dir = …, lazy = false }`, and the plugin arms auto-start even when
  loaded after VimEnter.
- **No git, no share:** `codeshow config share` refuses when git is missing in a folder with
  `.git`/`.gitignore`.
- **More recorders:** Twitch Studio (active); Kap and CleanShot X (warn only, they idle in the
  menu bar).

## Phase 5 — the lite viewer replaces VS Code (2026-12-14)

The owner asked for "a lightweight mobile version … a file explorer with the files on the side …
a list of tabs showing the code; a simple dockview might work", then, the same day: "Remove the
full VS Code build then; we don't need it." D1–D10, D18's VS Code details, D35's status-bar item
and D39's webview notes describe the removed viewer and are kept only as history.

### D65. One viewer, in `viewer/`; the code-oss build is gone
- Built directly in `viewer/` (no `viewer-lite/` then rename): the Go package `viewer` and its
  `embedviewer` tag keep their names and meaning, so nothing outside the folder had to learn a new
  path. Deleted: the code-oss build script, product overrides, extension allow-list, build patch,
  the `codeshow:` extension, its tests and the VS Code e2e tests.
- No `/code/` route and no switch buttons (the CHANGE overrides the Routing section). Old links
  (`/#live=…`, `/#s=…`) open the new viewer.
- `~/.cache/codeshow-build/` (the code-oss checkout) and the main checkout's `viewer/dist` were
  left alone: the other build still uses them.

### D66. Stack: TypeScript + esbuild, dockview-core, CodeMirror 6, no framework
- **Dependencies:** dockview-core 8.11 (MIT), CodeMirror 6 and Lezer (MIT), pinned by
  `package-lock.json`. `build.mjs` refuses to bundle anything not MIT/BSD/ISC/Apache-2.0 and
  writes every licence into `LICENSES.txt` in the bundle.
- **Files:** content-hashed names (`app-<hash>.js`, `chunks/…`), so a cached old file can never
  mix with a new `index.html`. The server caches them `immutable`; `index.html` stays `no-cache`.
- **Node runs the TypeScript unit tests directly** (type stripping, Node ≥ 22.18), so there is no
  test bundler. Source therefore uses only erasable TypeScript syntax (`erasableSyntaxOnly`).
- **`viewer/dist` stays git-ignored** (like before, D9): `viewer/build.sh` (npm ci + esbuild,
  a few seconds) regenerates it, the Dockerfile has a Node stage that builds it, and
  `scripts/build-release.sh` builds it when Node is present. Committing build output would let it
  drift from the source.

### D67. Size: 400 KB gzipped in total, 117 KB for a phone's first load
Measured by `build.mjs` (gzip -9) on the final build: 48 files, 1371 KB raw, **400.5 KB gzipped**
in total. The first load on a phone is **117 KB** gzipped (app + CodeMirror core + CSS); a
desktop adds dockview (≈ 95 KB gz) and its stylesheet (≈ 10 KB gz). Language packs load on first
use. Choices that got there:
- **dockview is a separate chunk**, imported only when the desktop layout is chosen (phones never
  load it); its stylesheet's `media` is the same query as the layout switch (D73, D76).
- **C, C++, Objective-C, Java, Rust and SQL use CodeMirror's small legacy (stream) modes.** The
  Lezer grammars for C++/Java/Rust/SQL were 50–100 KB each (≈ 80 KB gz together) and pushed the
  total to 485 KB. JavaScript/TypeScript, Python, Go, JSON, Markdown, HTML, CSS, YAML and XML keep
  their Lezer grammars. About 40 more languages map to legacy modes (`src/langs.ts`).
- `modulepreload` for the chunks the entry imports, and the desktop chunk is requested while
  the manifest loads.
- The server now **gzips** viewer text files (compressed once, kept in memory; Go's file server
  does not compress). Before that, the first load would have been ~1 MB on the wire.

### D68. dockview's stylesheet is taken from its UMD build
dockview-core's ESM build ships no CSS, and its UMD build injects the stylesheet with a `<style>`
tag at import time. `build.mjs` extracts that string into `dockview-<hash>.css` (and fails
loudly if a future dockview changes the pattern). Layout: one default (explorer 300 px left,
editors right), splits and drags allowed, floating groups and popouts off, nothing persisted
("no persistence beyond the session" allowed localStorage; skipped as unnecessary).

### D69. CSP: strict scripts, inline styles allowed
`default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self';
img-src 'self' data:; font-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'none'`
- **Sent twice:** as a header by the server, and in a `<meta>` tag in `index.html`, so GitHub
  Pages copies are covered too. `TestViewerMetaCSPMatchesHeader` keeps the two identical.
- **`'unsafe-inline'` for styles only:** CodeMirror injects its base theme at run time (style-mod).
  Chromium, Firefox and WebKit all blocked it under `style-src 'self'` and the editor's layout
  broke; a nonce is impossible on a static page.
- **The risk is small:** the viewer never builds HTML from data. Titles, paths and contents go
  through `textContent`/CodeMirror; `el()` in `src/dom.ts` has no HTML path. The e2e test
  checks that hostile titles and file names render as text. Scripts stay `'self'`-only, and
  `connect-src 'self'` keeps every fetch on the origin.
- **No `frame-ancestors`:** like the old viewer, it may be framed (an overlay page or a blog
  embedding a snapshot). It is read-only, and its only link is Report, so clickjacking gains
  nothing.

### D70. Behaviour kept from the old viewer (same API, fragments, verification)
- **Same read API:** `live.json` long-poll (`after`/`wait=25`, backoff 1 s → 10 s, 404/451 on
  `live.json` fatal, a 404 on a pruned manifest not), `site.json`, and manifests and blobs
  under `snapshots/`. Same fragments: `#live=`, `#s=`.
- **Verification:** every manifest is sha256-checked against the link or `live.json` before
  anything is parsed, entries are validated as before, and every blob is checked before its
  tab renders.
  - A blob mismatch empties the tab and shows "Verification failed".
  - A live manifest mismatch keeps the last verified version on screen, with a red banner and
    badge.
  - A first-load mismatch shows an error page.
- **End → frozen:** the app verifies the final snapshot, switches the URL with
  `history.replaceState` (a hashchange from the user reloads, ours doesn't) and keeps the
  open tabs. A late visitor to an ended live link is redirected to `#s=<final>`.
- **Sub-paths:** every URL is derived from the page's folder; there are no absolute paths.
- **No other origins:** no fonts, CDNs or analytics. The e2e run records every request in every
  browser.

### D71. Tabs, preview tabs, Follow/Browse (src/tabs.ts, unit-tested)
- **Preview tab (VS Code style):** following opens the streamer's file there. The next jump to
  another file replaces it in place, keeping its position. If the file is already open, the
  jump just focuses it.
- **Pinning:** double-click the tab or tap its pin button.
- **User opens are pinned:** files the viewer opens from the explorer are regular tabs.
  Opening the streamer's own file while following pins it and keeps following.
- **Switching to Browsing happens when the viewer:**
  - opens a file;
  - switches to a tab other than the streamer's file;
  - closes the followed tab. Otherwise the next jump would reopen it at once, which felt like
    a fight.
  One tap on the button resumes Following and jumps.
- **Scrolling** does not switch to Browsing (same as the old viewer). Superseded by D195: it now does.
- **Reveal:** the streamer's top line goes at the top of the view. If their cursor would fall
  below a shorter viewport, the cursor is centred instead.

### D72. "The streamer is in a file that isn't shared"
- **What the viewer accepts:** `cursor.private === true` (what the onboarding branch is expected
  to send), or a cursor object with no `file`.
- **The current server sends neither:** it omits the cursor for an excluded file. So until
  the server sends a marker, the viewer simply shows nothing.
- **Tested** by rewriting `live.json` in the browser.
- **No server change here,** to avoid conflicting with the onboarding branch.

### D73. Phone layout details
- **Breakpoint:** ≥ 768 px wide and ≥ 500 px tall gets the desktop layout (`matchMedia`; the
  height condition was added in review, D76). The layout switches live on rotation or resize, keeping
  tabs and scroll positions (panes are re-parented, not rebuilt). An iPad (810 px portrait) gets
  the desktop layout.
- **Sizes and gestures:** touch targets are ≥ 44 px, inputs use 16 px text (no iOS focus zoom),
  and pinch zoom is not disabled. The drawer and tab strip scroll with momentum and
  `overscroll-behavior: contain`.
- **iOS Safari:** `100dvh` with a `100vh` fallback, `viewport-fit=cover` and `env(safe-area-inset-*)`
  padding.
- **Code:** 14 px on phones, soft wrap on by default, with a wrap toggle and a search button
  next to the tab strip.
- **Report / Terms** links are at the bottom of the drawer (in the header on desktop).

### D74. Large files
- **Rendering:** CodeMirror renders only the viewport, so a 20 000-line file shows about 90 DOM
  lines.
- **Measured (e2e):**
  - jumping to line 15 000: 50–70 ms;
  - scrolling 2 000 px per frame: 17–22 ms per frame, in every browser.
- **Updates:** the viewer replaces only the changed span (`src/diff.ts`), so the viewer's scroll
  position survives a save.

### D75. Tests
- **Unit (`viewer/test/unit`, 37 tests):**
  - tree building and filtering;
  - manifest and blob verification, including tampering, re-serialisation and HTTP errors;
  - tab model, preview tabs and Follow/Browse;
  - the live session: long-poll, backoff, fatal and non-fatal errors, end;
  - the diff helper and the language map.
- **Browser (`viewer/test/e2e.mjs`):** a scratch `codeshow serve` built with `-tags embedviewer`
  (this also tests the embedding), behind a `/codeshow/` proxy that can tamper with a blob.
  - Runs on desktop Chromium, Firefox and WebKit; iPhone 13 and iPhone SE (WebKit); Pixel 7
    (Chromium); and an iPad (WebKit).
  - Plus checks at the server root, the private-file cursor, and first-load timing (local and
    DevTools "Fast 3G").
- **Neovim suite:** `test/e2e/full.mjs` now drives the new viewer's DOM. It finds Playwright
  through `$PLAYWRIGHT_DIR`, then `~/.cache/codeshow-lite/playwright`, then
  `~/.cache/codeshow-build/playwright`, because the last one goes away with the code-oss
  checkout.

### D76. Review fixes (independent review of the branch)
- **Phones in landscape got the desktop layout.** An iPhone 13 on its side is 844 × 390 px, so the
  768 px breakpoint gave it dockview with 20–28 px targets. The desktop layout now also needs
  ≥ 500 px of height; `build.mjs` checks that the dockview stylesheet's `media` equals `DESKTOP`
  in `src/main.ts`. In the phone layout the code panes also respect the left/right safe areas
  (the notch in landscape). E2e: an `iphone-13-landscape` project, and a resize/rotate check.
- **Touch screens in the desktop layout (iPad):** `@media (pointer: coarse)` raises header buttons
  to 40 px, tree rows to 36 px and tab buttons to 28 px, and keeps tab close buttons visible.
- **End → frozen gave up after one failed fetch.** If the final manifest could not be fetched at
  that moment (network blip, server restart), the page stayed on "Ended" with an error until
  reloaded. `LiveSession.loadFrozen` now retries network and server errors with the same 1 s →
  10 s backoff and a "Retrying…" banner; a hash mismatch, 404 or 451 still stops at once.
  A non-hash failure no longer shows the "Verification error" badge.
- **An ended `live.json` without `final`** (the server never sends one) now stops the viewer with a
  message instead of re-polling an ended session in a tight loop.
- **Binary files:** a verified blob with a NUL byte in its first 8 KB is not rendered ("This
  looks like a binary file"). The server already refuses binary blobs, so this is defence in
  depth for odd data and static exports.
- **A stale pending reveal** (a follow jump that arrived while a pane was loading) is dropped when
  the pane switches to another file.
- **Tests added:** unit (ended without final, frozen retry and its stop conditions, binary
  detection); e2e (phone landscape, resize/rotate, a tampered live update of an open file then
  recovery, frozen switch with the final manifest failing twice).

## Throwaway sessions (2026-12-14)

The owner: "How about for a streamer that might just want throwaway sessions; for the duration
of their stream", then "yes add throwaway sessions to the server". Accepted design: live during
the stream, deleted the moment it ends (no frozen snapshot, nothing kept); on a server someone
runs, with no sign-up; tight limits against abuse; one setup question ("Keep a snapshot after the
stream?") and `:Codeshow start --throwaway`. Built unattended; the choices below were made
without anyone to ask. The wire contract is in docs/PROTOCOL.md ("Throwaway sessions").

### D77. Two kinds, one flag
- A session row has `throwaway` (schema 4). **Keyed** throwaway sessions belong to a normal
  account (`POST /api/v1/sessions {"throwaway":true}`; every server, both modes). **Anonymous**
  ones are created without a key by `POST /api/v1/throwaway`, only when the operator sets
  `[throwaway] anonymous = true` (default false in both modes).
- `/site.json` says `"throwaway":"anonymous"` or `"keyed"`, so the plugin and `codeshow setup`
  know what to offer before any key exists. It stays a generic API (title in, id + link + token
  out), so a future Discord Activity relay can use it unchanged.

### D78. An anonymous session is its own anonymous account
- Each anonymous session gets an account with role `anon` (name "anonymous", no identity, cannot
  sign in). Every per-account rule then applies with no new code paths: blob ownership, the
  missing-blob answer, the "did you upload this blob" manifest check, session isolation, the
  storage counter. Alternative rejected: one shared "anonymous" account, which would have let
  anonymous sessions see and reference each other's uploads.
- Anonymous accounts are excluded from `ListAccounts` (admin users list and page),
  `CountAccountsSince` (they do not eat the hosted signup cap) and `FindAccount`.

### D79. The push token: session-scoped, not a key
- `cs_tmp_` + 256 random bits (base32), returned once, stored as sha256 in its own table
  (`anon_tokens`, cascading with the session and the account), constant-time compared. Kept out
  of `keys` so it can never appear in key lists, be revoked/rotated as a key, or carry a key scope.
- The auth layer turns it into a synthetic key whose only scope is `throwaway` and which names
  its one session. Seven endpoints accept that scope (blobs/missing, blobs, manifest PUT/PATCH,
  cursor, end, DELETE); `ownSession` returns 404 for any other session id; every other endpoint
  answers 403 "a throwaway token can only push to its own session". Once the session is gone the
  token answers 401 "this throwaway session has ended" (which is also what an unknown cs_tmp_
  token gets: only a token holder can ask, so this reveals nothing).
- Its rate limit is per session (`push_rate`, burst 10×), separate from the key limiter.

### D80. Deletion: reference counting through blob ownership, immediately
- Chosen over a separate per-session blob area: blob files stay content-addressed and shared;
  `account_blobs` (account → blob) is the reference count. A file is removed once no account owns
  it. A permanent snapshot's account keeps owning its blobs, so a shared blob survives; a blob only
  the throwaway session used loses its last owner and goes.
- Ending deletes in one transaction: anonymous → the account (cascading to session, manifests,
  manifest blob lists, token, ownership); keyed → the session (cascade) plus the account's
  ownership of each blob the session's manifests used that no other manifest of that account
  uses. Then the orphan-file pass (the GC's second half, under the same lock as uploads) runs
  right away instead of at the next 10-minute GC.
- Known edge (keyed only): if another live session of the *same* account uploaded the same blob
  and has not yet sent its manifest, that ownership is dropped too; its manifest then gets the
  usual 409 "missing blobs" and the plugin re-uploads. Correctness is kept; one extra upload.
- An upload racing the deletion can store a file after the pass; it is unowned and goes with
  the reaper's next prune (`TestThrowawayPushRacesDelete`).
- **Nothing in the database files either:** the store now opens SQLite with `secure_delete`, and
  a deletion checkpoints and truncates the WAL. The deletion test byte-searches every file of the
  data directory for the content, paths, title and id afterwards.
- The hashed client address stays (`anon_creations`, `session_id` set to NULL) for the rest of the
  hour the per-address limit needs, then the reaper drops it.

### D81. Never frozen, never kept for review
- `store.EndSession` refuses a throwaway session (`ErrThrowaway`); `POST …/end` deletes it and
  answers `{deleted, throwaway:true}`; the old idle-ender (`idle_end`) skips throwaway sessions;
  `Server.EndSession` (dashboard End) deletes; `codeshow publish` refuses a throwaway manifest
  (it could only ever be a live one, which already fails "not frozen").
- **A takedown deletes a throwaway session** instead of keeping it hidden for review (normal
  sessions keep the 451 + review behaviour). "Nothing kept" wins; the report text stays. The
  link then answers 404, not 451, so takedown and natural end look the same to viewers.

### D82. Lifetime and the reaper
- Idle = no push for `idle_timeout` (30 min; any accepted push, cursor moves included, updates
  `updated`). Maximum = `max_duration` (12 h) after `started`, however busy. Both apply to keyed
  and anonymous sessions.
- The reaper reads only the database, runs once at start (sessions that expired while the server
  was down go at once) and then every quarter of the shorter lifetime, between 1 s and 30 s. It
  also prunes old address hashes and anonymous blob ownership no manifest uses after 5 minutes
  (or the idle timeout if shorter), so superseded versions of saved files do not fill the cap.
- Tested with a moved clock across a real store/server restart and with the real background
  goroutine and a 1 s idle timeout (`TestThrowawayReaper`).

### D83. What viewers see
- While live, `live.json` has `throwaway: true` (the viewer's badge). Manifests and blobs of a
  throwaway session are served `Cache-Control: no-store` with no ETag (not `immutable`), so no
  browser or proxy cache outlives the stream.
- At deletion the hub keeps a short-lived tombstone that only viewers **already waiting** (long
  poll, SSE) receive: `{version, session, seq, ended:true, throwaway:true}`, nothing else. Any new
  request goes to the database and gets the same 404 body as an id that never existed
  (`TestThrowawayViewerEnd` compares status, body and content type). No oracle.

### D84. Anonymous limits and addresses
- Defaults: 1 live and 3 new anonymous sessions per client address per hour; 2000 files, 20 MiB
  per project, 256 KiB per file; 5 requests/s per session (burst 50); 100 waiting viewers per
  session; 20 live anonymous sessions and 500 MiB of anonymous blobs per server. Per-session
  storage is 4× the project size (room for superseded versions until they are pruned).
- Per-address limit → 429 + `Retry-After`; server-wide cap → 503 at creation ("no room for more
  throwaway sessions right now") and 413 for uploads past the byte cap. Creation checks and
  inserts under one mutex, so concurrent requests cannot overshoot.
- Addresses come from `ClientIP` (X-Forwarded-For only from `trusted_proxies`) and are stored only
  as HMAC-SHA256 with a random per-server secret in the database's meta table, so a stolen
  database alone does not let someone enumerate IPv4 space against them.
- Limits live in the database (they survive a restart), except the push-rate and viewer counts,
  which are in memory like every other rate limit (SECURITY "Limits live in one process").

### D85. A report path on single-user servers
- A single-user server that enables anonymous sessions takes strangers' content, so the viewer's
  Report link must work there too. With `public_url` set it mounts only `/abuse` and `/terms`
  from the web package (`ReportOnly`: no sign-in, dashboard or admin pages; the header shows no
  links). Reports are read with `codeshow admin reports` and handled with
  `codeshow admin throwaway end` / `takedown`. Without `public_url` the server logs a warning.
- Hosted admin page: a "Throwaway sessions" table (kind, owner, last push, size, "End and
  delete"). CLI: `codeshow admin throwaway list|end <id|link>`. The terms placeholder mentions
  anonymous throwaway sessions.

### D86. SQLite write transactions are IMMEDIATE (pre-existing bug)
- The deletion-race test found HTTP 500s ("database is locked") under concurrent pushes. It is
  not new: `main` gives 14–23 500s out of 100 concurrent manifest pushes to one session. Deferred
  transactions that read and then write cannot wait for the lock (SQLite returns SQLITE_BUSY at
  once instead of honouring `busy_timeout`). The store now opens with `_txlock=immediate`;
  `TestConcurrentManifestPushes` checks 0 failures.

### D87. Setup screens
- **"No key — throwaway sessions only"** is a second question after the server address is
  checked ("Stream with a key, or without one?"), shown only when `/site.json` says anonymous;
  "Use a key" stays the default. Choosing it skips the key and snapshot screens, writes the
  server and `keep_snapshot = false` (anonymous sessions are always throwaway, and a key added
  later then keeps the promise), never deletes an existing key file, and offers no "Try it" push
  (it would use up the per-address limit the stream needs).
- **"Keep a snapshot after the stream?"** is its own step between Key and What to share, saved as
  the global `keep_snapshot`. Each project's menu gets "Snapshot: use the global setting / keep
  / throwaway", saved as the project's `keep_snapshot` (written only when it overrides). The
  summary shows the choice, any overrides, and "No key — throwaway sessions only"; its
  `:Codeshow stop` line says what stop will do.
- `Probe` now tolerates non-string `/site.json` fields (before, one would have made a real
  server look like "not a codeshow server").

### D88. Viewer
- A dashed "Throwaway" badge next to LIVE ("Throwaway · disappears when the stream ends" on wide
  desktops; the note stays as tooltip and screen-reader text on phones).
- **Any `live.json` 404 shows the ended page**, for normal sessions too (a deleted keyed session
  looks the same), because a dead link must look exactly like a never-existing one. The page:
  "This stream's code session has ended" / "Its code is no longer available here.", neutral
  style, fixed title, no "deleted"/"throwaway"/"not found" wording. The app is torn down first
  (layout, editors, tree, tabs, cache), so no file name or code stays in the DOM, and a resize
  cannot bring the layout back (that also fixes an older bug where a resize after an error page
  restored the layout). 451, `#s=` 404 and malformed links keep their pages.
- An ended live.json without `final` and without `throwaway` keeps the D76 error.
- Size: 401.5 KB gzipped in total (was 400.9), 118.3 KB first load on a phone (was 117.7).

### D89. Plugin
- `:Codeshow start --throwaway`; `keep_snapshot` from `setup()` opts, else the project's, else
  the global config.toml value (default true).
- No key + anonymous server: `:Codeshow start` asks (vim.ui.select) "Start a throwaway session
  (deleted when you stop)?"; No falls back to the old "open codeshow login" offer.
  `--throwaway` with no key starts one without asking (asked for explicitly).
- **The token never touches disk:** it lives in a local of `http.lua` (not in the session state)
  and reaches curl through curl's own environment (`--variable %CODESHOW_PUSH_TOKEN` +
  `--expand-header`, curl ≥ 8.3), else through an inherited pipe on fd 3 (`-H @/dev/fd/3`);
  with neither, anonymous sessions are refused. argv holds only the variable name. Keyed keys
  keep the per-request 0600 header file (D38).
- Stop sends DELETE ("session deleted"); quitting Neovim sends a blocking DELETE (≤ 3.5 s).
  Starting again while a throwaway session is live deletes the old one first (the per-address
  limit would refuse the new one).
- If the server ended it (keyed 404/409, anonymous 401), the plugin stops sending, says the
  throwaway session ended on the server (idle, maximum length or operator) and offers "Start a
  new throwaway session" / "Not now". It never starts one silently; normal sessions keep the old
  silent restart on 404. A refused creation (404/429/503) is an error with the server's message,
  not a retry loop.
- Status/statusline: "● live (throwaway)", "✗ throwaway ended"; `:Codeshow status` shows "key:
  none (anonymous throwaway session)". `:checkhealth` reports keep_snapshot and whether the
  server allows anonymous sessions, never a token.
- Known edge: if the creation request reaches the server but its answer is lost, a retry may
  leave an orphaned anonymous session; with `concurrent_per_ip = 1` the retry then gets 429 until
  the orphan idles out (30 min).

### D90. Found on the way (pre-existing, fixed)
- **The onboarding e2e driver leaked its scratch `codeshow serve`** on every run: it ends with
  `os.Exit`, which skips the deferred `Kill`. A dozen such servers from earlier runs were still
  running. The driver now kills its children before exiting.
- **Concurrent manifest pushes got HTTP 500** (D86).
- **A resize after a viewer error page could bring the layout back over it** (D88).
- Seen once under load, not reproduced: `viewer/test/e2e.mjs` "soft wrap is on by default and
  toggles" on iphone-13-landscape failed in the full run while other suites ran at the same time;
  it passed alone (40/40) and in the agent's and the final full runs.

### D91. Shared manifest rows are handed over, never deleted under another session (review)
Byte-identical manifests (same title, same start second, same files) of two sessions share one
`manifests` row, owned by whichever session pushed first. Before this fix, deleting a throwaway
session that owned such a row also deleted it under the other session (whose live view and blobs
then answered 404). The old live-manifest pruning had the same hole for two permanent sessions
(pre-existing). Now a row that another session currently shows (`manifest` or `final`) is handed
to that session (a permanent one first) before it is deleted or pruned. A permanent session that
pushes a manifest a throwaway session already owns takes the row over. The adopting account is
also made to own the manifest's blobs again, because a GC may have dropped that ownership while
the row named the other account. Tests: `TestReviewSharedManifest*`.

### D92. Keyed throwaway deletion covers superseded versions (review)
Deleting a keyed throwaway session used to drop the owner's blob ownership only for blobs in the
session's *current* manifests. Live manifests are pruned to the newest three as the stream goes,
so older versions of saved files stayed on disk until the hourly GC.
- A new table, `throwaway_blobs` (schema 5), records every blob a throwaway session ever showed. The delete uses it.
- Blobs that never reached a manifest (a push racing the stop, an upload cut off) are swept by the reaper. For about six minutes after the delete it drops the account's unreferenced ownership older than 5 minutes, the same grace as the dashboard GC, which protects another live session's upload in flight.
- That sweep list is in memory. After a restart, or after a delete through `codeshow admin throwaway end` in another process, the hourly GC catches such blobs instead.
- Anonymous sessions were already complete, because their account and everything it owns is deleted.

### D93. Per-address limits count an IPv6 /64 as one address (review)
Anyone with an IPv6 /64 has 2^64 addresses, so counting each address separately made
`concurrent_per_ip` and `sessions_per_ip_per_hour` meaningless over IPv6. Public IPv6 addresses
now count by /64. Private ones are still counted one by one, so tailnet nodes are not lumped
together: ULA, including Tailscale's fd7a:115c:a1e0::/48, plus loopback and link-local. IPv4 is
unchanged.

### D94. The reaper re-checks expiry inside the delete (review)
The reaper first lists the expired sessions, then deletes them. A push that landed between the
two still saw its session deleted. The delete now re-reads the session inside its own
transaction. Write transactions are IMMEDIATE (D86), so no push can slip in. If the session is no
longer idle and not over its maximum length, the delete is skipped. The reaper also drops the
server's parsed-manifest cache when it deletes a session, because that cache lists file names.

## Discord Activity, relay on the Mac first (2026-12-14)

The owner: "What about on Discord … a Discord plugin for a Discord channel?", "I don't think
Discord needs to be permanent storage; expiring is fine … some configs are just going to be
Discord web app activity to the nvim config and that way streamers can try directly on their
Discord channel, no additional setup necessary." Relay: "run on Mac first, then Cloudflare
Worker". Built unattended from SPEC-discord.md; every choice below was made without anyone to
ask. Numbers start at D120 (the landing build uses the D90s).

### D120. What the current Discord docs say (researched 2026-12-14)
Sources: the docs repository behind docs.discord.com (`discord/discord-api-docs`, read at its
2026-12-14 head), the `discord/embedded-app-sdk` source (main = 2.5.0) and the npm registry.
- **SDK:** `@discord/embedded-app-sdk` 2.5.0 (2026-05-05) is the latest stable, MIT ("Copyright
  (c) 2024 Discord Inc."); 3.0.0-beta.4 exists and is not used. Pinned to 2.5.0.
- **Where an Activity runs:** an iframe at `https://<application_id>.discordsays.com`. The HTML
  comes from the `/` URL mapping; each mapping is PREFIX → TARGET (no protocol, a directory, the
  longer prefix first). Discord appends `frame_id`, `instance_id`, `platform` (required by the SDK;
  it throws without them) and optionally `guild_id`, `channel_id`, `location_id`, `custom_id`,
  `referrer_id`, `mobile_app_version`. Instance ids look like `i-<launch_id>-gc-<guild>-<channel>`.
- **`/.proxy/` is no longer required** (changelog 2025-07-30, "Remove .proxy/ from Activity Proxy
  Path"): the CSP allows `https://<app_id>.discordsays.com/*`; `/.proxy/x` and `/x` "work
  identically", and `/.proxy/` "will be maintained indefinitely". SDK 2.2+ `patchUrlMappings`
  generates URLs without it.
- **CSP:** requests may only go to the Activity's own discordsays origin (plus
  `discord.com/api/`, ptb/canary `/api/`, and `cdn.discordapp.com` / `media.discordapp.net`
  attachments, avatars and icons); anything else fails `blocked:csp`. WebSockets work through the
  proxy (Cloudflare Workers); WebRTC does not. **SSE/streaming through the proxy, request
  timeouts, and X-Forwarded-For are not documented** (UNCONFIRMED). The proxy exists "to hide the
  users' IP addresses", so the server never sees a viewer's address.
- **Cookies** need domain `<app_id>.discordsays.com` and `SameSite=None; Partitioned`. The proxy
  strips cache headers from `text/html` responses.
- **Proxy signatures (optional):** the proxy can add `X-Signature-Ed25519`,
  `X-Signature-Timestamp` and `X-Discord-Proxy-Payload` (base64 JSON with `created_at`,
  `expires_at` and "user context"), verifiable with the app's public key. The payload's full
  fields are not documented (UNCONFIRMED).
- **OAuth for Activities:** `commands.authorize({client_id, response_type:'code', state:'',
  prompt:'none', scope:['identify']})` → `{code}`; the server exchanges it at `POST
  https://discord.com/api/oauth2/token` (form-encoded `client_id`, `client_secret`,
  `grant_type=authorization_code`, `code`; **no `redirect_uri`** for Activities, though the
  portal must have at least one registered); `commands.authenticate({access_token})` → `{user,
  scopes, expires, application}`. `identify` is enough (authenticate and the participants
  command need no extra scope). Discord supports PKCE S256; redirects carry `iss`.
- **Server-side membership check:** `GET /api/applications/{app_id}/activity-instances/
  {instance_id}` with `Authorization: Bot <bot token>` → `{application_id, instance_id, launch_id,
  location:{id, kind, channel_id, guild_id?}, users:[user ids]}` or 404. The docs' advice: do not
  trust data from the client; get the user from `/users/@me` with their token and check it is in
  `users`.
- **postMessage protocol** (needed for a faithful fake parent frame): messages are `[opcode,
  payload]`, `HANDSHAKE=0, FRAME=1, CLOSE=2, HELLO=3`. The SDK sends `[0, {v:1, encoding:'json',
  client_id, frame_id, sdk_version?}]` to `window.parent` with `document.referrer || '*'` as
  target; the parent answers `[1, {cmd:'DISPATCH', evt:'READY', nonce:null, data:{v:1,
  config:{api_endpoint, environment, cdn_host?}, user?}}]`; commands are `[1, {cmd, args,
  nonce}]`, answered with the same `cmd` and `nonce` (`evt:'ERROR'` rejects). Incoming messages
  are accepted only from the Activity's own origin, `https://discord.com`, `discordapp.com`,
  ptb/canary (both domains), `https://staging.discord.co`, `https://pax.discord.com`,
  **`http://localhost:3333`** and `null`; others are dropped silently.
- **Portal:** Activities → Settings → Enable Activities (creates the "Launch" entry point
  command); supported platforms are per-platform checkboxes; Installation → User Install and
  Guild Install. People launch it from the App Launcher in a voice channel.
- **Loopback redirects with any port** are not documented for Discord OAuth; codeshow does not
  need them (D124).

### D121. Shape: the relay is the codeshow server in Discord mode
- `internal/discord` holds the relay: the Discord OAuth/API client, the Activity's API, binding,
  the CLI sign-in's Discord half, and the route allowlist. Its HTTP contract is
  docs/DISCORD-RELAY.md, written so a Cloudflare Worker (+ Durable Object per instance, R2 or KV
  for blobs) can implement the same API later; nothing in it depends on SQLite or on the Mac.
- Everything Discord lives under **one prefix, `/discord/`**: the Activity files, its API
  (`/discord/api/…`), the CLI sign-in (`/discord/signin`, `/discord/callback`, `/discord/token`),
  ingest for Discord-linked tokens (`/discord/api/v1/…`, the same endpoints as `/api/v1/…`) and
  the read API (`/discord/live/…`, `/discord/snapshots/…`). One prefix makes the public allowlist
  a prefix check, lets the portal's `/` mapping point at `<host>/discord`, and lets the plugin
  treat `<relay>/discord` as an ordinary server base.
- Config `[discord]`: `enabled`, `application_id`, `client_secret_file` and `bot_token_file`
  (0600 files; the server refuses group/other-readable ones), `session_ttl` (default and maximum
  24h), `token_ttl` (Discord-linked push tokens, default 720h), `public_only` (default true; see
  D127), and API URL overrides for tests. Discord mode needs `public_url` (the OAuth redirect is
  absolute).

### D122. Discord-linked push tokens (`cs_dsc_…`)
- A streamer's push credential for Discord mode is its own kind of token, in its own table
  (`discord_tokens`), not a `cs_live_` key: prefix `cs_dsc_`, scope `discord`, 30 days
  (`token_ttl`), stored as a SHA-256 hash, shown once (to the CLI, which writes it to
  `~/.config/codeshow/discord-token`, 0600), revocable by the streamer (`codeshow discord logout`,
  `:Codeshow discord signout`) and the operator (`codeshow admin discord revoke`).
- It works **only** on `/discord/api/v1/…` (the relay's ingest), and there only for Discord
  sessions (always throwaway, D130). The server's own `/api/v1/…` refuses it (its prefix is not a
  key's), and the relay's ingest refuses every other token (`cs_live_`, `cs_tmp_`, `cs_act_`), so a
  stolen Discord token can never create a lasting session, read anything, or reach the owner's
  API. Separate tables mean no code path that lists, scopes or checks keys has to know about it.
- The Discord user gets an account with role `discord`, keyed by the Discord user id (unique,
  from Discord, never from a client). It is not a user of the server: `admin users`, the web
  admin page and account lookups by name or id skip it (a Discord display name is chosen by a
  stranger and must not collide with an operator's account names), and it is forgotten (D130)
  once its tokens have expired or been revoked and it has no session left.

### D123. Activity tokens (`cs_act_…`)
- The Activity authenticates to the relay with a bearer token the relay issues after the code
  exchange: prefix `cs_act_`, hashed in `activity_tokens`, bound to (Discord user id, instance
  id), 1 hour (`activity_token_ttl`). It allows the Activity API and the read API for sessions
  bound to that instance, nothing else (no ingest).
- Bearer header, not a cookie: inside Discord a cookie would need `SameSite=None; Partitioned`
  on the discordsays domain (D120), and a header cannot be sent by another page. The page keeps
  the token in memory only (no storage API is used).
- `api/refresh` (membership checked again with Discord) issues a new token; the old one stays
  valid until its own expiry, so a long-poll that is in flight during a refresh does not fail and
  set off another refresh. When refresh fails, the Activity runs the SDK's authorize again.

### D124. `:Codeshow discord` sign-in: loopback + PKCE, the relay in the middle
- Discord does not document loopback redirect URIs with arbitrary ports (D120), so the
  registered redirect is the relay's own `<public_url>discord/callback`, and the relay hands the
  browser on to the CLI's loopback listener. The flow (`codeshow discord login`, which
  `:Codeshow discord` runs when it has no token):
  1. The CLI makes a state and a PKCE verifier/challenge, listens on `127.0.0.1:<port>`, and opens
     `<relay>/discord/signin?state&port&challenge&name` (no secret in that URL).
  2. The relay stores the request (10 min) under a fresh Discord `state`, binds it to this browser
     with an HttpOnly cookie (`__Secure-cs_discord_flow` over https, path `/discord/`, 10 min),
     and redirects to Discord's authorize page with scope `identify` and **its own** PKCE S256
     challenge.
  3. `/discord/callback` takes the flow once (whatever happens next) and only with the same
     browser cookie, exchanges the code with the client secret and its verifier, reads the user
     from `/users/@me`, drops Discord's token, and redirects to the CLI's loopback with a one-time
     codeshow code (5 min) and the CLI's state.
  4. The CLI posts code + its verifier to `/discord/token`; the code burns on any outcome; the
     relay checks the CLI's challenge and answers the `cs_dsc_` token once.
- The token never appears in a URL, a page, argv, a log or on screen. What is shown is its
  identifying prefix (`cs_dsc_` + 6 characters, about 30 of its 256 random bits), as for keys:
  by the CLI and in `codeshow admin discord tokens` (to revoke it); the plugin shows only the
  Discord name. The browser-cookie binding stops a sign-in link from being completed in
  someone else's browser; PKCE at both legs stops a stolen code from being used without the
  verifier.
- The plugin needs the codeshow program for sign-in (it already does for config.toml); writing
  OAuth and a loopback listener in Lua was not worth a second implementation.

### D125. Binding and membership: Discord is asked, clients are not trusted
- An Activity instance shows only sessions **bound** to it (`discord_bindings`, instance id →
  session, deleted with the session). Only the streamer's own Activity binds, and only their own
  live Discord sessions: `POST /discord/api/bind` takes at most a session id, which must be one of
  the caller's live sessions; the Discord user is the one the relay read from Discord at the
  token exchange; no user id from a client is read anywhere (unknown JSON fields are a 400).
- Membership comes from Discord: `GET /applications/{app}/activity-instances/{instance}` with the
  bot token, at the token exchange and refresh (answers cached 10 s) and **fresh** at every
  bind. Hence a bot token is required (`bot_token_file`): without it an instance id (whose format
  is known and partly guessable, D120) would be a bearer secret anyone could claim.
- The streamer's Activity binds their session on its own when they open it (the streamer must
  open the Activity in the voice channel, like any member); "Stop showing here" unbinds. Several
  streamers in one instance → a picker. A streamer in two instances may show the same session in
  both.

### D126. Discord sessions are not on the public web
- A Discord session answers 404 on `/live/…` and `/snapshots/…` (both listeners), exactly like
  an id that never existed, and on `/discord/live/…` unless the caller's Activity token is for an
  instance the session is bound to. There is no link to share and none is printed. This keeps
  Discord mode from being an open, anonymous web host: content reaches only people Discord says
  are in the voice channel's Activity.
- Manifests and blobs are gated by the session that owns the manifest row. Two sessions share a
  row only if their manifests are byte-identical (same title, start second and files, D91), so a
  public session can never expose a Discord one's content without already having it; the worst
  case (an identical public manifest adopted from a Discord session) only hides that manifest
  from the Activity.

### D127. The public listener in Discord mode: an allowlist, turned on only through the review
- `[discord] public_only = true` (default): the public listener serves **only** `/discord/…` and
  `GET /healthz`; everything else is a plain 404 (no viewer, no `/site.json`, no API, no web UI).
  `public_only = false` adds the general read-only viewer (every live session by its link), still
  without any ingest or admin route.
- Exposure stays where it was: `codeshow live` and its review (D19). In Discord mode its review says
  "Discord mode", lists the routes reachable from the internet, the app id, the URL mapping and
  OAuth redirect to register, the limits and lifetimes, and four checklist items; the preflight
  probes the target and refuses (as problems) unless `/discord/api/config` names the configured
  app, `public_url` equals the funnel URL, and keyed ingest, `/cli/token`, `/admin`, `/dashboard`,
  `/abuse` (and with `public_only` also `/site.json`, `/live/…`, `/index.html`) are 404.

### D128. The data path is plugin → relay; no Discord attachments
- The plugin pushes to `<relay>/discord/api/v1/…` (the same protocol as a server); the Activity
  reads from the relay through Discord's proxy. Discord attachments (uploading files into a text
  channel and reading them from `cdn.discordapp.com`, which the Activity CSP allows) were
  rejected: they need a bot in the guild with send permissions, land in a text channel's history
  where codeshow cannot guarantee deletion (people can save, forward and quote them; CDN links
  are signed but live for hours), are capped in size per file, are not incremental, and would
  move the code to Discord's storage, against "expiring is fine" and the throwaway guarantee.

### D129. Limits
- Per Discord user: 1 live session (`concurrent_per_user`), 6 new per hour
  (`sessions_per_user_per_hour`). Per client address: 20 new Discord sessions per hour
  (`sessions_per_ip_per_hour`; counted as anonymous ones are, an IPv6 /64 as one address).
  Server-wide: the `[throwaway]` caps (`max_sessions`, `max_total_bytes`) apply to anonymous and
  Discord sessions together, and sizes, push rate and idle timeout are the throwaway ones.
- The Activity API is limited per Discord user (`activity_rate`, 20/s, burst 10×), not per
  address: Discord's proxy hides viewers' addresses (D120), so per-address limits there would
  throttle everyone at once. Token exchanges are limited server-wide (10/s; each one calls
  Discord three times), CLI sign-ins per address (`signins_per_ip_per_hour`, 60), reports per
  Discord user (10 per hour).
- UNCONFIRMED: whether tailscale funnel passes the client address; if it does not, the per-address
  limits count every streamer as one address, and the per-user limits are what holds.

### D130. Lifetimes and deletion
- A Discord session is throwaway: deleted (D77–D94 machinery: blobs by ownership, a tombstone so
  open viewers see the ended page) when the streamer stops, after the throwaway idle timeout, or
  `session_ttl` after it started (default **and maximum** 24 h; a larger value is clamped). The
  expiry is stored on the session (`sessions.expires`) and enforced by the reaper.
- The reaper also prunes expired Activity tokens, sign-in flows and codes, creation records
  older than a day, and Discord accounts with no live token and no session. Nothing about a
  Discord user stays once nothing needs it.

### D131. The Activity is the lite viewer plus the SDK
- `viewer/src/discord.ts` mounts the same viewer as the web page (`boot.ts`: one `mountApp` for
  both), with a slim bar (streamer name, Switch, Stop showing here, Report). It is a second
  bundle in `viewer/dist/discord/` (its own `index.html` with the CSP, its own chunks); the relay
  serves only that folder at `/discord/`, and the web viewer refuses to serve it.
- Inside Discord (a `frame_id` query parameter) every request goes to `/.proxy/…` on the page's
  own origin: kept "indefinitely" by Discord (D120), and it works with a `/` mapping. Outside
  Discord the page says "Open this from Discord" and calls no API.
- No SSE: the viewer already long-polls (`live.json?after&wait`), and the instance state is
  long-polled the same way (`api/instance?after=<etag>&wait=25`, woken on any bind, unbind, start
  or end). If held requests keep failing while plain reads work (two held ≥ 2 s failures), both
  switch to polling every 2 s. Firefox retries a reset GET about ten times on its own before the
  page sees the failure, so there the switch takes about 50 s (measured); each retry is a new
  long-poll, so updates keep arriving meanwhile.
- What is on screen (`choose()`, unit-tested): the session being watched stays while it is live,
  even when another streamer joins (Switch opens the picker); a streamer sees their own session
  first; when the watched session ends (or leaves the instance) the ended page stays, with
  nothing of it left in the page, until the same streamer starts a new session (shown at once)
  or the viewer chooses "Watch another stream". Another streamer's session never takes over on
  its own. (A first version used "sessions not live when it ended"; it switched polling viewers,
  whose instance state lags their session feed, to a streamer they had not yet heard of.)
- No `frame-ancestors`: Discord frames the Activity from several origins (discord.com, ptb,
  canary, the desktop and mobile apps); everything the page can load is gated by a token anyway.

### D132. Plugin
- `:Codeshow discord [start] [dir] | signin | signout | status`. The relay is config.toml's
  `discord_server`, else the build's `userconfig.DefaultDiscordServer` (set with `-ldflags -X`
  when a project runs a public relay), else `server`. The plugin pushes to `<relay>/discord` as
  its server base; the session has no link; the statusline says `● live (discord · throwaway)`;
  `:Codeshow status` and `:checkhealth codeshow` show the Discord sign-in (name, expiry, the file
  and its mode), never the token.
- The token is read from its 0600 file into memory and handed to curl from memory (curl 8.3+
  `--variable`/`--expand-header`, or a pipe on fd 3), like anonymous tokens and unlike keys
  (which go through a short-lived 0600 header file): "never on disk outside the 0600 file" is a
  hard rule here. Without such a curl, `:Codeshow discord` refuses with a clear message.

### D133. Operator tools
- `codeshow admin discord sessions|tokens|end <session>|revoke <id|prefix>`; Discord sessions
  also appear in `admin throwaway list` (kind `discord`) and can be taken down with `admin
  takedown`. Reports from the Activity land in `codeshow admin reports` (target `#live=<id>`,
  contact "discord user <id> (via the Activity)"); a report can only name a session bound to the
  reporter's instance.

### D134. Licences
- `@discord/embedded-app-sdk` 2.5.0 is MIT and bundled. Its dependency `big-integer` is
  Unlicense; nothing the Activity imports reaches it, so esbuild leaves it out, and the build's
  licence allowlist stays MIT/BSD/ISC/0BSD/Apache-2.0 (the build fails if it is ever bundled).

### D135. Tests use a fake Discord
- `internal/discord/discordtest` is a fake Discord (authorize, token with client secret,
  redirect_uri and PKCE checks, `/users/@me`, activity-instances with the bot token); Go tests use
  it directly and the end-to-end tests run it with `go run ./test/fakediscord`. The Playwright
  test runs the real Activity bundle inside a fake Discord client at `http://localhost:3333` (an
  origin the SDK accepts) that speaks the SDK's postMessage protocol, behind a fake proxy that
  maps `/` and `/.proxy/` to `<server>/discord/`, adds a strict CSP, refuses SSE and, for one
  viewer, cuts held requests. No Discord app was created and nothing was sent to Discord.

### D136. Not done yet (recorded so they are not forgotten)
- Verifying Discord's proxy signatures (`X-Signature-Ed25519`): the payload's fields are not
  documented (D120); the relay authenticates every request with its own tokens instead.
- The Cloudflare Worker relay: docs/DISCORD-RELAY.md is its contract and docs/DISCORD.md has the
  outline; nothing of it is built.
- Discord-side presence (setting the Activity's rich presence, inviting) and Discord moderation
  (role checks) are not used.

### D137. Review fixes: banning a Discord user
- An independent review found no way to stop an abusive Discord user. `admin discord revoke`
  revoked one token, but the same user could sign in again a few seconds later. The suspension
  checks were already in sign-in, token exchange and ingest, but nothing ever set the flag. Even
  if something had, the reaper forgot Discord accounts that had no usable token, and that would
  have dropped the suspension with them.
- `codeshow admin discord ban <discord-user-id>` now does four things:
  - suspends the account, creating it if the user never signed in, so the ban can come first;
  - revokes all of that user's tokens and pending codes;
  - deletes their sessions;
  - refuses their CLI sign-ins, their pushes and their Activity binds (403).
- `unban` lifts the ban. A suspended Discord account keeps its Discord id and name and is never
  pruned. That is the one exception to "nothing about a Discord user is kept" (D130), and it
  exists only to keep the ban working.
- A banned user can still watch in an Activity. Viewing needs no account, and a ban is about
  what someone publishes.
- docs/DISCORD.md now quotes what Discord's docs say about who can launch an Activity that is
  not yet distributed, rather than guessing.
## Landing page (2026-12-14)

Owner's brief: a GitHub Pages landing page that shows (not tells) what codeshow is and how easy it
is: install, set up, add a file, share the link, archive (`:Codeshow stop`), remove a file; then
the docs and the licence. Bright, clean blues on deep navy. Numbers start at D138 so they cannot
clash with the throwaway-sessions branch (D77+).

### D138. The landing page owns the Pages root; the viewer moves to `view/`
- **Before:** `codeshow publish` put the viewer bundle at the root of the Pages branch, so the
  site's `/` *was* the viewer and links were `https://OWNER.github.io/REPO/#s=<hash>`.
- **Options:**
  1. Landing page in a sub-folder (`/about/`): rejected, the owner wants it at `/`.
  2. Viewer renamed `view.html` next to the landing page: no viewer change, but the root would
     mix both bundles' files and publish could not tell whose `favicon.svg` or `app-*.js` it may
     replace.
  3. **Chosen:** the viewer in `view/`, snapshots stay in `snapshots/<hash>/` at the root (no
     migration of anything already published), the root page forwards old links.
- **Forwarding:** a tiny inline script in `<head>` (allowed by its sha256 in the page's CSP):
  if the fragment has `s` or `live`, `location.replace("view/" + location.hash)`; on load and on
  `hashchange` (a link pasted while the page is open is a same-document navigation). Other
  fragments (`#install`) stay. The fragment never reaches a server, so this cannot be done with a
  redirect, and Pages has none anyway. The same script string is in `internal/publish/layout.go`
  (`forwardScript`) and `site/build.mjs`; `site/test/e2e.mjs` checks they are identical.
- **`codeshow publish`** (same rule as before: it owns everything except `.git`, `snapshots/` and
  `CNAME`, so an old-layout root bundle is removed by the first new publish):
  - `view/` ← the reviewed viewer bundle, plus `view/site.json` = `{"mode":"static","data":"../"}`
    (D139);
  - root ← the landing page from the new **`[publish] site_dir`** (a `scripts/build-site.sh`
    output; its own `view/` is ignored so only the reviewed bundle lands there), or, without it,
    a small forwarding `index.html` (CSP with the script's hash) so old links keep working;
  - the review shows a new **Site root** fact; with `site_dir` also a **Landing page files**
    list (only then, so the screens and key presses of a plain publish are unchanged). Landing
    files go through the same path rules and, since D143, the size and private-key checks (not
    the binary one: fonts and images) and fail the pre-flight if one matches. The "staged but
    not reviewed" last check covers them;
  - the printed link is now `<site_url>/view/#s=<hash>` (canonical; the root link still works).
- **Not changed:** the server (`codeshow serve`) still serves the viewer at its root;
  `#s=`/`#live=` links from servers are untouched.
- Tests: `TestPublishApproved` (layout, forwarder, `view/site.json`, link),
  `TestPublishLandingPageAndOldLayout` (site_dir, old root bundle removed, earlier snapshots and
  `CNAME` kept, the landing page's `view/` ignored), `TestForwarderCSPMatchesScript`,
  `TestSiteFilesSkipsView`; the viewer e2e "Pages-style export" check now uses this layout and an
  old root link.

### D139. Viewer: `site.json` `data` says where `snapshots/` and `live/` are
- The viewer page in `view/` must read `../snapshots/`. `site.json` gets an optional `data` key,
  resolved against the page's folder. Only `./` and `../` steps are accepted (regex
  `^(\.\.?\/)+$`), and the result must be on the page's origin; anything else (a URL, `/`, a
  name) is ignored and the page's own folder is used. Unit test `viewer/test/unit/site.test.ts`.
- The viewer now waits for `site.json` before it fetches the manifest (it used to fetch both at
  once). One small same-origin request; on a codeshow server `site.json` is answered from memory.
- Report/terms links resolve against the same base (servers never set `data`, so no change there).

### D140. Viewer: no `scrollIntoView`
- Embedded in the landing page, the explorer's `scrollIntoView({block: 'nearest'})` (active row)
  and the phone tab strip's scrolled the *landing page* too (it walks every scrollable ancestor,
  across same-origin frames): the hero jumped by ~250 px when the demo loaded. Both now use
  `revealIn(container, el)` (`src/dom.ts`), which scrolls only that container.

### D141. Landing page: design and content
- **Look:** deep navy (`#061229`/`#0a1a3d`), bright blue `#2f8cff`, sky `#5cc8ff`, a soft glow and a
  faint grid in the hero. Only the palette idea from the brief: the mark (a prompt `>` with a
  cursor and a dot) and every shape are our own; no other brand's name, logo or layout.
  Contrast: axe-core's colour-contrast rule passes (WCAG AA) and Lighthouse accessibility is 100.
- **Fonts, self-hosted (OFL 1.1, from Fontsource, latin subset):** Manrope variable (24 KB woff2,
  every weight) for text, JetBrains Mono 400 (21 KB) for code. Inter was 48 KB; Manrope is half
  that and has more character. Both preloaded (the terminal `<pre>` is the LCP element on phones).
  NOTICE lists them; the licence texts ship in `assets/fonts/`.
- **Steps:** the brief's list plus **Set up** (`codeshow setup`), which the real flow needs:
  1 Install (tabs: Homebrew / apt / dnf, the README's exact commands), 2 Set up (real frames),
  3 Add a file (`:Codeshow share`, file or folder), 4 Share the link (`:Codeshow start`; desktop
  and phone screenshots; Following/Browsing), 5 Archive (`:Codeshow stop`), 6 Remove a file
  (`:Codeshow unshare`). Every command, flag and message was checked against the code: the
  messages are the plugin's own (`live at …`, `stream ended; frozen snapshot: …`, `now sharing
  …`, `… is no longer shared (viewers who already opened it may still have a copy)`).
- **Install channels:** the commands are the README's. docs/PACKAGING.md says the tap, the
  release files and Copr are not published yet, so those commands work only once the owner
  publishes them (noted in the report, not on the page).
- **Setup frames:** rendered from `docs/screens/onboarding-*.txt` into styled `<pre>` blocks at
  build time (text, not images; keyboard-scrollable regions). Scratch-server addresses
  (`http://127.0.0.1:<port>`) become `https://codeshow.example.com`, temporary folders become
  `/home/you` / `~/src/demo`. The hosted path (browser sign-in) is shown for Server/Key/Done.
- **Viewer screenshots:** the existing `lite-*` shots carry the e2e's XSS-test titles
  (`demo <b>…</b> <img src=x …>`), so `site/tools/screens.mjs` makes clean ones from a scratch
  server and the sample project (dark theme): `docs/screens/landing-viewer-{desktop,phone}.png`,
  WebP in the page (22 KB + 31 KB, lazy).
- **Embedded demo:** the real viewer (`view/`) in a same-origin iframe on a sample snapshot of
  `site/sample/` (a small "stream overlay" project whose README says what the viewer is showing).
  The snapshot is built deterministically (fixed time, sorted paths), so its hash only changes
  when the sample does. The iframe is created after the page's `load` event when it comes within
  150 px of the viewport, or on a click; it is excluded from the size budget.
- **Neovim mock:** the HTML is the final frame (live, "Link copied"), which is what no-JS and
  `prefers-reduced-motion` visitors get; otherwise JS types `:Codeshow start` and flips to live,
  with a Replay button.
- **One config value:** `site/site.config.json` `repo`; every GitHub link (docs, LICENSE, NOTICE,
  releases) is built from it, and the site URL for `og:image`/canonical is derived
  (`https://OWNER.github.io/REPO/`) unless `siteUrl` is set.
- **Coming soon:** throwaway sessions, in `site/src/coming-soon.html` (one block), worded from the
  throwaway spec and marked as not yet available.
- **Docs:** GitHub links (README, `doc/codeshow.txt`, SELF-HOSTING, HOSTED, SECURITY, PROTOCOL);
  rendering `doc/codeshow.txt` ourselves would duplicate GitHub for little gain.
- **Social image:** `site/tools/og.html` rendered by Playwright to a 1200×630 PNG
  (`site/tools/og.mjs`), plus a 180 px touch icon; the favicon is the SVG mark.

### D142. Landing page tests and numbers
- `site/test/e2e.mjs`: desktop Chromium, Firefox, WebKit; iPhone SE and 13 (WebKit); Pixel 7
  (Chromium); plus once: keyboard focus, axe-core WCAG 2.1 AA on desktop and phone, 320 px,
  another sub-path, a tampered sample blob and manifest, forwarder identity, page weight.
  135/135 pass (`docs/screens/landing-results.json`).
- WebKit's own screenshot code injects a `<style>` that the page's CSP refuses and logs; that one
  message, inside a screenshot window, is not counted as a page error (every context without
  screenshots is checked with no exemption).
- `viewer/test/serve.mjs` now behaves more like Pages: folders without a trailing slash redirect,
  and text is gzipped when the client accepts it (blobs never). Without gzip, Lighthouse mobile
  scored 68 for transfer sizes Pages would not have.
- Weight (gzip): HTML+CSS+JS+fonts 57 KB; with the two lazy screenshots 109 KB (budget 150 KB).
- Lighthouse 12.8 (`docs/screens/landing-lighthouse.json`): mobile performance 95, desktop 100;
  accessibility 100; best practices 100; SEO 92 (the only miss is `robots.txt` at the origin root,
  which on a project site belongs to the user's `OWNER.github.io` site, not to this page).

### D143. Review fixes (independent review of the landing branch)
- **`codeshow publish` with `site_dir` never worked:** the landing-page files went through the
  snapshot content rule, which refuses anything with a NUL byte as "binary", so the built site
  (woff2 fonts, PNG, WebP) always failed the pre-flight. The Go test had used a text-only fake
  site. Now landing files are checked with `Rules.SiteContent` (size limit and private-key
  check; binary allowed); path rules are unchanged. With `site_dir` the confirm says "Publish N
  files and the landing page (M files) to …". Tests: `TestSiteContent`;
  `TestPublishLandingPageAndOldLayout` now has a font and a PNG and checks the bytes arrive;
  `TestPublishLandingPageRefusesSecrets` (a private key inside a binary, a `.env.*` name: refused,
  nothing pushed). Checked by hand too: a real publish of `site/dist` to a local bare repository,
  then an old `/#s=` link on the pushed tree opened the viewer, verified, nothing off-site.
- **Page text, checked against the code:** the server re-checks the secret patterns and private
  keys, not gitignore (the card said it refuses "them" all); `codeshow serve --hosted` alone exits
  ("needs --public-url"), so the hosted card no longer shows it as a command.
- **Accessibility:** the hero mock's `<pre>` (inside `aria-hidden`) scrolled horizontally, so
  browsers made it a tab stop: it now clips. The setup-screen tab panels lost `tabindex="0"`
  (each holds a focusable frame, so the panel was an extra stop); the install panels keep it,
  because WebKit does not Tab to buttons by default and the command would be unreachable. Mock line
  numbers `#4a6396` → `#7088b8` (3.3:1 → 5.4:1; axe leaves that block "incomplete"). The Replay
  button is hidden with reduced motion (nothing to replay). "Load the viewer" moves focus into
  the viewer it loads. New e2e checks: the whole tab order on desktop and at 320 px (page order,
  visible, not under the sticky header, focus ring, nothing inside `aria-hidden`, no panel
  stops), keyboard demo loading, text contrast in the terminal-style blocks, a static scan for
  absolute URLs in everything the page loads, and zero off-site requests over a full 320 px
  scroll.


### D150. Tokens in ordinary files: say what is true, then warn
- The landing page said "Your secrets never leave your machine". Not true for a token written into
  an ordinary file (`API_KEY = "sk-…"` in `config.py`), a file git tracks although `.gitignore`
  lists it, or a folder outside git. The wording now says what holds: ignored files and secret
  files never leave; codeshow warns before a token in your code goes live; the limits are listed
  (README "What is never shared", `:help codeshow-exclusions` and `codeshow-secrets`,
  SECURITY.md, the landing page's "Never shared").
- **Detection, not prevention:** high-confidence formats only (gitleaks-style), so a hit almost
  always is a credential and the question is not ignored out of habit: GitHub (`gh[pousr]_`,
  `github_pat_`), OpenAI (`sk-proj-`, `sk-svcacct-`, `sk-admin-`, legacy `sk-` + 48), Anthropic
  (`sk-ant-…-`), AWS access key id (`AKIA`/`ASIA` + 16) and a 40-character value assigned to
  `aws_secret_access_key`/`aws_secret_key`, Google (`AIza` + 35), Slack tokens (`xox[abprs]-` with
  a numeric part) and webhooks, Stripe live keys, SendGrid, Twilio API keys (`SK` + 32 hex), npm,
  PyPI, Hugging Face, GitLab (`glpat-`), Discord bot tokens (the 3-part shape: 24–26 / 6 / 27+
  characters, first letter M/N/O; precise enough: no hit in ~80,000 files of the owner's local
  projects), codeshow's own keys (`cs_live_`, `cs_tmp_`, `cs_dsc_`, `cs_act_` + base32), and the
  private-key headers (already a never-shared content rule; listed for completeness).
- **Placeholders don't count:** a match whose last characters have fewer than 6 distinct
  characters (`xxxx…`, `0000…`) or contain `EXAMPLE`, `abcdefgh`, `12345678` is ignored (AWS's
  documented examples, `ghp_xxxx…`). `sk-...`, `<your key>` never match a format.
- **Boundaries:** a token must not be glued to a word character before it or a token character
  after it (`xghp_…` is not a token).
- **One list, two languages:** `internal/secrets` (Go regexp) and `lua/codeshow/secrets.lua` (Lua
  patterns). Each Go expression has exactly one Lua pattern, in the same order; matching works the
  same way in both (token-only pattern, then explicit boundary and placeholder checks, the search
  resuming after each match), and no pattern can cross a newline, so whole files are searched and
  a hit's line is counted afterwards. Lua uses explicit ASCII classes (`%w` depends on the C
  locale). `TestRulesMatchLua` compares ids, names, anchors and pattern counts;
  `TestLuaAgrees` runs the fixture (`internal/secrets/testdata/fixture.txt`, every rule plus
  placeholders and ordinary code), CRLF and no-final-newline variants, tokens next to every ASCII
  punctuation character, and 400 random inputs through real headless Neovim and Go: 498 cases,
  same hits. The fixture holds no real-looking token: `{{prefix|class|n}}` is expanded by the test.
- **What is scanned:** only what would be shared (after `.gitignore`, the never-shared rules, the
  project's choices, size and binary rules), up to `max_file_size` per file, on the same bytes
  whose sha256 is uploaded (cached together).

### D151. The go-live question
- `:Codeshow start` (also `--throwaway`, anonymous, auto-start) and `:Codeshow discord` scan, then,
  if anything is found, ask **before anything is sent**: not even the session is created, so
  "Cancel" leaves no trace on the server.
- A modal float (`lua/codeshow/prompt.lua`), not `vim.ui.select`: the title must be exactly
  "ARE YOU SURE YOU WANT TO GO LIVE?", the list is several lines, and pickers
  (telescope/dressing) render a one-line prompt. It never blocks the event loop (the answer is a
  callback; the sync pump stays closed meanwhile). Focus returns to it if you leave it.
- Text: the title, "These shared files look like they contain secrets:", one line per hit
  `path:line  <rule name>`, at most 10 then "… and N more", "Nothing has been sent yet. Your
  choice holds for this session only.", then 1 "Go live without these files" (default; the cursor
  starts there, Enter), 2 "Go live anyway", 3 "Cancel" (Esc, q, closing the window,
  `:Codeshow stop`). Never the value, not even masked.
- `:Codeshow share <file or folder>` while live goes through the same question (same title and
  list) with "Share without these files" / "Share anyway" / "Cancel"; Cancel undoes the share in
  config.toml (`codeshow config unshare`). Not live: the share is saved with a heads-up; the
  question comes at go-live.
- The landing page shows the question from a real headless run (`TestSecretPromptFrame` writes
  `docs/screens/secret-prompt.txt` from the float's buffer).

### D152. No one to ask, and `secret_check`
- No UI attached (`nvim --headless`, `--embed` before a UI attaches: `nvim_list_uis()` is
  empty): never upload a hit; behave as "without these files" and say so in one message
  ("held back 2 files that look like they contain secrets (not uploaded): config.py:3 OpenAI API
  key, …").
- `secret_check = "ask" | "hold" | "off"`: in `setup()` or as a global `secret_check` in
  config.toml (written only when set; `codeshow config --json` reports the effective value).
  "hold" never asks; "off" is the only way to skip the check and must be written out. In Lua any
  other value means "ask"; in config.toml it is an error (a typo must not weaken the check).

### D153. Holding back while live
- A save, rescan or new file that gives a shared file a token **not already allowed** holds that
  file back and says so: "held back config.py: line 12 looks like an OpenAI API key. Viewers keep
  the version they had. :Codeshow allow config.py to share it anyway."
- **The last safe version stays** on the server rather than the file vanishing: a file
  disappearing from the viewers' tree draws attention to it at the worst moment, while the old
  version is exactly what they already saw. A file never shared before is not sent at all. If the
  safe version's blob is not on the server yet (edited while offline), the file is dropped instead.
- Held because of a save: shared again automatically when the token is gone ("sharing config.py
  again"). Held by the streamer's choice ("without these files"): held for the session.
- **Allowed** is remembered per file as fingerprints (rule id + sha256 of the value, memory only,
  never shown): moving the line does not ask again, a second token does, and the next session
  asks again. Only one notice per new token.
- `:Codeshow allow [file]` (the name says what it does; completion lists held files) works only on
  files that are held back or shared, so it can never share an ignored, unchosen or never-shared
  file.
- **The last word is the bytes:** every upload re-reads the file and checks the exact bytes about
  to leave; the pump also refuses to send any file entry with an unallowed hit. So rescans,
  renames, offline replay and reconnects cannot upload a hit the streamer did not allow.
- `:Codeshow status`, `:checkhealth` ("held back: config.py (line 3: OpenAI API key)") and the
  statusline (`● live ⚠ held 2`; `◌ asking` while the question is open) show it.

### D154. The server does not refuse tokens
- Unchanged policy: the server keeps refusing never-shared names and private-key blocks (422).
  It does not refuse token hits: "Go live anyway" and `:Codeshow allow` are the streamer's call,
  and a server-side refusal would turn the warning into a wall that a false positive could not
  get past. The check lives where the streamer can be asked.

### D155. Symlinked project paths
- Bug: a project saved as `/tmp/x` and used as `/private/tmp/x` (or the reverse) did not match,
  so `codeshow config share` (behind `:Codeshow share`) built a fresh project for it: the
  project's `only` limits were dropped, or a duplicate `[[project]]` was written.
- `Config.Project` and `SamePath` now compare paths with symlinks resolved on both sides
  (`userconfig.Resolve`: for a path that does not exist yet, its deepest existing folder is
  resolved). The setup wizard's "this project" check and index lookup use the same comparison.
- Regression test `TestShareThroughSymlinkKeepsProject` (fails on the old code): both
  spellings, one `[[project]]`, `only` kept, and `ChosenIn` (Go's copy of the plugin's
  `rules_for` + `allowed`) gives the same share group from either spelling.

### D156. `codeshow check` and the setup warning
- `codeshow check [DIR] [--json]`: the same search from a terminal, on the same share group
  (`setup.CheckShareGroup`: git ls-files or the walk, never-shared names, symlinks, size, the key
  file, the projects' choices via `Config.ChosenIn`, then binary/private-key content). Prints
  `path:line  kind`, never the value; exit 1 if anything is found. Without DIR: the project you
  are in. Refuses the home folder like everything else.
- Setup's "What to share" tree now reads the text files it lists (in the background command that
  already lists them) and flags hits: a warning above the tree listing ticked files with hits
  (path:line kind, at most 3 then "… and N more"), "⚠ looks like a secret: line 3: OpenAI API key"
  on the file's row, and a note in the "Saved" line. Untick a file and it leaves the warning.

### D157. Scanning never starves the editor
- Measuring the event loop during a big scan (2000 × 20 KB files plus 5 × 900 KB) showed a 1.2 s
  gap even before the token search existed: `classify` re-queued itself with `vim.schedule`, and
  Neovim runs a chain of scheduled callbacks back to back, so timers and input waited for the
  whole scan. Each slice now yields with `vim.defer_fn(step, 1)` (a timer), as does the non-git
  walk: max gap 17 ms, no gap over 50 ms (`TestPluginSecretCheckBigProject`).
- The Lua search tries a pattern only at its anchors (every match starts with one, literally),
  and the Discord rule hops from `.` to `.`; both give the same leftmost match as a full search.
  The token search adds about 25% to a scan (741 ms vs ~590 ms for that 45 MB project).

### D158. Landing page wording and the question on it
- Hero and meta descriptions: "Ignored files and secret files never leave your machine, and
  codeshow warns you before a token in your code goes live." The social card says the same in
  short.
- "Never shared" gains a card with the real question (rendered like the setup frames) and an
  honest limits line: tracked-but-ignored files, folders outside git, formats it doesn't know.
- The frame is `docs/screens/secret-prompt.txt`, written by a real headless run
  (`CODESHOW_WRITE_SCREENS=1 go test ./test/plugin -run TestSecretPromptFrame`), so the page
  shows the plugin's own text, not a copy that can drift.
- The landing e2e now also runs against the one-command install config
  (deploy/site/code.latecommit.com.json): when there are no install tabs it checks the single
  command instead of driving the tabs. Its forwarding checks still expect `view/`, while that
  config forwards old links to `session/` (served by a codeshow server, not by the static test
  server): 20 checks fail there for that reason alone, as before this branch. Left for a separate
  change; every wording and go-live-question check passes under both configs.
- The plugin test also covers `:Codeshow start --throwaway` (same question, same holds) and the
  symlinked project path from inside Neovim (D155: `only` kept, one `[[project]]`).

### D159. Review fixes (independent review of the secrets branch)
- **Upload race.** `upload_blobs` re-checked the bytes about to leave only while the file was
  still in the share group. A file that left it during the `/blobs/missing` round trip
  (`:Codeshow unshare`, deleted, excluded) had its *current* bytes uploaded as an unnamed blob,
  token included. Now a file no longer in the share group is not read or sent at all. Test 8c
  delays that answer and unshares a file after a token is written into it; the server's data is
  byte-searched for the token.
- **Type-ahead.** The question opens when the scan finishes, possibly while the streamer is
  typing; a stray `2` meant "Go live anyway". For `prompt.GRACE_MS` (400 ms) after it opens,
  `1`, `2` and Enter are ignored; Esc, `q` and `3` (cancel, the safe side) always work. In insert
  mode the keys don't answer it at all (normal-mode maps), which is left as is: safer.
- **Lua scan worst cases** (one file is scanned in one go on the main loop): a 1 MiB file full of
  one anchor took 1.6 s (a rule's absent second anchor was searched for again at every step) and
  one long line full of tokens took 0.9 s (the next newline was searched for again from the line
  start for every match). Both now keep their next position; per-match fingerprints (a sha256
  each) are capped at 256 per file, beyond which one fingerprint of the whole file stands in (any
  edit then asks again). Worst case measured now about 100 ms (`TestLuaSpeed`).
- **GitLab tokens** longer than 20 characters (newer and routable `glpat-….01.…` tokens) were
  missed: the rule wanted exactly 20 and refused a longer one. Now 20 or more.
- **Wording.** The social card and meta descriptions said tokens "are caught"; only formats
  codeshow knows are, so they now say codeshow asks before a token it recognises goes live. The
  README said the server refuses the never-shared list again, which includes gitignored files it
  cannot know about; it now says the secret names and private keys. The README's copy of the
  question now matches the real one.
- Test output never shows a token, not even its first characters: the server-data search names
  a value by its length and a short hash.
- **Stop while the share question is open.** `:Codeshow stop` with the `:Codeshow share`
  question open (live) only closed the question; the stream stayed live. It now cancels the
  question (that file stays out) and stops. With the go-live question open, cancelling still is
  the whole stop (nothing was sent). Test 8e.

### D170. A local history of shares
- The plugin appends one JSON line per event to `$XDG_STATE_HOME/codeshow/history.jsonl`
  (`~/.local/state/codeshow` when unset, macOS too; `%LOCALAPPDATA%\codeshow` on Windows): `start`
  (time, server, project name and folder, session id, live link, throwaway/anonymous/Discord),
  `stop` (frozen link, or `deleted`) and `ended` (the server ended it, with a short reason).
  Discord sessions have no link and the entry says so. Never a key, a token or file contents.
- 0600 files in a 0700 folder. Bounded: past 64 KB each append counts the lines and keeps the last 1000
  events. Writes go through a queue of asynchronous libuv calls (temporary file + rename for
  rewrites), so the editor never waits for the disk; on quitting Neovim the queue is finished
  first (a `:Codeshow stop` followed by `:q` lost its last write before this; caught by the test).
- One entry per share for display: live now (in `active.json`) / snapshot / throwaway — deleted /
  Discord (no link) / ended on the server / may have ended (started, nothing more known).
- The `codeshow` program reads and writes the same files (`internal/history`), so the format is
  shared; unknown fields are kept and ignored.

### D171. A share lasts until :Codeshow stop
- Owner: "Even when I quit; it should be stateful in the sense that until I say codeshow stop it
  shouldn't stop sharing the updates". A share started with a key (kept or throwaway) is recorded
  in `active.json` (root, server, session, link, title, throwaway, started; no key) and quitting
  Neovim no longer ends or deletes it. Only `:Codeshow stop`, `codeshow stop`, the idle timeout,
  the maximum length (throwaway) or the operator end it.
- Exception: anonymous throwaway sessions and Discord sessions still end when Neovim quits. Their
  token only ever lives in Neovim's memory (D79, D127), so a later Neovim could not push to them;
  keeping them alive would only leave a session nobody can stop.
- On quitting: up to 1.5 s for unsent changes (a `:w` just before `:q`), then a goodbye to the
  server (≤ 2 s) so viewers are told at once (D173).
- `:Codeshow stop` with nothing running in this Neovim ends this project's share; another
  project's share only after asking which (a stray `:Codeshow stop` must not end someone's stream
  elsewhere). It needs the key and calls `POST …/end` (throwaway: `DELETE`) directly.
- `codeshow stop` was an alias of the operator's `codeshow end`, which ends *every* live session
  when given none. `stop` is now the streamer's command (the share of DIR/cwd, from
  `active.json`); `end` is unchanged.
- `:Codeshow start` in a project whose share is live replaces its entry as before (the previous
  session stays live on the server until it idles out, unchanged behaviour).

### D172. Automatic resume
- When Neovim starts in a project with a live share (after the settings are read), or `:cd`s into
  one, or opens one of its files, the plugin resumes that session: same id, same link. Only
  armed when `active.json` lists something (one `stat` at startup otherwise). Tried once per
  share per Neovim. The server must be the configured one (else one notice, not resumed) and the
  key comes from the key file as for a start.
- The server is asked first (a heartbeat, D173): 409 → ended there, 404 → gone; either is said
  once ("your share of X has ended on the server …; :Codeshow start begins a new one"), the share
  is forgotten and the history says `ended`. Unreachable: resume anyway, the pump retries.
- Meanwhile a full rescan runs and the whole file list is sent (`PUT …/manifest`), so edits made
  while Neovim was closed reach viewers. One notice: `codeshow: still live at <link> (resumed)`.
  The link is not copied again (the clipboard is the streamer's).
- Secret check on resume: files with a token are held back without a question (Neovim is just
  starting; the streamer chose to share already). "Go live anyway" from an earlier Neovim is not
  remembered (it was for that session's memory only, D152): `:Codeshow allow` again.
- A resumed share whose session the server no longer knows (404) is never replaced by a new
  session silently (a different link); a share started in this Neovim keeps the old "server
  forgot it, start a new one" behaviour.
- Two Neovims in one project both resume and push to the one session: the last write wins (a
  base mismatch makes the other send the whole list), and the periodic rescan converges.

### D173. Editor presence; viewers told when the editor is closed
- `POST /api/v1/sessions/{id}/editor {"id": <random per Neovim>, "open": true|false}`: a heartbeat
  every 20 s while Neovim shares, and a goodbye on quitting. The server keeps it in memory. With
  no editor seen for 60 s (or after the last goodbye) `live.json` and the event stream carry
  `"editor": "closed"` and no cursor, and the stored cursor is forgotten (a viewer arriving later
  isn't told where the streamer was). It is closed only when every editor of the session is.
- Not activity: heartbeats don't move `updated`, so the idle timeout still counts from the last
  push. They bump `seq` only when the presence changes. One request per 20 s per Neovim is far
  below every rate limit (the test asserts no 429 in the server log).
- A session whose editor never sent one since the server started (an older plugin, or a server
  restart while the editor was closed) is never shown as closed. After such a restart the cursor
  was already forgotten, so no stale "streamer is here" comes back; only the banner is missing.
- Discord sessions send none (the relay does not pass this endpoint; they end on quit anyway).
  An older server answers 404 "no such API endpoint": the plugin stops sending them.
- The viewer (desktop, phone, Discord Activity: one App) drops every "where the streamer is"
  indicator while closed (the "streamer is in" messages, the explorer dot, the line mark, follow
  jumps; Following stays as chosen with nothing to follow) and says: "The streamer's editor is
  closed. Showing the last saved code; it updates when they're back." They come back with the
  next cursor, never the stale one. `data-editor` on the root says which.
- Statusline: offline now reads `⚠ offline · 3 queued` (was `◌ queued 3` / `◌ offline`).

### D174. :Codeshow link, :Codeshow history, and step 4½
- `:Codeshow link` with nothing running here (restart, cleared clipboard): the newest usable link
  from the history, this project's first (live, else its last snapshot), then any project's, and
  it says which ("— raytracer, Dec 15 13:10, snapshot"). Deleted throwaway sessions and Discord
  sessions have no link.
- `:Codeshow history` (`hist`): `vim.ui.select` over the shares, newest first; choosing one copies
  its link. It does not open the browser: on a stream, opening a page shows it to the audience;
  copying is what the streamer asked for. A throwaway entry says its code is gone. Neovim reads
  the local file only (no network on a keypress); `codeshow history` merges the server's list.
- Landing page: a half-step "4½ Find it again" between "Share the link" and "Archive". Keeping
  1–6 and adding a half keeps the owner's idea and every existing step number and anchor; the
  badge is a little lighter and the lead says "Six steps and a half". The frames are real output
  from `TestPluginHistory` (`CODESHOW_WRITE_SCREENS=1` writes `docs/screens/history-{nvim,cli}.txt`;
  the build shortens ids and the test address). Step 4 also says "Quit Neovim whenever you like;
  reopen it and the share picks up where it left off. Only :Codeshow stop ends it."

### D175. codeshow history / link / stop
- `codeshow history [--json] [--project DIR] [-n N] [--clear]` (alias `hist`): the local list,
  plus the server's own list (`GET /api/v1/sessions` with the key, 5 s) when a server and key are
  set: shares from another computer appear ("(from the server)"), local ones the server no longer
  has are marked "gone from the server" (no link), and the server's state wins (ended → its frozen
  link). Other servers' entries are shown unchecked. `--clear` empties history.jsonl only.
- `codeshow link [DIR] [--print]`: the live link if the project's share is active, else its newest
  frozen link, else the newest of any project (said on stderr). With a key it checks the server's
  list first (5 s, as `history`; D179).
- `codeshow stop`: a 404 clears the share only after checking that the key can list sessions on
  that server (a key for another server must not wipe a live share). Anonymous shares are refused
  ("stop it in Neovim").
- Tests set `CODESHOW_CLIPBOARD_WRITE` so the real clipboard is never touched.

### D176. Root routes and the live-update check
- `test/deploy`: every server path a client calls on the server address (string literals in
  lua/codeshow, internal/setup, cmd/codeshow whose first segment is a route the server registers)
  must be in deploy/site/Caddyfile's `@codeshow` list. It fails without `/site.json` and `/live/*`.
- `test/e2e/deploy-check.sh` now opens, through the public URL the printed link uses, the update
  stream (`live/<id>/events`) and the viewer's long-poll, saves an edit, and fails unless each
  delivers it within 5 s; with Playwright it also checks the viewer page shows a second save
  within 5 s. Checked against a scratch server behind a path-routing proxy: passes (~85 ms);
  with a proxy that holds responses until complete (like `encode`), the stream check fails.
- Finding: the viewer reads live state by long-poll (`live.json?after=…&wait=25`), not by the
  event stream, and long-poll answers are complete responses, so a buffering proxy alone does not
  stop the viewer page from updating (in the buffered run the page still updated). The owner's
  "first state, never an update" is more likely the editor-side lifecycle (D171) plus the 60 s
  question below than compression; the Caddyfile fix stays right for the stream.

### D177. "The first push came ~60 s after start"
- Not reproduced. A scratch run of the owner's setup (non-git folder, keyed, keep_snapshot = true,
  `nvim main.c`, `:Codeshow start`) is live with the file uploaded in ~100 ms
  (`TestPluginHistory` logs it every run). Nothing in the start path waits on a timer that long
  (rescan 15 s, capture poll 15 s, retry backoff ≤ 10 s, request timeout 20 s).
- Likely: if `main.c` was new (not yet saved), the start sends an empty list and the first push
  with code is the first `:w`. The server log of that session (POST /api/v1/sessions vs the first
  PUT manifest, and its file count) would settle it; left as an open question.

### D178. Merging setup-ux into the secrets build
- `:Codeshow share` on a new, unsaved file waits for its first `:w` and then runs the normal
  share, so a token in it still gets the go-live question (new checks in test/plugin/secrets.lua).
- setup-ux made "Use a server address" the first choice; two setup tests in cmd/codeshow still
  pressed ↓ to reach the old "Your own server" and timed out. They now expect the new label.
- "held back 1 file that looks like it contain secrets" → "… it contains secrets".

### D179. Review fixes (independent review of the history branch)
- `:Codeshow link` (nothing running here) handed out dead links: a share that ended on the server
  with no snapshot kept its live link, and a share with no end recorded (an anonymous throwaway
  whose Neovim crashed) was offered as "may have ended". Now Neovim and `codeshow link` use one
  rule: a live share first, else the newest frozen snapshot; never ended, deleted or unknown ones.
  A throwaway with no end recorded has no link anywhere (its code is gone or soon will be).
- A share recorded as live that no Neovim is running may have ended meanwhile (idle timeout,
  takedown, a reaped throwaway). `:Codeshow link` copies it at once, then asks its public
  `live/<id>/live.json` (no key, no wait on the keypress); if it is over, it says so, records the
  end (with the frozen link when the server has one) and copies the next good link.
  `codeshow link` merges the server's list (with the key, configured server only) first.
- `:Codeshow stop` / `codeshow stop` of a share on another server than the configured one sent
  the configured key to that other server. Both now refuse and say how to stop it there
  (`CODESHOW_SERVER=… CODESHOW_KEY=… codeshow stop DIR`). The key only goes to its own server.
- The project's own link is found when its folder was recorded through a symlink (macOS
  /tmp → /private/tmp): both sides are resolved.
- History permissions: Neovim now also closes a state folder or history file that already
  existed with wider permissions (0700/0600), as the CLI already did.
- Landing step 4: "Only :Codeshow stop ends it" now adds "(a session started without a key ends
  when Neovim quits)", which is what the code does.
- New test: `TestPluginLinkFromHistory` (dead links never offered, the symlinked project, the
  live.json check sends no key, the stop on another server sends nothing, and the `:codeshow`
  abbreviation expands only as the command name: not in a search or inside `:s/codeshow/`).

## Real-time: live typing and the live cursor (2026-12-15)

### D190. One agent per Neovim, one WebSocket
- `codeshow agent` is started by the plugin (vim.system, JSON lines on stdin/stdout) once per
  Neovim and keeps one WebSocket per session at `/api/v1/sessions/<id>/ws`. Neovim never touches a
  socket: it writes small JSON lines and never waits on an answer, so a slow network cannot make
  the editor stutter. Measured: the longest event-loop gap while typing 400 characters at 8 ms
  each into a 20 000-line file is 12.9 ms (`test/e2e/realtime.mjs`, both modes).
- The key reaches the agent on stdin (the `connect` line), not argv or the environment, and goes
  out only in the `Authorization` header of the upgrade. A key in the query string is refused.
- Go side: github.com/coder/websocket (ISC; small, context-based, no other dependencies), from
  the module cache. It replaces nothing: saves still go over curl from the plugin, exactly as
  before, so the offline queue, resume and every save path are unchanged.
- The plugin restarts a crashed agent up to 5 times per Neovim; after that, live typing is off
  and saves continue. Plugin-only installs (no codeshow program) never start an agent and behave
  as before: the cursor over `PUT cursor`, no unsaved text.

### D191. Live edits: line ranges with versions, 100 ms coalescing
- `nvim_buf_attach` on_lines gives line ranges; the plugin merges them per buffer and flushes on
  the leading edge, then at most every 100 ms (`edit {path, v, s, e, lines}`). The agent keeps
  its own copy, so a version gap or a range that does not apply turns into a full `buf`, both in
  the agent and on the server (`resync`). After a reconnect every live buffer is sent in full.
- Only buffers of files in the session's shared list are attached (not held back, not excluded,
  ≤ max_file_size). The server checks again: a path not in the current manifest, or one its own
  exclude rules refuse, gets an `error` and is never stored.
- Saved content stays the file version as before. `saved {path, v, sha256}` (from BufWritePost)
  tells the server which buffer version is on disk; once the manifest lists that sha256, the
  buffer is not "unsaved" any more, even before the next edit (no flash of "unsaved" after :w).
  Line endings and 'noeol': a buffer matches a file sha with or without its final newline.
- Live text is not in manifests or frozen snapshots (PROTOCOL.md, SECURITY.md, :help
  codeshow-typing). The server keeps it in memory only.
- `live_typing = true` by default (the owner's decision); `:Codeshow typing on|off` per Neovim.

### D192. The secret guard is in the agent, before the queue
- Every buffer change is scanned in the agent before anything is queued for the network (the
  same rules as the plugin, `secrets.ScanFP`; the whole text up to 512 KB, and the changed lines
  ±3 in larger buffers). A hit holds the buffer: the agent sends `drop` (viewers fall back to the
  saved version) and tells Neovim `held {path, hits}`: file, line and rule name, never the value.
  Typing stays held until no unallowed hit is left (`released`, then a full `buf`).
- `:Codeshow allow <file>` hands the agent the fingerprints of the buffer's current hits
  (rule id + sha256 of the value). Fingerprints are the same in Lua and Go
  (`TestSecretFingerprintParity`), so allowing a file once covers its typing too.
- Checked end to end: a GitHub-format token typed into a shared file never reaches the viewer,
  and the server's data directory and log (and Caddy's log) do not contain it afterwards.

### D193. Server limits for the live layer
- One message ≤ 2 × max file size + 64 KiB (a full buffer as JSON); unsaved text ≤ 8 MiB and 32
  buffers per session (1 MiB / 8 for anonymous and Discord sessions); each buffer ≤ the account's
  max file size; 120 messages/s per session, burst 600. Over the rate, a `buf`/`edit` answers
  `resync` and a cursor move is skipped; `drop` and `saved` are never limited (a lost `drop`
  would leave text on screen the editor took back; found while documenting, now tested).
- Viewers: each WebSocket has a queue of 1024 messages; a viewer that falls behind is closed
  with 4008 and reconnects (it gets the whole current state), so one slow phone cannot grow the
  server's memory.
- Live state is dropped when the session ends, when the editor is closed (D173 presence), and 2
  minutes after the last editor connection went away. Live messages touch the session's
  `updated` at most every 30 s, so a streamer who types without saving is not idle-timed-out.

### D194. Viewers: WebSocket first, long-poll as the fallback
- The viewer opens `/live/<id>/ws`: the state, every unsaved buffer, then `ready`; afterwards
  edits, cursor moves and state changes as they happen. Measured on one machine, keystroke in
  Neovim → text in the viewer's DOM: p50 4–5 ms, p95 50–54 ms, max 65 ms (60 samples each, direct
  and through Caddy). Cursor: p50 1 ms, p95 36–49 ms.
- If the WebSocket cannot be opened twice in a row and live.json answers over plain HTTP, the
  viewer long-polls (`lafter=` wakes it on live-only changes; `buffers.json` carries the text).
  If live.json does not answer either, it is an outage, not a proxy: the viewer keeps trying the
  WebSocket (found by making the e2e outage 5 s long; before, a long outage left the viewer on
  long-poll for good).
- A proxy that takes the upgrade and never answers (the Node test proxies do this; so can real
  ones) left both sides waiting: the viewer's socket stayed "connecting" forever with nothing on
  screen, and the agent called it an outage. Now a viewer socket that says nothing for 4 s counts
  as hung (checked against live.json at once), and the agent's dial gives up after 6 s and asks
  `/healthz`: if plain HTTP answers, it switches to HTTP batches. Found by viewer/test/e2e.mjs;
  tests: `TestAgentHungUpgrade`, a viewer unit test.
- SSE stays on the server for older viewers and scripts (it now emits on live-only changes as
  well); the viewer itself goes WebSocket → long-poll, as long-poll is what works through every
  proxy we have met. `?transport=poll` forces the fallback (tests, debugging).
- Older viewers (no `lafter`) are not woken by typing, so their behaviour does not change.

### D195. The live cursor and following
- Cursor, visual selection (v, V, block) and the visible range go through the agent at up to
  20/s (leading edge, then every 50 ms), and only while the agent is connected (ws or http);
  otherwise the plugin's `PUT cursor` path as before (so a cursor is never lost to an agent that
  is still connecting).
- The cursor (WebSocket) can now overtake the save that shares its file (curl): `:Codeshow
  share` in the file you are in sent a cursor the server did not yet know was shared, so it was
  shown as private until the next move (found by the onboarding e2e). The server keeps such a
  cursor pending and shows it once the manifest lists the file; unsharing the file under the
  cursor makes it private again (`TestLiveCursorWaitsForShare`).
- The viewer draws a caret (90 ms transition, blinking; static with reduced motion) and the
  selection, and the tab follows the streamer's buffer. Following stays on by default; the
  existing "Following / Browsing" button is the toggle (D71's labels are kept, as they already
  say what happens). Scrolling away (wheel, touch, keys) now pauses following (it switches to
  Browsing), which replaces D71's "scrolling does not switch": with a caret moving 20 times a
  second, a viewer who scrolls to read must not be pulled back. One click resumes it. The tab of a file with unsaved text has a dot, and the pane says "Unsaved changes,
  live as the streamer types (not verified until saved)".

### D196. Caddy: WebSockets at the root and under /session/
- Caddy's `reverse_proxy` passes WebSocket upgrades by itself; the Caddyfile needed no new
  directive, only a comment. `TestCaddyfileStreams` (test/deploy) now checks that the codeshow
  blocks have no `encode`, keep `flush_interval -1`, and touch no Connection/Upgrade header; the
  root-path check also reads the agent's code (`/api/v1/sessions/…/ws` must be under `@codeshow`).
- `test/e2e/realtime.mjs caddy` runs the deployment's own Caddyfile (only the host, upstream port
  and landing folder are replaced) with Caddy 2.10.2, and deploy-check gained the live-typing
  checks (editor WebSocket via the server address, viewer WebSocket via the public link, unsaved
  typing on the page within 5 s): 13/13 against a scratch server behind that Caddyfile.
- The Node sub-path proxies in viewer/test/e2e*.mjs and test/e2e/full.mjs now pass WebSocket
  upgrades (as Caddy does), so those suites run the viewer on its WebSocket. Checks that rewrite
  live.json with request routing open their page with `?transport=poll`. The onboarding proxy
  decodes the editor's WebSocket frames and records each message like a request, so its "the
  private file never left the machine" check covers the live channel too.

### D197. Discord Activity: long-poll with buffers.json
- Discord's proxy supports WebSockets (the Embedded App SDK's `patchUrlMappings` patches
  `WebSocket` too), but the Activity authenticates every request with its token in a header,
  which a browser WebSocket cannot send. Rather than put a token in a URL, the Activity stays on
  long-poll: the relay serves `buffers.json` like live.json, and `lafter` wakes it on typing, so
  Discord viewers see live typing within a long-poll round trip (≈ 100 ms + the 80 ms gathering
  window) instead of ~50 ms. The relay also accepts the editor's `ws` and `live` endpoints for
  Discord sessions (with the small anonymous limits).

### D198. Linux: the fd3 token pipe, a rescan race, Neovim 0.13, the CLI sign-in race
- fd3 (TestPluginThrowaway on Linux): libuv's stdio pipes are socketpairs, and Linux cannot
  open `/proc/self/fd/3` (what curl does for `/dev/fd/3`) on a socket. The token now goes through
  a real OS pipe (`uv.pipe`): the header is written, the write end closed, the read end passed as
  fd 3. Works on macOS and Linux.
- The plugin suite on Fedora 45 (Neovim 0.13.0, Go 1.27.5, in a container) found two more:
  `:checkhealth` fills its buffer asynchronously in Neovim 0.13, so tests that read it right away
  saw nothing (they now wait for it to settle); and a real plugin bug: `sync.rescan` dropped a
  request (and its callback) when another rescan was running, so `:Codeshow share` of a new file
  right after an unshare never shared it. It now runs once more after the current scan, with
  every waiting callback. Both fail on the old commit too (not caused by this branch).
- TestCLILoginSignedIn's EOF: the loopback callback hands the code to `Login` before its "Done"
  page is on the wire, and `Login` returned and `srv.Close()` cut that response. Reproduced 1 in
  600 runs on macOS; `Shutdown` with a 2 s limit instead: 0 in 1800.
- Whole Go tree on Linux: every package passes.

### D199. Landing page
- The hero's Neovim mock now continues after "live": a few characters are typed into line 16,
  and a "viewer" strip below the editor shows the same line a moment later with "● unsaved". The
  final frame (no JavaScript, reduced motion) shows the finished edit in both. The embedded
  viewer demo stays a frozen snapshot (a static site has no live session to show).

### D200. Review fixes (independent review of the real-time branch)
- **Unshared buffers left the agent too late.** A buffer whose file stopped being shared
  (`:Codeshow unshare`, a new exclude rule, held back by a rescan) stayed in `codeshow agent`
  until its next keystroke, and the agent resends every buffer it has, whole, on each reconnect
  and on queue compaction: a network blip after an unshare sent the unsaved text again (the
  server refused it, but it had left the machine). The plugin now re-checks every attached buffer
  after each rescan and when a written file stops being shared, and the agent's `drop` also
  removes that path's queued edits (`test/plugin/live.lua`, `TestAgentDropForgetsQueued`).
- **Stale cursor after a reconnect.** While the agent was offline the plugin sent the cursor over
  curl; on reconnecting the agent replayed the last cursor *it* had sent, older than that one, and
  viewers saw the streamer jump back. The agent no longer replays a cursor; it reports its mode on
  every new connection and the plugin sends a fresh cursor then
  (`TestAgentNoStaleCursorAfterReconnect`).
- **Revoked keys kept streaming.** The editor WebSocket checked the key only at the upgrade. It now
  re-checks every 30 s and closes with 4401; the reconnect gets 401 and the agent stops
  (`TestLiveRevokedKeyClosesWS`).
- **The HTTP fallback starved saves.** Its batches (every 40 ms) went through the key / throwaway
  token request limiter; an anonymous token (5/s, burst 50) ran dry after ~2 s of typing and the
  streamer's own saves got 429. The `ws` and `live` endpoints now use only the per-session live
  limit (one token per request plus one per message), and batches go at most every 100 ms
  (`TestLiveFallbackSpendsNoTokenBudget`).
- **Memory and CPU with many viewers.** Viewer WebSockets negotiated permessage-deflate with
  context takeover: a fixed ~1.2 MB flate writer per viewer (1000 viewers: >1 GB) and the same
  message compressed once per viewer. Compression is off (`TestLiveViewerWSUncompressed`). A
  viewer joining got its own JSON copy of every unsaved buffer, built under the hub's lock (a
  crowd reconnecting after a restart: one 8 MiB copy each); the encoded buffer is now built once
  per change and shared, and buffers.json (read by every long-poll / Discord viewer on every
  keystroke) is built once per change (`TestLiveViewersShareBuffers`).
- **Hashing on every keystroke.** Deciding whether a buffer equals the saved file hashed the whole
  buffer twice per edit under the hub's global lock (1.08 ms per keystroke on a 1 MB buffer). The
  manifest's file size is checked first; only a buffer of the right size is hashed (0.057 ms,
  `BenchmarkLiveEditBigBuffer`). The manifest is also read from the database outside that lock.

## Viewer comments (2026-12-15)

### D210. The comment link format
- A viewer's comments are one link: `<viewer>#c=` + base64url(no padding) of a version byte
  (`0x01`) and a raw deflate stream of a small binary body (docs/PROTOCOL.md). Binary + deflate
  beat JSON + deflate by ~30% on realistic sets and gave room for excerpts within the budget.
  The version byte comes before the compression so a later format can change it too.
- Contents: the source (snapshot hash; or live session id + the manifest the viewer was on; or
  "discord", no fetchable source), the session title, the (unverified) author name, and per file
  the path, the blob sha256 and the comments (line, span, time as an offset from the oldest, text,
  excerpt). Times are seconds. The title is in the link so a gone session still says what it was.
- **Nothing on the server.** The fragment is never sent; no endpoint receives, stores or relays
  comments. Drafts are in the viewer's localStorage.
- **Budget: the whole URL ≤ 1,800 characters** (Discord's message limit is 2,000; leaves room for
  a sentence). The writer tries full excerpts (3 lines × 80 chars, tabs as 2 spaces, common indent
  removed, cut with "…"), then short (1 line × 48), then none; over that, the share dialog says to
  shorten or remove comments and disables Copy. Measured (real repo code, distinct notes, on
  `https://code.latecommit.com/session/`): 1 comment 313 chars; 3 comments in 1 file 595; 5 in 2
  files (live) 843; 8 in 3 files 1,082; 12 in 4 files 1,635; 20 in 4 files 1,369 (short
  excerpts → none); 10 long prose comments 1,869 (does not fit).
- Strict decoding, same in Go and TS: a payload cap (16,384 chars) and an inflate cap (65,536 B)
  checked while inflating; shortest-form varints; no bytes after the stream or the body; per-field
  limits; invalid UTF-8, controls, bidi controls and U+2028/9 refused (comment text may have tab
  and newline). The encoder runs the same validation, so it cannot write a link the decoder
  refuses. Both implementations are pinned to `internal/comments/testdata/fixtures.json`
  (6 valid sets byte-for-byte, 31 hostile payloads).

### D211. Commenting in the viewer
- Select lines on the line-number gutter: click, drag, shift-click; on touch, long-press (450 ms)
  then drag, or tap one number and then another. A bar then offers "Comment"; the composer is a
  plain textarea (at most 4,000 bytes; longer text is cut) with an optional name kept in localStorage
  (`codeshow.comments.name`), on this device only.
- Notes are CodeMirror block widgets under the commented lines, built with textContent only.
  Drafts can be edited and deleted in place.
- Drafts: localStorage `codeshow.comments.v1:<s:hash | live:id | discord:id>`, pruned after 30
  days; they survive reloads and move with a live session when it ends (frozen link). The header
  button reads "Comment" / "Comments N".
- **Share clears the drafts.** Copy (or Web Share on phones) is the moment the link becomes the
  copy; keeping drafts after that made people send the same comments twice in testing. "Discard
  all" asks twice. A "Preview" opens the link in a new tab.
- Comments are anchored to saved files only. While a file shows unsaved live text the gutter is
  not selectable: a sha256 of text that was never saved cannot be verified.

### D212. Opening a link: rendering and verification
- `#c=` loads a separate chunk (`commentpage.ts`): a banner "Comments by <name> (name not
  verified) · written by a viewer", the source, prev/next (buttons; keys n/j, p/k), a chip per
  file with its status, and each file with its comments in place.
- Each file is verified: a manifest whose bytes hash to its id must list the path at that sha256,
  and the blob must hash to it ("Verified" badge). Manifests tried: the snapshot; for live links
  the link's manifest, then live.json's `final` and `manifest` (servers keep only the last 3 live
  manifests, so an older link would otherwise read "gone" while the code is still there).
- Otherwise the excerpts are shown, labelled "from the link, not checked", with why: gone (404),
  taken down (451), changed (the path now has another sha), tampered (the bytes do not match),
  unavailable (network), discord.
- **Strict inflate in TS.** DecompressionStream('deflate-raw') accepted data after the end of the
  stream where Go's flate refused it, so the two disagreed on hostile fixtures. The viewer decodes
  with its own small inflate (`viewer/src/inflate.ts`, ~200 lines, stops at the cap). Encoding
  still uses CompressionStream.

### D213. Neovim and the CLI
- `codeshow comments [--json] [--dir DIR] <link | ->` decodes a link, compares each file in DIR
  (default: the project root of the current folder) with the commented sha256, and places the
  comments: exact (same file), moved (the excerpt was found elsewhere: nearest match wins; a "…"
  ending matches as a prefix), guess (not found: the original line, said so). Paths that leave DIR
  (including through symlinks) and files over 16 MB count as missing.
- `:Codeshow open <link>` runs it with the link on stdin (not argv) and shows the comments as
  diagnostics in namespace `codeshow_comments` (INFO, a 💬 sign and virtual text, the whole text
  in the float) and the quickfix list. A changed file gives a warning naming it and the count of
  moved/not found; missing files are listed. `:Codeshow comments [list|clear]`.
- Decoding is in Go only (no Lua inflate): one decoder fewer to keep identical. Without the
  program, the command says it needs it.

### D214. The Discord Activity
- The Activity gets the same UI. Discord sessions are not public (D126), so its links point at
  the relay's public viewer (api/config `viewer` = PublicURL; https or localhost only) and are
  kind `discord`: excerpts only, no session id. Copy worked in the fake Discord frame (Chromium);
  the dialog falls back to "select it yourself" when the clipboard is blocked. Web Share is hidden
  in the Activity (its frame has no web-share permission). Untested in the real Discord client.

### D215. GET /api/v1/sessions names the key
- Sessions record the key that created them (`sessions.key_id`, schema 7, nullable). The list adds
  `key_name` and `key_prefix` for those; throwaway, anonymous and older sessions have none. A revoked
  key still names its sessions. `TestSessionListNamesKey`.

### D216. Landing page
- A section "Viewers can send you annotated code" with a real link built at site build time from
  the sample snapshot (3 comments in 2 files by "sam_from_chat", 839 characters on
  code.latecommit.com) and rendered in a lazy embedded viewer (`#cdemo`). The build uses the
  viewer's own encoder, so the example cannot drift from the format. The publish/site forward
  script carries `c=` along with `s=` (both copies kept identical).

### D217. Caddy: /park/*
- deploy/site/Caddyfile proxies `/park/*` to 127.0.0.1:7790 before the catch-all. The deploy test
  checks it is not a codeshow route, comes before the catch-all, and is in the root-path check.

### D218. Review fixes (independent review of the comments branch)
- **TS and Go disagreed on deflate.** The viewer's inflate accepted incomplete Huffman codes that
  Go's compress/flate refuses, so a hand-made link could open in the browser and fail in
  `codeshow comments`. The viewer now refuses them the same way (the fixed distance code, 30 of
  32, stays allowed). Three such streams are in the shared hostile fixtures; 200,000 mutated
  streams give the same answer on both sides.
- **Two versions of one file broke Share.** On a live session, a comment, a save by the
  streamer, and another comment on the same file left drafts for one path at two hashes; the link
  must list a path once, so building it threw and the dialog stayed empty. The link now takes the
  newest version (latest comment, then the later draft); the dialog says how many comments on an
  older version are left out, and Copy/Share keeps those as drafts. The format is unchanged.
- **"Verified" with a borrowed name.** Anyone who can share code on the server can make a link to
  their own snapshot that verifies. The link's title was shown as if it were the snapshot's. The
  verified status now names the snapshot by its manifest title and id, the source line says
  "(named … in the link)", and a different link title is called out. Fallback excerpts are labelled
  "Code excerpt from the link (not verified)".
- **U+061C** (Arabic letter mark), a bidi control, is refused like the others, on both sides.

### D219. Landing page: the four commands first, then a guided setup
- **"Every day: four commands"** comes right after the hero: `:Codeshow start`, `:Codeshow share
  <file or folder>`, `:Codeshow link`, `:Codeshow history`, each with Copy and one line. The share
  button copies `:Codeshow share ` (the placeholder is not copied). One small line under it names
  `:Codeshow stop` and says lowercase `:codeshow` works (plugin/codeshow.lua's abbreviation).
- **"How it works" is a guide**: one step at a time, Back / Next ("Next: <step>"), "Step N of 6:
  <title>" in a polite live region, 7 dots (4½ is its own step), Start over. Focus moves to the
  step heading (h3, tabindex -1). The answers and step are kept in sessionStorage
  (`codeshow-guide`). Each step change replaces the address's hash with the step's id, so a copied
  address opens the same step. Without JavaScript every step and every branch is shown; the
  questions and the Back/Next bar are `hidden` until the script shows them.
- **Install** asks "Your system": macOS, Ubuntu or Debian, Fedora, Something else. It is
  preselected from the user agent (Fedora/Ubuntu/Debian named in it, Windows → something else, other
  Linux → Ubuntu or Debian, phones and the rest → macOS). A build with `installCmd`
  (code.latecommit.com) has no question: the one installer command is the step, as before, inside
  the same install markers.
- **Set up: "What's your setup?"** The choices follow `codeshow setup`'s server screen
  (internal/setup/wizard.go): "Use a server address" covers both "someone gave me an address and a
  key" and "I run my own server", which differ only in what comes before setup (`codeshow serve`,
  `codeshow keys new`). "Run one on this computer" is "Just try it on this computer" (only you can
  open the links). The hosted choice ("Use a server address" + "Sign in with your browser") appears
  only when the site config has `"hostedServer": "https://…"`. Neither site.config.json nor
  code.latecommit.com.json has one, so neither shows it today. Discord is not a choice of its own:
  it needs a relay address from an operator, so one small line links docs/DISCORD.md. "What to
  share" is common to all and shown after any answer. Frames: the single-user run's server,
  address, key-pasted and key-saved screens; the hosted run's server and browser-key screens for
  the hosted branch; the single-user run's share tree, home refusal and summary for everyone. There
  are no frames for "on this computer"; it is described in text.
- Review fix: setup's **Snapshots** screen ("Keep a snapshot after the stream?") sits between Key
  and What to share for every server choice except Discord and no-key, so the common tail is
  "snapshots and what to share", its screen first. Step 5 and the everyday `:Codeshow stop` line
  say that throwaway sessions are deleted instead of frozen. The "given" branch notes the two key
  alternatives setup may offer there (No key on servers that allow it; browser sign-in on hosted).
- The steps' facts are unchanged, only shorter; "Archive" is now "Stop and archive", "Add a file"
  is "Add files".
- **Nav on narrow phones** (it already wrapped at 320 px after "Late Commit" was added): below
  480 px "Late Commit" is left to the footer; below 360 px "How it works" goes too, as before.
- Tests (site/test/e2e.mjs): the four commands and their copy buttons, the guide in every browser
  and phone (Next/Back/progress/focus, each system's command, each setup answer's instructions,
  memory across reload, Start over, "Get started", deep links landing below the sticky header,
  44 px targets on phones), and once each: no JavaScript, keyboard only, user-agent preselection,
  clipboard contents, a scratch build with `hostedServer`, axe on every step and setup answer, and
  320 px over every step and branch. A deep link scrolls instantly, not smoothly, and again on
  `load` unless the reader has scrolled (fonts and the hero moved it on Pixel 7).
