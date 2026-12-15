# codeshow Discord relay: HTTP contract (v1)

The relay is what the codeshow Discord Activity, `:Codeshow discord` and `codeshow discord
login` talk to. Today it runs inside `codeshow serve` in Discord mode (`internal/discord`,
docs/DISCORD.md); this document is the contract a second implementation (a Cloudflare Worker,
see the outline in docs/DISCORD.md) must meet so that the plugin and the Activity work unchanged.
Decisions: docs/DECISIONS.md D120–D136.

Everything lives under one prefix, **`/discord/`**. Inside Discord the Activity reaches it as
`https://<application_id>.discordsays.com/.proxy/…` (the Developer Portal's `/` URL mapping
points at `<relay host>/discord`). Errors are JSON `{"error": "…"}`; every JSON answer is
`Cache-Control: no-store`. Unknown JSON fields in a request body are a 400.

## Tokens

| Token | Who holds it | Lifetime | Allows |
|---|---|---|---|
| `cs_dsc_` + 52 base32 chars | the streamer's computer (`~/.config/codeshow/discord-token`, 0600) | 30 days (`token_ttl`), revocable | `/discord/api/v1/…` (ingest) for Discord sessions of its Discord user; `/discord/signout` |
| `cs_act_` + 52 base32 chars | the Activity page, in memory | 1 hour (`activity_token_ttl`); `api/refresh` | the Activity API; reads of sessions bound to its instance |

Both are random (256 bits), shown once, stored as SHA-256 hashes, sent as `Authorization:
Bearer …`, never in a URL. A relay must refuse each one everywhere else (401), and must refuse
every other kind of token on its ingest (401).

Discord's own secrets (client secret, bot token) are used only between the relay and Discord.

## The Activity API (`/discord/api/…`)

### `GET /discord/api/config` (no token)
`{"application_id": "<id>", "scope": ["identify"]}`. Also how clients detect a relay.

### `POST /discord/api/token` (no token)
Body `{"code": "<from the SDK's authorize>", "instance_id": "<sdk.instanceId>"}`.

The relay:
1. exchanges the code: `POST <discord>/api/oauth2/token`, form `client_id`, `client_secret`,
   `grant_type=authorization_code`, `code` (no `redirect_uri` for Activities). 400/401 → our 401.
   If the answer names scopes, `identify` must be among them.
2. reads the user: `GET <discord>/api/users/@me` with that access token → id, name
   (`global_name`, else `username`). This is the **only** source of a Discord user id.
3. checks membership: `GET <discord>/api/applications/<app>/activity-instances/<instance_id>`
   with `Authorization: Bot <bot token>`; the user id must be in `users` and the answer's
   `instance_id` / `application_id` must match. 404 or absent → 403. (May be cached ≤ 10 s.)
4. issues an Activity token bound to (user id, instance id).

200 `{"access_token": "<Discord's, for the SDK's authenticate>", "token": "cs_act_…",
"expires_in": <s>, "user": {"id", "name"}}`. Errors: 400 malformed; 401 Discord refused the code;
403 not in the instance; 429 too many exchanges (server-wide 10/s); 502 + `Retry-After: 5`
Discord unreachable.

### `POST /discord/api/refresh` (Activity token)
Membership is checked again. 200 `{"token": "cs_act_…", "expires_in"}`. The old token stays
valid until its own expiry.

### `GET /discord/api/instance[?after=<etag>&wait=<0..25>]` (Activity token)
The instance's state:

```json
{"etag": "16 hex", "instance": "<id>",
 "you": {"id": "<discord id>", "name": "…", "streamer": true, "live": ["<session>"], "bound": ["<session>"]},
 "sessions": [{"id": "<session>", "title": "…", "started": "RFC 3339", "user": {"id", "name"}, "mine": false}]}
```

`sessions` are the sessions bound to this instance. `you.streamer`: the caller has signed in with
`:Codeshow discord` on this relay; `you.live`: the caller's live Discord sessions; `you.bound`:
those of them bound here. `etag` is a digest of everything else. With `after` and `wait`, the
answer is held until the state differs from `after` or `wait` seconds pass (then the same state).
Any bind, unbind, start or end of a Discord session wakes held requests.

### `POST /discord/api/bind` (Activity token)
Body `{}` or `{"session": "<id>"}`. Binds the caller's own live Discord session(s) (or the named
one, which must be one of them) to the token's instance, after asking Discord **again** (no
cache) that the caller is in that instance. 200 = the new instance state. 409 the caller has no
such live session; 403 not in the instance. Never reads a user id from the request.

### `POST /discord/api/unbind` (Activity token)
Body `{"session": "<id>"}`; only the session's own streamer. 200 = the new state; 404 otherwise.

### `POST /discord/api/report` (Activity token)
Body `{"session", "reason": "secrets|malware|illegal|harassment|copyright|other", "details"}`. The
session must be bound to the caller's instance (404 otherwise). 200 `{"ok": true}`. 10 per hour per
Discord user.

Rate limit: every Activity-token request counts against the caller's Discord user (default 20/s,
burst 200) → 429 + `Retry-After`. Not per address: Discord's proxy hides addresses.

## Reading a session (Activity token)

Same paths and answers as the server's read API (docs/PROTOCOL.md), under the prefix:

- `GET /discord/live/<id>/live.json[?after=<seq>&wait=<s>&lafter=<live seq>]`
- `GET /discord/live/<id>/buffers.json` (the streamer's unsaved text, D197; the Activity reads it
  when live.json's `live.seq` moves)
- `GET /discord/snapshots/<manifest>/manifest.json`
- `GET /discord/snapshots/<manifest>/blobs/<sha256>`
- `GET /discord/live/<id>/events` (SSE; the Activity does not use it, Discord's proxy may not
  carry it)

Each is 404 (`{"error": "no such session"}`), indistinguishable from an unknown id, unless the
session (for snapshots: the session that owns the manifest) is bound to the token's instance.
Discord sessions are **never** served on the public `/live/…` and `/snapshots/…` paths.

## Ingest (`/discord/api/v1/…`, `cs_dsc_` token)

The server protocol (docs/PROTOCOL.md) with `<relay>/discord` as the server base:

| Request | Notes |
|---|---|
| `GET /discord/api/v1/whoami` | `{server, version, mode:"discord", user:{id, name}, token:{prefix, scopes, expires}, limits, session_ttl, idle_timeout}` |
| `POST /discord/api/v1/sessions` | `{"title"}` (optional `"throwaway": true`; `false` → 400). 201 `{id, seq, throwaway:true, discord:true, idle_timeout, max_duration, expires, limits}`. **No `link`.** 429 per-user/per-address limits; 503 server full. |
| `POST /discord/api/v1/blobs/missing`, `POST /discord/api/v1/blobs` | as the server |
| `PUT`/`PATCH /discord/api/v1/sessions/{id}/manifest`, `PUT …/cursor` | own sessions only (others: 404) |
| `GET /discord/api/v1/sessions/{id}/ws`, `POST …/live` | live typing and the live cursor (PROTOCOL.md "Live layer"), anonymous-size limits |
| `POST /discord/api/v1/sessions/{id}/end`, `DELETE /discord/api/v1/sessions/{id}` | delete the session (it is throwaway) |

Lifetimes: a Discord session is deleted when ended, after the idle timeout (default 30 min
without a push), and `session_ttl` after it started (default and maximum 24 h). After that pushes
answer 404. Limits per Discord user: 1 live, 6 new per hour; per client address: 20 new per hour;
server-wide caps shared with anonymous throwaway sessions.

401 messages: missing token; not a Discord sign-in token; revoked; expired; suspended.

## `:Codeshow discord` sign-in (browser + loopback)

1. **`GET /discord/signin?state=<16..128 [A-Za-z0-9_-]>&port=<1024..65535>&challenge=<43 base64url>&name=<label>`**
   (opened in the browser by the CLI). The relay stores `{state, challenge, name, port}` for 10
   minutes under a new random Discord state, sets an HttpOnly cookie (`__Secure-cs_discord_flow`
   on https, else `cs_discord_flow`; `Path=/discord/`, `SameSite=Lax`, 10 min) with a random
   browser secret (stored hashed with the flow), and redirects (302) to
   `<authorize_url>?response_type=code&client_id&scope=identify&state=<relay state>&redirect_uri=<public_url>discord/callback&code_challenge=<relay's own S256>&code_challenge_method=S256`.
   Bad parameters → 400 page; 60 per hour per address → 429.
2. **`GET /discord/callback?code&state`** (Discord sends the browser back). The flow is taken once,
   whatever happens next, and only with the matching cookie (else 400 "does not match"). On
   `error=…` the browser goes to `http://127.0.0.1:<port>/callback?state=<CLI state>&error=access_denied`.
   Otherwise: code exchange with `redirect_uri` and the relay's verifier, `/users/@me`, the Discord
   account is created or updated, suspended → 403, and the browser goes to
   `http://127.0.0.1:<port>/callback?state=<CLI state>&code=<one-time code, 5 min>`.
3. **`POST /discord/token`** `{"code", "verifier"}` (the CLI). The code burns on any outcome; the
   verifier must match the challenge from step 1 (S256). 200 `{"token": "cs_dsc_…", "prefix",
   "name", "expires", "user": {"id", "name"}}`; 400 `{"error": "invalid or expired code"}`.
4. **`POST /discord/signout`** (`cs_dsc_` token): revokes it. `{"revoked": true|false}`.

Pages are `text/html` with `Content-Security-Policy: default-src 'none'; style-src
'unsafe-inline'; frame-ancestors 'none'`, `Cache-Control: no-store`, `Referrer-Policy:
no-referrer`.

## The Activity's files

`GET /discord/` (and `/discord/index.html`, `/discord/<name>-<hash>.js|css`,
`/discord/chunks/…`, `/discord/favicon.svg`): the bundle in `viewer/dist/discord/`, with

```
Content-Security-Policy: default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'
```

(no `frame-ancestors`: Discord frames it from several origins). `index.html` is `no-cache`; hashed
files are immutable.

## The public listener

With `[discord] public_only = true` (default) the public listener answers only `/discord/…` and
`GET /healthz`; everything else is 404. A Worker serves only these routes in the first place.
