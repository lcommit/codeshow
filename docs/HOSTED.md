# Running a hosted codeshow server

`codeshow serve --hosted` runs codeshow for other people. They sign up, create their own keys and
stream from their own Neovim. You get quotas, rate limits, an abuse queue and admin tools. It is
the same single binary and data directory as single-user mode (docs/SELF-HOSTING.md); this page
covers what hosting adds.

> Nothing about this has been deployed publicly. Before you do, read docs/SECURITY.md and replace
> the placeholder terms page (see "Terms" below).

## What you need

- A domain with TLS in front of the server: Caddy, nginx, a Cloudflare tunnel or similar. codeshow
  speaks plain HTTP on `127.0.0.1:7773`. A sub-path (`https://example.com/codeshow/`) works if
  the proxy strips the prefix.
- `public_url` set to the address people use. Hosted mode refuses to start without it: OAuth
  redirects and email links must be absolute.
- At least one sign-in method: a **GitHub OAuth app** and/or **SMTP** for email links. With
  neither, signup is off and you create accounts by hand (below).
- A backup plan for the data directory (below).

Start from [`deploy/hosted.example.toml`](../deploy/hosted.example.toml):

```sh
sudo install -d -m 700 -o codeshow /var/lib/codeshow /etc/codeshow
sudo install -m 600 -o codeshow deploy/hosted.example.toml /etc/codeshow/server.toml   # then edit it
codeshow serve --config /etc/codeshow/server.toml        # or --hosted --public-url … with flags
```

The systemd sample (`deploy/systemd/codeshow.service`) works the same way: change `ExecStart` to
`codeshow serve --config /etc/codeshow/server.toml`. With Docker, arguments after the image name
are appended to `codeshow serve`:

```sh
docker run -d -p 127.0.0.1:7773:7773 -v codeshow-data:/data -v /etc/codeshow:/config:ro \
  codeshow --hosted --config /config/server.toml
```

The image already passes `--listen 0.0.0.0:7773 --data /data` (flags override the config file). In
Docker, **set `trusted_proxies` to your proxy's address**
(e.g. the Docker bridge `172.17.0.1/32`). Otherwise per-IP limits see the proxy's address for
everyone, and all users share one bucket.

## GitHub sign-in

1. GitHub → Settings → Developer settings → **OAuth Apps** → New OAuth App (or create it in an
   organisation).
   - Homepage URL: your `public_url`.
   - Authorization callback URL: `public_url` + `auth/github/callback`, e.g.
     `https://codeshow.example.com/auth/github/callback`.
2. Copy the client id into `[auth.github] client_id`.
3. Generate a client secret. Put it in a 0600 file (`client_secret_file`), or in the
   `CODESHOW_GITHUB_CLIENT_SECRET` environment variable. Avoid putting it in the config file
   itself.

codeshow asks only for the `read:user` scope. It uses the GitHub token once to read the user's
id and login, then forgets it. Accounts are keyed by the GitHub user id, so renaming a GitHub
login keeps the same account. GitHub Enterprise: set `authorize_url`, `token_url` and `api_url`.

## Email sign-in (magic links)

```toml
[auth.email]
from = "codeshow <noreply@codeshow.example.com>"
smtp_host = "smtp.example.com"
smtp_port = 587                 # STARTTLS; 465 = implicit TLS
smtp_user = "codeshow"
smtp_password_file = "/etc/codeshow/smtp-password"   # or $CODESHOW_SMTP_PASSWORD
```

- Any transactional mail provider works (SES, Postmark, Mailgun, your own relay).
- codeshow refuses to send credentials to a server that does not offer TLS.
- Set up SPF/DKIM for the `from` domain, or links land in spam.
- Links work once and expire after `link_ttl` (15 min).
- Each address gets at most 5 links an hour, and sign-in attempts are limited per IP.

To try email sign-in without sending anything, set `capture_dir = "/some/dir"`: each mail is
written there as a `.eml` file. The tests use this.

## Signup, admins, accounts by hand

- Signup is **open** when a sign-in method is configured. To make it invite-only, set
  `[auth] signup = false`; then only existing accounts can sign in.
- On first start the server creates **account 1 (`admin`)** and its key, which it prints once or
  writes to `<data>/initial-key`. To use the admin pages, run:

  ```sh
  codeshow admin login-link admin      # prints a one-time sign-in URL (15 min)
  ```

  Or make your own GitHub account an admin with `[auth] admins = ["github-id:12345678"]`
  (your numeric id: `curl -s https://api.github.com/users/YOUR-LOGIN | grep '"id"'`; logins are
  not accepted because a renamed login can be registered by someone else), applied at sign-in,
  or with `codeshow admin role <user> admin`.
- Accounts without self-service signup:

  ```sh
  codeshow admin users add --name alice --email alice@example.com
  codeshow admin keys new alice --name laptop --expires 2160h     # prints the key once
  codeshow admin login-link alice                                  # if they should use the dashboard
  ```

`codeshow admin` works directly on the data directory (use the same `--config`). A running server
picks up changes within about 2 seconds, so you don't need to restart it.

## What users get

- **Dashboard:**
  - their usage against the limits;
  - their keys: create (name, expiry 7/30/90/365 days or never, scopes) with the key shown once,
    list with prefix, created, last used, expiry and status, rotate, revoke;
  - their sessions and frozen snapshots: links, end, delete;
  - account deletion, which removes everything.
- **Key scopes:** `push-live` streams from Neovim. `read-private` reads their own sessions and
  usage through the API and cannot push.
- **Links** are public to anyone who has them. Live ids are 128 random bits and snapshot ids are
  sha256 hashes. Private snapshots are not implemented (DECISIONS D29).

## Limits

Set in `[limits]` (see the sample). 0 means the hosted default and -1 means unlimited.
Per-account overrides:

```sh
codeshow admin quota alice --storage 2GB --live-sessions 5     # show: codeshow admin quota alice
```

| limit | hosted default |
|---|---|
| storage per account (uploaded files) | 500 MB |
| concurrent live sessions per account | 3 |
| active keys per account | 20 |
| files / bytes per project | 20000 / 200 MB (`max_files`, `max_bytes`); 1 MB per file |
| waiting viewers per live session | 300 |
| requests per key | 20/s, burst 200 |
| API/live/snapshot requests per client IP | 50/s, burst 1000 |
| sign-in and report attempts per IP | 20/hour |
| new accounts, whole server | 30/hour |

What a user sees when they hit one:
- **Rate limits** (429 with `Retry-After`): the plugin shows `throttled` and retries; nothing is
  lost.
- **Quotas** (storage, sessions, size): the session stops with the server's message, for example
  "storage quota exceeded (… of … bytes used); delete old sessions in the dashboard".

Storage is reclaimed by garbage collection every 10 minutes and right after deletions; run it now
with `codeshow admin gc`. Files are stored once on disk even if several accounts upload the same
content, but each account is charged for what it uploaded.

### Throwaway sessions

Signed-in users can always start throwaway sessions (deleted when they end; counted against
their own quotas while they live). **Anonymous** throwaway sessions (no account, no key) are off
unless you set `[throwaway] anonymous = true`. Their limits (all configurable; -1 = unlimited):

```toml
[throwaway]
anonymous = true               # default false: only key holders can start throwaway sessions
idle_timeout = "30m"           # deleted after this long without a push (keyed ones too)
max_duration = "12h"           # deleted this long after it started, whatever happens (keyed ones too)
sessions_per_ip_per_hour = 3   # anonymous sessions a client address may start per hour
concurrent_per_ip = 1          # live anonymous sessions per client address
max_files = 2000               # per anonymous project
max_bytes = 20971520           # 20 MiB per anonymous project
max_file_size = 262144         # 256 KiB per file in anonymous sessions
push_rate = 5                  # requests/s per anonymous session (burst 10x)
max_viewers = 100              # waiting viewers per anonymous session
max_sessions = 20              # live anonymous sessions, whole server
max_total_bytes = 524288000    # 500 MiB held by anonymous sessions, whole server
```

- `idle_timeout` and `max_duration` apply to every throwaway session, keyed ones too.
- Over a per-address limit the API answers 429 with `Retry-After`; when the server-wide caps are
  full, new anonymous sessions get 503 "this server has no room for more throwaway sessions
  right now", and uploads beyond `max_total_bytes` get 413.
- Client addresses are stored only as a keyed hash (HMAC with a per-server secret), and only
  while the session lives plus one hour. `trusted_proxies` decides whose `X-Forwarded-For` is
  believed, as for every other limit.
- Anonymous sessions are not accounts: they are not listed under accounts, do not count
  against `signups_per_hour`, and cannot sign in. The admin page has a **Throwaway sessions**
  table with an "End and delete" button; `codeshow admin throwaway list|end <id>` does the same.

## Moderation

- **Reports.** The viewer has a **Report** link in its header (in the file drawer on phones), and every page links to
  `/abuse`. Reports appear on `/admin` and in `codeshow admin reports`.
- **Takedown.** Use "Take down" on a report or the admin page, or
  `codeshow admin takedown <link|session|snapshot> --reason "…"`.
  - The session is ended if live.
  - Every link to it answers HTTP 451, and viewers see "taken down by the server operator"; open
    viewer tabs are told within seconds.
  - The owner sees "taken down (reason)" in the dashboard.
  - The data is kept until the owner or you delete it (`codeshow admin delete-session`).
  - `codeshow admin restore …` (or Restore on the admin page) undoes it.
  - Copies someone exported to GitHub Pages with `codeshow publish` are outside the server and a
    takedown cannot reach them.
  - **A throwaway session is deleted instead** (keyed or anonymous): nothing is kept for review,
    its links answer 404 like any unknown link, and open viewers see "This stream's code session
    has ended". The report itself stays in the reports list.
- **Suspend** an account (`codeshow admin suspend <user>` or the admin page). Its keys stop at
  once ("account is suspended"), its browser sessions end, and it cannot sign in. Its links keep
  working unless you take them down.
- **Delete** an account: `codeshow admin delete-user <user> --confirm <name>`.

Server-side exclusions apply to everyone: `.env*`, key files, private key blocks, binaries and
files over the size limit are refused even if a modified client sends them.

## Terms

`/terms` is a **placeholder** with a short acceptable-use list. Replace it with your own terms
and privacy notice before opening signup to the public. To change it, edit the `terms` template
in `internal/web/templates.go` and rebuild (there is no runtime override yet). It should say:
- who you are and how to reach you;
- what you store: account identity, keys as hashes, uploaded code, abuse reports (and, if you
  allow anonymous throwaway sessions, hashed client addresses for up to an hour);
- how long you keep it;
- how users delete it (account deletion in the dashboard removes everything).

## Backups

Everything is in the data directory: `codeshow.db` (SQLite, WAL mode) and `blobs/`.

- **Online:** `sqlite3 /var/lib/codeshow/codeshow.db ".backup /backup/codeshow.db"`, then copy
  `blobs/` (rsync, restic, …). Back up the database first: blobs are content-addressed and
  only ever added or garbage-collected, so a database backup with a newer blobs copy is
  consistent.
- **Offline:** stop the server and copy the directory.
- **Restore:** put both back, then start the server.

Losing the database loses accounts, keys and session lists. Losing `blobs/` makes snapshots
unreadable: the viewer refuses missing or mismatching files and does not show anything wrong.

## Upgrades

1. Back up (above).
2. Install the new binary and restart (`systemctl restart codeshow`).

Schema migrations run automatically at start (the schema version is in the `meta` table;
version 2 added accounts, blob ownership and moderation in phase 3). A migration runs in one
transaction, so it either completes or leaves the database as it was. Downgrading after a
migration is not supported: restore the backup instead.

Then check `GET /healthz` and `codeshow admin users`, and stream a short test session.

## Monitoring

- `GET /healthz` answers `ok`.
- The log (stderr) has one line per API/live request with method, path, status and duration.
  It never contains query strings, keys, cookies or magic-link tokens.
- It also logs sign-ins, key creation and revocation (by prefix), deletions, takedowns, abuse
  reports and GC runs.

## Scaling

codeshow is a single process using SQLite. Live state, rate limits and viewer counts are in
memory, so run **one instance** per data directory. A small VM comfortably serves hundreds of
concurrent viewers: they long-poll, and blobs are immutable and cacheable, so a CDN in front of
`/snapshots/*/blobs/` helps. Manifests must not be cached for long; they are served `no-cache`
with an ETag so that takedowns and deletions take effect.
