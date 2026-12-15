# codeshow in Discord

Streamers share their code into a **Discord Activity**: in a voice channel, anyone opens the
codeshow Activity and sees the streamer's code live, read-only, in the same viewer as the web
page (files, tabs, follow/browse, phone layout). No links, nothing to install for viewers.

```
Neovim ──:Codeshow discord──▶ relay (codeshow serve, Discord mode) ◀── Discord's proxy ◀── the Activity (in Discord)
             push (cs_dsc_ token)        /discord/…                      https://<app>.discordsays.com
```

- Sessions are **always throwaway**: deleted when the streamer stops, after 30 minutes without a
  change, or 24 hours after they started at the latest. Nothing is kept.
- Only people Discord says are in the voice channel's Activity can see a session, and only after
  the streamer's own Activity has shown it there. There is no public link.
- The relay is the codeshow server in Discord mode (this document). The same HTTP contract
  (docs/DISCORD-RELAY.md) can later be served by a Cloudflare Worker (outline below).

Decisions and the research behind them: docs/DECISIONS.md D120–D136.

## For streamers

1. Install codeshow (the program and the Neovim plugin; README).
2. `codeshow setup` → "Where is your server?" → **Discord**, and enter the relay address you
   were given (or put `discord_server = "https://…"` in `~/.config/codeshow/config.toml`).
3. In Neovim: **`:Codeshow discord`**. The first time, your browser opens Discord's sign-in
   ("codeshow wants to know who you are": scope `identify` only). After that you are live.
4. In Discord, join a voice channel and start the **codeshow** Activity (the rocket / App
   Launcher). Your own Activity shows your session there; everyone in that Activity sees it.
5. `:Codeshow stop` deletes the session. `:Codeshow discord signout` revokes the sign-in.

`:Codeshow status` says `discord · throwaway`; the statusline `● live (discord · throwaway)`;
`:checkhealth codeshow` checks the relay and the sign-in. The sign-in is a token in
`~/.config/codeshow/discord-token` (0600, 30 days); it is never shown, never in a URL, and never
written anywhere else (the plugin hands it to curl from memory, so it needs curl 8.3 or newer).
What is shared follows the same rules as always (README: never `.env`, keys, gitignored files…).

**Comments in the Activity** (D214). Viewers can select lines and comment in the Activity as in
the browser viewer. Discord sessions are not public, so the link they get names no session: it
points at the relay's public viewer (`/discord/` → `PublicURL`) and carries only the comments and
short excerpts of the lines (kind `discord`), which is what anyone who opens it sees. **Copy link**
works in the tested browsers inside a fake Discord frame (Chromium; `e2e-discord.mjs`); if
Discord's client blocks the clipboard, the dialog says so and the link is selected for copying by
hand. Web Share is not offered inside the Activity. Not yet tried in the real Discord client.

## For the owner: setting up the relay

You need: a Mac (or any machine) running `codeshow serve`, reachable over HTTPS from the internet
(tailscale funnel via `codeshow live`, as today), and a Discord application. **Nothing here
changes until you do these steps; Discord mode is off by default.**

### 1. Create the Discord application (Developer Portal)

At <https://discord.com/developers/applications> → **New Application** ("codeshow"):

1. **General Information**: copy the **Application ID**.
2. **OAuth2**:
   - **Reset Secret** → copy the **Client Secret** into a file:
     `install -m 600 /dev/null ~/.config/codeshow/discord-client-secret` and paste it in.
   - **Redirects** → add `https://<your public host>/discord/callback` (exactly `public_url` +
     `discord/callback`). Activities need at least one redirect anyway.
3. **Bot**: **Reset Token** → copy it into `~/.config/codeshow/discord-bot-token` (0600). No
   privileged intents and no permissions are needed, and the bot is never added to a server: the
   token is used only to ask Discord who is in an Activity instance.
4. **Activities → Settings**: **Enable Activities**; supported platforms: Desktop, Web, iOS,
   Android.
5. **Activities → URL Mappings**: **`/` → `<your public host>/discord`** (no `https://`, e.g.
   `mac.tail1234.ts.net/discord`). Nothing else.
6. **Installation**: User Install and Guild Install (both are Discord's recommendation).
   Discord's docs say only: "Launching a non-distributed Activity is limited to you or members of
   the developer team". They do not define "distributed". Until you have checked it with a Discord
   account that is **not** on the developer team, assume only team members can launch the
   Activity; add trusted streamers to the team to begin with. Anyone in the voice channel can join
   an Activity that someone launched. Verification and App Directory discovery are separate steps
   that you would take later.

### 2. Configure the server

In the server's config (`~/.config/codeshow/server.toml` or wherever `codeshow serve --config`
points):

```toml
public_url    = "https://mac.tail1234.ts.net/"   # the funnel URL; the sign-in redirect is built from it
public_listen = "127.0.0.1:7774"                 # the read-only listener funnel exposes

[discord]
enabled            = true
application_id     = "123456789012345678"
client_secret_file = "~/.config/codeshow/discord-client-secret"   # 0600, else refused
bot_token_file     = "~/.config/codeshow/discord-bot-token"       # 0600, else refused
# public_only = true          # default: the public listener serves ONLY /discord/… and /healthz
# session_ttl = "24h"         # default and maximum
# token_ttl   = "720h"        # streamers' sign-in tokens
# concurrent_per_user = 1     # live sessions per Discord user
# sessions_per_user_per_hour = 6
# sessions_per_ip_per_hour = 20
# signins_per_ip_per_hour = 60
# activity_rate = 20          # Activity API requests per second per Discord user
```

(`$CODESHOW_DISCORD_CLIENT_SECRET` / `$CODESHOW_DISCORD_BOT_TOKEN` work instead of the files.)
Sizes, the idle timeout and the server-wide caps come from `[throwaway]`; Discord and anonymous
sessions share those caps. Restart `codeshow serve`; it logs `Discord mode`.

### 3. Expose it: `codeshow live`

`codeshow live` shows a review titled **"Turn on tailscale funnel for Discord mode"** with the
app id, the URL mapping and OAuth redirect to register, the limits, and **the routes reachable
from the internet** (only `/discord/…` and `/healthz` with `public_only`). Its preflight refuses
to go on if the listener serves anything else, if `public_url` is not the funnel URL, or if
`/discord/api/config` does not name your app. Approve it, and the Activity works.
`codeshow live off` turns everything off again.

### 4. Tell streamers the relay address

`https://<your public host>` (they enter it in `codeshow setup` → Discord). Builds you distribute
can carry it as the default: `go build -ldflags "-X
github.com/lcommit/codeshow/internal/userconfig.DefaultDiscordServer=https://…/"`.

### Operating it

- `codeshow admin discord sessions`: live Discord sessions, streamer, instances.
- `codeshow admin discord tokens`, `codeshow admin discord revoke <id|prefix>`.
- `codeshow admin discord end <session>` (or `codeshow admin takedown <session>`): delete now;
  viewers see the ended page.
- `codeshow admin discord ban <discord-user-id>` revokes that user's sign-ins and deletes their
  sessions, and refuses every new sign-in from them. It also works for someone who never signed
  in. The ban is kept until `codeshow admin discord unban <id>`. Revoking a token alone does not
  stop anyone, because they can sign in again at once.
- `codeshow admin reports`: reports from the Activity's **Report** button (target `#live=<id>`).
- A Discord user's account on the server is forgotten once their sign-in has expired or been
  revoked and they have no session left.

## Moving the relay to a Cloudflare Worker (outline)

The contract is docs/DISCORD-RELAY.md; the plugin, the CLI and the Activity need no change beyond
`discord_server` (and the portal's URL mapping).

- **Routing**: one Worker on the relay host; `/discord/` static files from Workers Static Assets
  (the `viewer/dist/discord/` bundle, same CSP header); everything else in the Worker.
- **State**: D1 (SQLite) for accounts, `cs_dsc_` tokens, flows, grants, Activity tokens and
  bindings — the schema in `internal/store` (v6) ports as is. Blobs in R2 keyed by SHA-256 with
  the same ownership rules (or, simpler, per-session prefixes deleted with the session).
- **Live state and long-polls**: one Durable Object per session (manifest hash, cursor, seq;
  holds `live.json?after&wait` requests and wakes them) and one per Activity instance (bindings,
  `api/instance?after&wait`). Alarms implement the idle timeout and `session_ttl`, replacing the
  reaper.
- **Discord calls** (`oauth2/token`, `users/@me`, `activity-instances`) are plain `fetch` with the
  secrets in Worker secrets; the 10 s membership cache in the instance's Durable Object.
- **Limits**: per Discord user in the user's Durable Object or D1 counters; per address from
  `CF-Connecting-IP` (the streamer's, on ingest and sign-in).
- **Verification**: run `viewer/test/e2e-discord.mjs` and `test/plugin/discord_test.go` against
  it (they take the relay URL from the scratch server today; point them at `wrangler dev`).
- **Cut-over**: run both, switch `discord_server` (and the URL mapping) to the Worker; sessions are
  throwaway, so nothing needs migrating.
