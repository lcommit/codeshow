# Security

What codeshow protects, how, and what has been tested. Design reasons are in DECISIONS.md (the
D-numbers below).

## Reporting a vulnerability

Please do not open a public issue. Email the maintainer listed on the repository's GitHub page,
or use GitHub's private vulnerability reporting for the repository. Operators of hosted servers
should put their own contact on their terms page.

## What codeshow is for, and what it is not

codeshow publishes code you choose to show. **Everything you share is public to anyone who has
the link**:
- live session ids are 128 random bits;
- snapshot ids are the sha256 of their manifest;
- there are no private snapshots yet (D29).

The goal is that **only what you meant to share** leaves your machine, that nobody else can
change or take over what you share, and that viewers can tell if what they see was tampered with.

## Secret files stay on the laptop (D13)

- The plugin shares only:
  - files `git ls-files` lists (tracked, or untracked and not ignored);
  - minus `.git/`, `.env*`, `*.pem`, `*.key`, `id_*`, `secrets*`, `credentials*`, `.ssh/`,
    `.aws/`, `*.tfvars`, `.npmrc` and the other names in `:help codeshow-exclusions`;
  - minus symlinks, binaries, files over 1 MB, and any file containing a private key block.
- The **server enforces the same rules again**. Manifests naming excluded paths are refused
  (422), and every uploaded blob is checked for size, binary content and private key blocks
  before it is stored. A modified or buggy client cannot use the server to publish a `.env`.
- When the cursor is in a file that is not shared, viewers are told only "private file", never
  the file's name or position.
- Tested: `test/e2e/nvim-smoke.sh` and `test/e2e/full.mjs` (both modes) put `.env`, a `.key`, an
  `id_ed25519`, a private key hidden in `notes.txt`, gitignored output, `secrets.yaml`, a binary
  and a `.env.local` written from Neovim into the project. They then byte-search the whole
  server data directory for 15 unique marker strings from those files. None were found.

## Tokens in ordinary files: a warning, not a wall (D150–D154)

The rules above keep secret *files* home. A token written into an ordinary file
(`API_KEY = "sk-…"` in `config.py`) is not a secret file, so:
- Before the first upload (`:Codeshow start`, `--throwaway`, `:Codeshow discord`), the plugin
  searches what it is about to share for common token formats (one rule list in Go and Lua,
  `internal/secrets`, `lua/codeshow/secrets.lua`, kept in step by a test). Hits stop the start
  with "ARE YOU SURE YOU WANT TO GO LIVE?", the files, lines and kinds of token, and three
  choices: without these files (default), anyway, cancel. Nothing is sent before the answer.
- The matched value is never shown, logged, notified or stored: hits are a line and a rule
  name; "allowed" is remembered as sha256 fingerprints in memory, for the session.
- While live, a new token in a shared file holds that file back (viewers keep the version they
  had); `:Codeshow allow` shares it anyway. The exact bytes are checked again just before each
  upload, so no path (rescan, offline replay, reconnect, rename) uploads an unallowed hit.
- No UI attached: held back without asking. `secret_check = "off"` must be set explicitly.
- The server does **not** refuse tokens, because "Go live anyway" is the streamer's call. It keeps
  refusing never-shared names and private keys.
- Tested: `go test ./test/plugin -run Secret` (real Neovim and server; the server's data and log
  are byte-searched for every held-back token), `internal/secrets` (Lua/Go parity on a shared
  fixture and 400 random inputs).

What is still shared, so the claims stay true:
- a password, or a token in a format codeshow doesn't know;
- a file git tracks even though `.gitignore` lists it (git ignores only untracked files);
- anything in a folder outside git that the built-in names don't cover (no `.gitignore` there).

## Keys (D15, D16, D34)

- **Format and storage:** `cs_live_` + 256 random bits. Only **sha256(key)** is stored. Lookup is
  by that hash, followed by a constant-time compare. Humans only ever see a 14-character prefix.
- **Shown once:** in the dashboard on the creation or rotation page (`Cache-Control: no-store`),
  or on stdout from the CLI. The first-run admin key is printed once to a terminal, or else
  written to a 0600 file, never to a service log.
- **Never in URLs, logs or argv:**
  - the API takes keys only in the `Authorization` header;
  - request logs hold method, path, status and duration, never query strings or headers;
  - the plugin hands the key to curl through a 0600 header file (`-H @file`) in Neovim's
    private temp dir, because other local users can read command lines. The file is written
    per request and deleted when curl exits, so it does not outlive a killed Neovim (D38);
  - `:Codeshow status` and `:checkhealth` print only the prefix.
- **Lifecycle:**
  - Expiry is optional. Revocation takes effect on the next request: there is no cache, and every
    request checks the database.
  - Rotation mints a new key with the same name, scopes and lifetime, and revokes the old key in
    the same transaction.
  - Suspending an account stops all of its keys.
  - The server says *why* a key was refused (revoked, expired, account suspended). Only the
    holder of that token can learn it, and the plugin shows it.
- **Scopes:** `push-live` (stream) and `read-private` (read your own account's sessions and usage
  through the API, no writes).
- Tested:
  - `TestGitHubSignupKeysLifecycle`: hash-only storage (the database files are byte-searched for
    the token), rotation, revocation, expiry with a moved clock, the key never in the log.
  - `TestReadPrivateScope`.
  - The e2e runs, in both modes: a key is revoked while its Neovim session is live (from the
    dashboard in hosted mode, from the CLI in single-user mode). The plugin noticed on the next
    save (about 1.1 s), reported `the server rejected key cs_live_xxxxxx… (key has been
    revoked)`, and stopped sending. The post-revoke edit never reached the server.

## Setup and sign-in (D41–D44)

- **Browser sign-in** (`codeshow setup` / `codeshow login` against a hosted server) uses a
  loopback listener on 127.0.0.1 with a random state and a PKCE verifier. The browser only ever
  carries a one-time code (hashed, 5 minutes, burnt on its first use whatever the outcome); the
  key comes back in a direct HTTPS response to the CLI. A wrong state or a foreign Host header is
  refused and the CLI keeps waiting. The fallback address shown in the terminal is a short
  `http://127.0.0.1:<port>/go/<random>` redirect to the authorize URL (exact Host only; D62).
  Tested in `internal/web/cli_test.go`; end to end with a real browser in `test/e2e/onboarding`.
- **Typing, pasting or reading a key** shows nothing: no characters, dots or length. A key read
  from the clipboard is cleared from it at once. A pasted key is cleared from the clipboard
  too, if the clipboard still holds exactly that key (review fix). Clipboard *history* managers
  (Klipper, GNOME/macOS clipboard history apps) may keep a copy; codeshow cannot clear those. Only a key the server accepts is saved, to the
  0600 key file. Only `cs_live_ab…` is ever displayed. The pty tests byte-search the whole
  terminal output for the key.
- **Screen-sharing caution** is always shown before the key step, and becomes a red warning
  naming what was detected (OBS, a recording, Zoom sharing, a PipeWire screen-cast…). Detection
  is best effort (D43); the caution is shown regardless.
- **No terminal queries:** nothing sends OSC 11/DSR/DA queries whose answers could leak into
  input fields (D44); the pty tests check every byte.
- **Neovim config edits** add one guarded line, after showing a diff and making a backup, only
  on confirm, never twice, and never in configs run by a plugin manager (D46).

## Files you did not choose (D49, D50)

- Files outside your chosen folders/files are not uploaded and **not named** to the server. In
  such a file the cursor update is `{"private": true}` only; the server stores nothing else.
- `:Codeshow share` cannot override the never-shared rules or .gitignore; it says why.
- Starting in a sub-folder of a configured project keeps that project's choices, and starting
  in a folder that contains configured projects applies their choices to their files (review
  fix: the plugin used to drop the choices and share everything in the sub-folder).
- Without git installed, `:Codeshow share` refuses files in a folder with `.git`/`.gitignore`
  (it cannot check .gitignore).
- The home folder, folders above it and filesystem roots are refused as projects, in the setup
  screens and in the plugin (also through symlinks).
- Tested in `test/plugin/onboarding.lua`: everything sent to the (stubbed) server is searched for
  the private files' names and content markers.

## Hosted accounts and browser sessions (D24–D27)

- **Sign-in:** GitHub OAuth (account keyed by the numeric GitHub id; `read:user` only; the token
  is used once and not stored) or email magic links.
- **OAuth state** is random, stored hashed for 10 minutes, single use, **and** bound to the
  browser with a cookie. Login CSRF, replay and forged states are refused
  (`TestOAuthStateIsBoundAndSingleUse`).
- **Magic links:**
  - single use (atomic; `TestLoginTokenSingleUseUnderRace`), 15 minutes, token stored hashed;
  - opening the link shows a confirm button, and only that POST uses the token, so mail scanners
    can't burn it;
  - the answer is the same whether or not an address has an account (no enumeration;
    `TestSignupClosedNoEnumeration`);
  - limited per IP and per address;
  - addresses are strictly parsed and mail headers can't be injected.
- **Browser session cookie:**
  - a random 256-bit token, stored hashed;
  - HttpOnly and SameSite=Lax; over https it is also Secure with a `__Host-`/`__Secure-` prefix;
  - each sign-in issues a fresh token, and sign-out deletes it on the server.
- **CSRF:**
  - every form POST needs a token (per session, or a double-submit cookie before sign-in),
    compared in constant time;
  - POSTs with a foreign `Origin` or `Sec-Fetch-Site: cross-site` are refused as well
    (`TestCSRFAndOrigin`).
- **Pages:** no JavaScript, `Content-Security-Policy: default-src 'none'` (one hashed style),
  `frame-ancestors 'none'`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`, `no-store`,
  HSTS over https.

## Tenant isolation (D28)

- **The API:** every ingest call checks that the session belongs to the key's account. Other
  accounts' sessions get **404**, the same as a session that doesn't exist.
- **The dashboard:** every action (revoke, rotate, end, delete) is scoped to the signed-in
  account, and other accounts' ids get 404.
- **Blobs are owned per account.** The "which blobs are missing?" answer and the "is every file
  in this manifest uploaded?" check only consider what *this* account uploaded. So:
  - the server is not an oracle for whether anyone else has stored some content;
  - an account cannot put a hash it has never uploaded into its own snapshot and so read someone
    else's file.
  The bytes are always required (proof of possession), even when the file already exists on
  disk.
- **Deleting** an account or session removes only that account's data. Shared files stay for the
  other accounts that own them.
- Tested:
  - `TestTenantIsolation`, `TestDeleteSessionReclaimsStorage`.
  - In the hosted e2e, two accounts sign up through the real web UI (GitHub, email). Account B's
    key gets 404 on every write to A's live session. B's session list and dashboard show nothing
    of A. B's missing-blobs answer does not reveal A's content, and B cannot reference A's file.
    B's signed-in browser gets 404 trying to revoke A's key or delete A's session. A is
    unaffected throughout.

## Throwaway sessions (D77–D86)

A throwaway session is deleted when it ends (stop, Neovim quitting, idle timeout, maximum
length, operator). **Deletion is real:**
- In one transaction: the session row (its cursor included), its manifests and their blob
  lists, the push token, and (anonymous) the session's own account and its blob ownership; for a
  keyed session, the account's ownership of every blob that no other manifest of that account
  uses. Then every blob file no account owns is removed from disk at once (not at the next GC).
- Blob files are shared between accounts (content-addressed), and the per-account ownership rows
  are the reference count. A blob a permanent snapshot (or anyone else) still uses survives; a
  blob only the throwaway session used is gone with it.
- The database runs with `secure_delete` (deleted rows are overwritten, not left in free pages)
  and the write-ahead log is checkpointed and truncated after each deletion, so the content is
  not left in the database files either.
- It is never frozen, never listed as a snapshot, and `codeshow publish` refuses it. Its
  manifests and blobs are served `Cache-Control: no-store`, so browsers and proxies keep no copy.
- After the end, every link of it answers **404, byte for byte the same as a link that never
  existed**; viewers that were watching are told it ended (nothing else), and the viewer shows the
  same "This stream's code session has ended" page in both cases.
- Tested: `TestThrowawayDeletionLeavesNothing` (walks the data directory and counts every table
  before and after; byte-searches the database, WAL and blob files for the content, paths,
  title and session id), `TestThrowawayDedupSafety`, `TestThrowawayViewerEnd`,
  `TestThrowawayPushRacesDelete`, and the viewer's Playwright run (`viewer/test/e2e-throwaway.mjs`:
  after the end, 46 manifest/blob/live URLs answer 404 and the dead link's page equals a
  never-existing one).

### Anonymous throwaway sessions: threat model

When an operator sets `[throwaway] anonymous = true`, anyone can push code to the server without
an account. What that allows and what stops abuse:
- **Credential:** `POST /api/v1/throwaway` returns a push token `cs_tmp_` + 256 random bits,
  stored only as sha256 and compared in constant time. It is **not a key and not an account**:
  it carries one scope that works only on the 7 push endpoints, only for its own session (any
  other session id → 404, any other endpoint → 403), and it dies with the session (401). It
  cannot list, read private data, or touch any other session. Tested in
  `TestThrowawayTokenScope` (token A cannot push to, end, delete or reference B's content, gets
  403 on whoami/usage/sessions, is not in any file of the data directory or the log).
- **Isolation:** each anonymous session runs as its own anonymous account, so every per-account
  rule applies: the missing-blob answer and the manifest check only know its own uploads (no
  content oracle, no reading another tenant's file by hash).
- **The plugin** keeps the anonymous token in memory only: never on disk, in argv or in messages;
  Neovim restarting means a new session. It never starts a new anonymous session by itself when
  the server has ended one; it says so and asks.
- **Abuse limits** (all configurable, all tested in `TestThrowawayAnonymousLimits` and
  `TestThrowawayGlobalCaps`): 1 live and 3 new sessions per client address per hour; 2000 files,
  20 MiB per project and 256 KiB per file; 5 requests/s per session; 100 viewers per session; 20
  live anonymous sessions and 500 MiB server-wide (new ones refused with a clear message). Every
  server-side content rule (secrets, keys, binaries) applies as for keyed sessions.
- **Client addresses** are kept only as an HMAC with a random per-server secret, only while the
  session lives plus an hour. `X-Forwarded-For` is believed only from `trusted_proxies`. A public
  IPv6 address counts as its /64 (D93).
- **Moderation:** the viewer's Report link works for throwaway sessions (on single-user servers
  too when `public_url` is set: only `/abuse` and `/terms` are served there). A takedown deletes
  the session at once; `codeshow admin throwaway list|end` and the hosted admin page list and end
  them.
- **What it does not stop:** someone streaming content they should not, for up to the idle
  timeout / maximum length, to whoever has the 128-bit link; a botnet with many addresses filling
  the server-wide caps (that is what the caps are for: other anonymous users are refused, keyed
  users are not affected). Operators should only enable it with a reachable report path and
  their own terms.

## Discord mode (D120–D136)

With `[discord] enabled = true` the server is also a relay for the codeshow Discord Activity
(docs/DISCORD.md). What it adds and how it is held in:
- **Who is who comes from Discord only.** A Discord user id is read from `GET /users/@me` with the
  user's own access token, at the Activity's code exchange and at the CLI sign-in; no request
  field is ever taken as a user id (unknown fields are a 400). Whether someone is in an Activity
  instance is asked of Discord with the app's bot token (cached ≤ 10 s; fresh at every bind).
- **Only the streamer binds.** A session is visible in an instance only after the streamer's own
  Activity bound it there, and only their own live sessions can be bound (`TestBindOnlyByStreamer`).
  Instances are isolated from each other (`TestInstanceIsolation`).
- **Not on the web.** Discord sessions are 404 on `/live/…` and `/snapshots/…` on every listener;
  through `/discord/live/…` only with an Activity token for an instance the session is bound to
  (D126). There is no link.
- **Tokens.** `cs_dsc_` (the streamer's push token, 30 days, revocable) works only on the relay's
  ingest, only for throwaway Discord sessions; `cs_act_` (the Activity's, 1 hour) only on the
  Activity API and bound reads. Both are 256-bit random, stored hashed, never in a URL. The relay's
  ingest refuses every other token and the server's own API refuses these (`TestTokenScopeAndIsolation`).
  The plugin hands the Discord token to curl from memory; it exists on disk only in its 0600
  file (`TestPluginDiscord` byte-searches the scratch home, temp dir, Neovim's output and the
  server log).
- **Sign-in** (D124): the relay's redirect only, PKCE S256 on both legs (relay↔Discord and
  CLI↔relay), the flow bound to the browser by an HttpOnly cookie and consumed once, one-time
  codes that burn on any outcome (`TestCLISignIn`). Discord's client secret and bot token come only
  from 0600 files or the environment, never from config.toml, and go only to Discord.
- **Exposure** (D127): the public listener serves only `/discord/…` and `/healthz` (default
  `public_only`); turning it on goes only through `codeshow live`'s review, whose preflight
  refuses a target that serves anything else (`TestPublicListenerAllowlist`, `TestDiscordReview*`).
- **Limits and lifetime** (D129, D130): per Discord user and per address, server-wide caps shared
  with anonymous sessions, per-user Activity API rate limits (the proxy hides addresses);
  sessions deleted on stop, idle, or 24 h after the start at the latest, with the throwaway
  deletion guarantees above. Reports from the Activity and `codeshow admin discord end` take a
  session down at once. `codeshow admin discord ban <id>` stops a Discord user from publishing at
  all: their tokens and sessions go, and every new sign-in is refused (D137).
- **What it does not stop:** anyone with a Discord account can sign in and stream code to the
  members of a voice channel they are in, within the limits, for up to 24 h; a viewer can copy
  what they saw. Discord's proxy signatures are not verified (D136); the relay relies on its own
  tokens instead.

## Serving user content safely

- **Addressing and paths:** blobs are addressed only by a validated 64-hex sha256, and file names
  on disk are built only from that hash, so path traversal is impossible. Manifest paths are
  validated: relative, no `..`, no empty segments, no duplicates.
- **Blob responses** carry `Content-Security-Policy: sandbox`, `X-Content-Type-Options: nosniff`
  and `Content-Disposition: attachment`. An uploaded HTML or SVG file can never run on the
  viewer's origin.
- **A blob is served only through a manifest that lists it.** Knowing a hash is not enough to
  read it.
- **The viewer verifies everything:**
  - the manifest's sha256 must equal the id in the link;
  - each file's sha256 is checked when opened;
  - live manifests are verified the same way.
  Nothing is rendered before its check passes. A tampered file shows "Verification failed" and
  none of its bytes; a tampered live update is not shown and the last verified version stays,
  with an error banner. A server or proxy cannot change what a viewer sees without the viewer
  showing an error. Tested: `viewer/test/unit/verify.test.ts` and `live.test.ts`, a tampering
  proxy in `viewer/test/e2e.mjs` (all browsers and devices), and the wrong-hash link in the
  Neovim e2e runs.
- **No HTML from data:** titles, file names and contents are only ever set as text (or given to
  CodeMirror as a document). The e2e test uses a title and a file name containing
  `<img src=x onerror=…>` and checks that they render as text.
- **Content-Security-Policy (D69)** on the viewer, as a header and in a `<meta>` tag (for GitHub
  Pages): scripts only from the bundle, fetches only to the same origin, no plugins, forms or
  `<base>`. Inline styles are allowed because CodeMirror injects its theme at run time.
- **Read-only, same origin:** the viewer can only read; it has no save or upload path, and every
  URL is relative to its own folder (or, on Pages, to the folder `site.json` names with `data`,
  which may only be `./`/`../` steps on the same origin, D139). The e2e runs assert zero requests
  to other hosts.
- **Landing page (D138):** static, no third-party requests (self-hosted fonts; `site/test/e2e.mjs`
  asserts it), CSP `default-src 'none'` with scripts from the page's folder plus one hashed inline
  forwarder; the embedded viewer is a same-origin iframe of the same bundle.

## Abuse handling (D31, D32)

- Reports come from the viewer's Report link or `/abuse`, with CSRF protection and a per-IP limit.
- **Takedown** answers HTTP 451 on every read of the session (live, events, manifest, blobs) and
  refuses pushes. Viewers waiting on a live session are told at once, or within about 2 s when
  the takedown came from the admin CLI.
- Manifests are revalidated on every load (`no-cache` + ETag), so a takedown or deletion also
  reaches browsers that viewed the snapshot before. The hosted e2e found this; before the fix,
  cached manifests outlived a takedown.
- Tested: `TestTakedownAbuseAndAdmin`, `TestTakedownFromAnotherProcessReachesViewers`, and the
  hosted e2e (report → admin login link → takedown → 451 page → CLI restore).

## Limits (D30)

- Per-key and per-IP request rates.
- Per-account storage, live sessions and keys; per-project files and bytes.
- Viewers per live session.
- Sign-in attempts per IP and signups per hour.
- `X-Forwarded-For` is believed only from `trusted_proxies`, and then the right-most untrusted
  hop is used.

Tested: `TestQuotasAndRateLimits`, `TestIPRateLimitAndSignupCap`, `TestAuthRateLimit`,
`TestViewerCap`, `TestClientIP`.

## Publishing is gated (D19)

Nothing becomes public by accident. The only public paths are:
- the server you run and its `public_url`;
- `codeshow publish` (GitHub Pages);
- `codeshow live` (tailscale funnel of the read-only listener).

The last two need a full-screen review with a checklist and a confirm. They have no bypass flag
and refuse without a terminal. Tested with pty-driven tests against a local bare repo and a stub
`tailscale`.

## Known limitations

- **No private snapshots.** All links are public-by-link (D29).
- **A magic-link token is in a URL** (inherent to magic links). It is single-use, expires in 15
  minutes, the page sends no referrer, and the token is not logged.
- **GitHub and email identities are separate accounts;** there is no linking (D24).
- **Limits live in one process.** Rate limits and viewer counts are in memory, so run one
  instance per data directory.
- **Pages exports are beyond a takedown.** A snapshot exported to GitHub Pages is a static copy
  the server cannot take down.
- **The terms page is a placeholder** (it mentions anonymous throwaway sessions; operators who
  enable them should write their own).
- **Viewers can copy what they saw.** Deleting a throwaway session cannot recall what a viewer
  already downloaded or screenshotted while it was live.
- **Unsharing cannot recall.** `:Codeshow unshare` removes a file from the live view, but viewers
  who already opened it may have a copy, and earlier live manifests reference it until the
  session ends.
- **Token detection knows formats, not secrets.** Passwords, connection strings and unknown token
  formats are not found; tracked-but-gitignored files and non-git folders are shared by the
  rules above (D150).
- **Capture detection has blind spots** (browser-tab screen sharing, renamed tools, capture
  cards; D43). The caution is shown anyway.
- **Browser sign-in on a shared computer.** Another local user can read the authorize URL
  (state and challenge) from the process list while the browser opens. That user could approve
  it with *their* account and race the real browser to the loopback listener, so the CLI would
  get a key to the attacker's account (the streamer's code would then stream there). It cannot
  get the streamer's key. Single-user laptops are not affected; on shared machines, check the
  key name/account in the dashboard, or paste a key instead.
- **A key pasted into the wrong field shows.** The key screen never echoes; the server address
  field (an ordinary text field) would.
- **Not tested on Windows or Linux hosts** for the plugin. It avoids OS-specific tools, and the
  binaries cross-compile.
