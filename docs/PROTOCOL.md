# codeshow server protocol (v1)

The Neovim plugin is one client. Anything that speaks this protocol can push.

## Ingest API (`/api/v1/…`): key required

Header: `Authorization: Bearer cs_live_…`. Errors are JSON `{"error": "…"}` (plus details).

| Status | Meaning | What the plugin does |
|---|---|---|
| 401 | missing / invalid key; `error` says `key has been revoked`, `key has expired` or `account is suspended` when that is the reason | stops sending, state `unauthorized`, shows the reason |
| 403 | key lacks the scope the endpoint needs | same as 401 |
| 404 | no such session *for this key's account* (other accounts' sessions are indistinguishable from missing ones) | starts a new session |
| 409 | base mismatch / missing blobs / session ended / too many live sessions (hosted) | resyncs, or stops with the message |
| 413 | project too large, or the account's storage quota is full | stops with the message |
| 422 | excluded or invalid files / blobs | marks them excluded, carries on |
| 429 | rate limit (per key, per IP) or too many viewers; `Retry-After` header | state `throttled`, keeps changes queued, retries |
| 451 | the session was taken down by the operator | stops with the message |

Scopes: `push-live` may use every endpoint below; `read-private` may only use `whoami`, `usage`
and `GET sessions` (read your own account's data, never push).

| Request | Body | Response |
|---|---|---|
| `GET /api/v1/whoami` | – | `{server, version, mode, key:{prefix,name,scopes}, limits, base}` |
| `GET /api/v1/usage` | – | `{account:{name,role}, storage, live_sessions, sessions, keys, limits}` |
| `POST /api/v1/sessions` | `{"title": "…"}` | 201 `{id, link, seq}`; `link` = `<base>#live=<id>` |
| `GET /api/v1/sessions` | – | `{sessions:[{id,title,started,ended,link,final?,frozen_link?}]}` |
| `POST /api/v1/blobs/missing` | `{"hashes": ["<sha256>", …]}` | `{missing: […]}` |
| `POST /api/v1/blobs` | frames, see below | 200 `{stored}` or 422 `{stored, rejected:[{sha256, reason}]}` |
| `PUT /api/v1/sessions/{id}/manifest` | `{files:[{path,sha256,size}], excluded?:[paths]}` | `{manifest, seq, files}` |
| `PATCH /api/v1/sessions/{id}/manifest` | `{base, set?:[…], delete?:[paths], excluded?}` | same; 409 `{error:"base mismatch", manifest}` if `base` is not current |
| `PUT /api/v1/sessions/{id}/cursor` | `{file, line, col, top, bottom}` (1-based; `{}` = nothing shared in view; `{"private":true}` = the streamer is in a file that isn't shared, nothing else is kept) | `{seq}` |
| `POST /api/v1/sessions/{id}/end` | – | `{final, link}`; `link` = `<base>#s=<final>` (idempotent) |
| `DELETE /api/v1/sessions/{id}` | – | `{deleted}`; removes the session and its live and frozen snapshots |

### Throwaway sessions (deleted when they end)

A throwaway session is never frozen: ending it deletes it, with its manifests, cursor and the
blobs nothing else uses. It is also deleted after `idle_timeout` without a push (default 30 min)
and at `max_duration` (12 h). After that every push answers 404 (keyed) or 401 (anonymous token).

| Request | Body | Response |
|---|---|---|
| `POST /api/v1/sessions` (key) | `{"title": "…", "throwaway": true}` | 201 `{id, link, seq, throwaway:true, idle_timeout, max_duration}` (seconds) |
| `POST /api/v1/throwaway` (**no key**) | `{"title": "…"}` | 201 `{id, link, token, seq, throwaway:true, anonymous:true, idle_timeout, max_duration, limits:{max_files, max_bytes, max_file_size}}` |
| `POST /api/v1/sessions/{id}/end` | – | on a throwaway session: 200 `{deleted, throwaway:true}` (no `final`, no `link`) |
| `DELETE /api/v1/sessions/{id}` | – | 200 `{deleted}` |

Anonymous sessions exist only when the server enables them (`/site.json` says
`"throwaway":"anonymous"`; otherwise `"keyed"`, and `POST /api/v1/throwaway` answers 404). The
answer's `token` (`cs_tmp_` + 256 random bits, shown once, stored hashed) is sent as
`Authorization: Bearer cs_tmp_…` and works **only** on its own session, on: `POST
/api/v1/blobs/missing`, `POST /api/v1/blobs`, `PUT|PATCH /api/v1/sessions/{id}/manifest`, `PUT
/api/v1/sessions/{id}/cursor`, `POST /api/v1/sessions/{id}/end` (= delete) and `DELETE
/api/v1/sessions/{id}`. Another session id answers 404; every other endpoint 403 `{"error":"a
throwaway token can only push to its own session"}`; once the session has ended, 401
`{"error":"this throwaway session has ended"}`.

Creating one: 429 (+ `Retry-After`) when this client address already has a live anonymous
session or started too many in the last hour; 503 when the server-wide caps (live anonymous
sessions, bytes) are full. Pushing: the anonymous caps (files, bytes, file size: 413/422 as
above), a per-session request rate (429), and 413 when the server's throwaway space is full.

**CLI sign-in (hosted servers):** `GET /cli/authorize?state&port&challenge&name` (browser page),
`POST /cli/token` `{code, verifier}` → `{key, prefix, name}`. See DECISIONS.md (D41).

`GET /site.json` (no key) answers `{server:"codeshow", version, mode, …}`; `codeshow setup` uses it
to check a server address before asking for a key.

**Blob frames**: the body is a sequence of `<64-hex sha256> <decimal size>\n<size bytes>`, max
32 MiB per request. Every blob is hash-checked and content-checked: over the size limit, binary
(NUL byte in the first 8000 bytes), or containing a private key block → rejected.

**Manifests**: the server builds the canonical manifest (docs/SNAPSHOT-FORMAT.md) from the file
list. 422 `{rejected:[{path, reason}]}` if a path is invalid or excluded (`.env*`, keys, …);
409 `{missing:[sha…]}` if a blob was not uploaded; 413 over `max_files`/`max_bytes`; 409
`{"error":"session has ended"}` after `end`. `excluded` is an informational list of paths the
client did not share (shown in the publish review; never served).

### Discord mode

A server with `[discord] enabled = true` also serves the Discord relay under `/discord/`: the
Activity, its API, the `:Codeshow discord` sign-in, and the ingest above at
`/discord/api/v1/…` for Discord sign-in tokens (`cs_dsc_…`), always throwaway and without links.
Discord sessions are never served on the public read API below. The contract:
[DISCORD-RELAY.md](DISCORD-RELAY.md). `/site.json` says `"discord":"on"`.

## Viewer API: public, read-only, no key

| Request | Response |
|---|---|
| `GET /live/{id}/live.json` | `{version:1, session, title, started, updated, seq, manifest?, cursor?, ended, final?, throwaway?}` |
| `GET /live/{id}/live.json?after=<seq>&wait=<s>` | long-poll: answers when `seq > after`, or after `wait` (≤ 30) seconds |
| `GET /live/{id}/events` | SSE, `event: state` with the same JSON; closes after `ended` |
| `GET /snapshots/{hash}/manifest.json` | manifest bytes; sha256(bytes) = hash; `Cache-Control: no-cache` + `ETag` (cheap 304s; a takedown or deletion reaches browsers on their next load) |
| `GET /snapshots/{hash}/blobs/{sha}` | blob bytes, only if the manifest lists `sha`; immutable |
| `GET /site.json` | `{mode, throwaway, home?, report?, terms?}` — links for the viewer page (hosted mode adds home/report/terms; the static bundle ships `{"mode":"static"}`) |
| `GET /`, static files | the viewer bundle |
| `GET /healthz` | `ok` |

**Throwaway sessions** carry `throwaway: true` in `live.json`; their manifests and blobs are
served with `Cache-Control: no-store` (not immutable). When one is deleted, viewers already
waiting on it (long-poll, SSE) receive `{version, session, seq, ended:true, throwaway:true}` once
(no title, manifest, cursor or final); every later request for it (live.json, events, its
manifests and blobs) answers 404, exactly like an id that never existed.

A taken-down session answers **451** on all of these (live.json, events, manifest, blobs). A
deleted one answers 404. Waiting long-polls are woken at once (or within ~2 s when the change was
made by the admin CLI).

`seq` increases on every change (manifest, cursor, end). The viewer verifies every manifest and
blob against its hash, so the server (or a proxy) can't change what a viewer sees without
the viewer noticing.

With `public_listen`, a second listener serves only the viewer API (any `/api/` path is 404). That is
the only thing `codeshow live` exposes through tailscale funnel.

## Hosted-mode web pages (`codeshow serve --hosted`)

Server-rendered HTML under the public URL: `/home`, `/signin`, `/auth/github` (+ `/callback`),
`/auth/email` (+ `/sent`, `/verify`), `/signout`, `/dashboard` (keys, sessions, account deletion),
`/admin`, `/terms`, `/abuse`. These are for people, not programs; every POST needs a CSRF token.
See docs/HOSTED.md and docs/SECURITY.md.
