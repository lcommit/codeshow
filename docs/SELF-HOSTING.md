# Self-hosting codeshow

One binary, one data directory. It serves the ingest API (for Neovim), the viewer (read-only file
tree, tabs and code; desktop and phone), live sessions and frozen snapshots.

## Run it

```sh
# 1. Build (needs Go 1.27 and Node.js 20+ for the viewer; see viewer/README.md)
viewer/build.sh
go build -tags embedviewer -o codeshow ./cmd/codeshow     # or: scripts/build-release.sh

# 2. Start
./codeshow serve --listen 127.0.0.1:7773 --public-url https://codeshow.example.com/
```

On first start the server creates the admin key. It prints the key once if you started the
server in a terminal; otherwise it writes the key to `<data>/initial-key` (0600). Copy the key
to the machine that runs Neovim (`~/.config/codeshow/key`, `chmod 600`), then delete
`initial-key`.

Put TLS in front of it: Caddy (`reverse_proxy 127.0.0.1:7773`), nginx, a Cloudflare tunnel, or
`tailscale serve` for a tailnet. Turn off response buffering for `/live/` so long-polls and
server-sent events (SSE) stream; codeshow already sends `X-Accel-Buffering: no` for SSE. A
sub-path such as `https://example.com/codeshow/` works as long as the proxy strips the prefix:
the viewer derives every URL from its own location.

- **Docker**: `docker build -t codeshow .` (the image builds the viewer itself), then
  `docker run -d -p 7773:7773 -v codeshow-data:/data codeshow`.
- **systemd**: `deploy/systemd/codeshow.service` (a hardened sample).
- **macOS launchd**: see docs/OPERATIONS.md (the owner's deployment) for a working plist.

## Configure

`~/.config/codeshow/server.toml` (or `--config FILE`, or `$CODESHOW_CONFIG`); flags and
`CODESHOW_LISTEN`, `CODESHOW_DATA`, `CODESHOW_VIEWER_DIR`, `CODESHOW_PUBLIC_URL` override it:

```toml
listen        = "127.0.0.1:7773"
public_listen = ""                 # optional read-only listener (no ingest API)
data_dir      = "~/.local/share/codeshow"
viewer_dir    = ""                 # "" = the bundle embedded in the binary
public_url    = "https://codeshow.example.com/"
home_url      = ""                 # where a viewer link with no #s=/#live= goes, e.g. your landing page
idle_end      = "12h"              # freeze sessions idle this long
max_files     = 20000
max_bytes     = 209715200
max_file_size = 1048576
exclude       = []                 # extra patterns on top of the built-in rules

[limits]                           # optional; see "Limits" below
key_rate        = 50               # requests/s per key
ip_rate         = 200              # API/live/snapshot requests/s per client IP
trusted_proxies = ["127.0.0.1/32", "::1/128"]

[publish]                          # optional: codeshow publish → GitHub Pages
remote   = "git@github.com:OWNER/REPO.git"
branch   = "gh-pages"
site_url = "https://OWNER.github.io/REPO/"
site_dir = ""                      # optional: a landing page for the site root (scripts/build-site.sh → site/dist)
```

`codeshow publish` lays the Pages branch out as: the viewer in `view/`, snapshots in
`snapshots/<hash>/`, and at the root either the landing page from `site_dir` or a small page that
forwards links. Snapshot links are `https://OWNER.github.io/REPO/view/#s=<hash>`; links from before
this layout (`…/REPO/#s=<hash>`) keep working, because the root page forwards them to `view/`.

## A landing page, an installer and the viewer under /session/

`deploy/site/` has a working example (code.latecommit.com): Caddy serves the landing page at `/`,
`install.sh` and the packages under `/dl/<version>/`, and the viewer under `/session/`, while
`/api/` stays at the root so the server address people enter is just the host. Build the pieces
with `CODESHOW_SITE_CONFIG=deploy/site/<host>.json scripts/build-site.sh OUT`,
`scripts/package.sh --version X.Y.Z --url-base https://<host>/dl/X.Y.Z` and
`scripts/render-installer.sh https://<host>/ X.Y.Z > install.sh`. Run codeshow with
`--public-url https://<host>/session/` and `home_url = "https://<host>/"`.

## Operate

```sh
codeshow keys new --name laptop [--expires 720h]   # prints a new key once
codeshow keys list | revoke <id|prefix>
codeshow sessions
codeshow end [session]                             # freeze live sessions
codeshow publish                                   # full-screen review, then push to Pages
codeshow admin takedown|restore|delete-session …  # moderation tools also work in single-user mode
```

Backups: copy the data directory while the server is stopped, or use `sqlite3 codeshow.db
".backup …"` plus the `blobs/` folder.

Upgrades: back up, install the new binary, restart. Schema migrations run automatically at
start, in one transaction (phase 3 migrated phase-2 data dirs to schema version 2 in place). To go
back to an older binary, restore the backup.

## Limits

A single-user server has no quotas: it is your own. Rate limits are generous (50 requests/s per
key, 200/s per client IP) and only matter against a flood. Change them in `[limits]` (see
`deploy/hosted.example.toml` for every key). If your reverse proxy is not on the same machine, set
`trusted_proxies` to its address. Otherwise every request appears to come from the proxy and
shares one per-IP bucket.

## Throwaway sessions

A throwaway session is live while you stream and **deleted** when it ends: no frozen snapshot,
nothing kept. It ends on `:Codeshow stop` (an anonymous one also when Neovim quits, best effort), after
`idle_timeout` with no push (30 min), or at `max_duration` (12 h). The server's reaper deletes
expired ones, also after a restart (expiry is computed from the database).

- **With your key** (always available): `:Codeshow start --throwaway`, or `keep_snapshot = false`
  in `~/.config/codeshow/config.toml` (globally or per project; `codeshow setup` asks "Keep a
  snapshot after the stream?").
- **Anonymous** (off by default): people with no key and no account can start one from Neovim
  (`:Codeshow start` offers it when no key is configured) or with `POST /api/v1/throwaway`. Turn
  it on only if you mean to let strangers push code to your server:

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

What anonymous users get and cannot do: docs/SECURITY.md ("Anonymous throwaway sessions").
- Behind a reverse proxy on another machine, set `[limits] trusted_proxies` to its address;
  otherwise every visitor shares the proxy's address and the per-address limits (1 live session,
  3 per hour) apply to everyone at once. The default trusts only 127.0.0.1 and ::1.
- With `public_url` set, the viewer gets a **Report** link and the server serves `/abuse` and
  `/terms` (nothing else of the hosted web UI). Read reports with `codeshow admin reports`.
- `codeshow admin throwaway list` shows live throwaway sessions; `codeshow admin throwaway end
  <id|link>` deletes one at once (so does `codeshow admin takedown` for a throwaway session).

## Discord mode

The server can also be the relay for the codeshow **Discord Activity**: streamers run
`:Codeshow discord`, sign in with Discord, and their code shows in a Discord voice channel's
Activity (always throwaway, never on the web). It needs a Discord application (Application ID,
client secret and bot token in 0600 files), a `[discord]` block, `public_url`, and an HTTPS
address Discord's proxy can reach. With `public_only` (the default) the public listener then
serves only `/discord/…` and `/healthz`. Step by step: [DISCORD.md](DISCORD.md); the contract:
[DISCORD-RELAY.md](DISCORD-RELAY.md).

## Keys in more detail

Keys can have an expiry (`--expires 720h`) and scopes (`--scopes push-live,read-private`;
read-private can list sessions and usage but cannot push). Revocation takes effect on the next
request, even while a Neovim session is live. The plugin stops and says
`the server rejected key cs_live_xxxxxx… (key has been revoked)`.

## Serving other people

`codeshow serve --hosted` turns the same server into a multi-tenant service: GitHub or email
sign-up, a dashboard with per-user keys, quotas, abuse reports and admin tools. See
[HOSTED.md](HOSTED.md).
