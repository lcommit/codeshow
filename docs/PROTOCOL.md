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
| `GET /api/v1/sessions` | – | `{sessions:[{id,title,started,ended,link,final?,frozen_link?,key_name?,key_prefix?}]}`; `key_name`/`key_prefix`: the key that created the session (D215; absent for throwaway, anonymous and older sessions) |
| `POST /api/v1/blobs/missing` | `{"hashes": ["<sha256>", …]}` | `{missing: […]}` |
| `POST /api/v1/blobs` | frames, see below | 200 `{stored}` or 422 `{stored, rejected:[{sha256, reason}]}` |
| `PUT /api/v1/sessions/{id}/manifest` | `{files:[{path,sha256,size}], excluded?:[paths]}` | `{manifest, seq, files}` |
| `PATCH /api/v1/sessions/{id}/manifest` | `{base, set?:[…], delete?:[paths], excluded?}` | same; 409 `{error:"base mismatch", manifest}` if `base` is not current |
| `PUT /api/v1/sessions/{id}/cursor` | `{file, line, col, top, bottom}` (1-based; `{}` = nothing shared in view; `{"private":true}` = the streamer is in a file that isn't shared, nothing else is kept) | `{seq}` |
| `POST /api/v1/sessions/{id}/editor` | `{"id": "<editor instance, 8–64 of a-z 0-9 ->", "open": true\|false}` | `{seq}`; 409 once the session has ended, 404 when it is gone |
| `POST /api/v1/sessions/{id}/end` | – | `{final, link}`; `link` = `<base>#s=<final>` (idempotent) |
| `DELETE /api/v1/sessions/{id}` | – | `{deleted}`; removes the session and its live and frozen snapshots |
| `GET /api/v1/sessions/{id}/ws` | WebSocket upgrade | the live layer: unsaved text and the cursor (below) |
| `POST /api/v1/sessions/{id}/live` | `{"msgs": [msg, …]}` (≤ 1000) | `{replies: [msg, …]}`: the same messages over plain HTTP |

### Live layer: unsaved text and the cursor (D190–D199)

Saved files go through blobs + manifests as above; nothing below changes that. The live layer
carries what is **not** saved: the streamer's unsaved buffers and their cursor, selection and
visible range, many times a second. In the plugin it is `codeshow agent` that speaks it (one per
Neovim, one WebSocket); a plugin without the codeshow program keeps using `PUT cursor` only.

**Editor side.** `GET /api/v1/sessions/{id}/ws` with the usual `Authorization: Bearer …` header
(push scope, or the session's anonymous / Discord token; never in the URL: a key in the query
answers 401). 409 once the session has ended. The first message from the server is
`{"t":"hello","max_file_size","max_bytes","max_buffers"}`. Messages are JSON text frames:

| `t` | Direction | Fields | Meaning |
|---|---|---|---|
| `buf` | editor → server | `path, v, lines` | the whole buffer, as lines without line endings, version `v` |
| `edit` | editor → server | `path, v, s, e, lines` | replace lines `[s, e)` (0-based) with `lines`; `v` must be the previous `v` + 1 |
| `drop` | editor → server | `path` | the buffer is not live any more (closed, held back, typing off) |
| `saved` | editor → server | `path, v, sha256` | version `v` was written with this sha256: once the manifest lists it, the buffer is "saved" and viewers stop seeing it as unsaved |
| `cur` | editor → server | `cursor: {file, line, col, top, bottom, sel?: {line, col, end_line, end_col, mode}}` (or `{private:true}`) | as `PUT cursor`, plus the visual selection (`mode` `v`, `V` or `b`; columns are 1-based bytes) |
| `ping` / `pong` | both | – | keepalive (the server pings every 25 s) |
| `resync` | server → editor | `path` | the edit did not apply (version gap, bad range, first edit after a reconnect): send a `buf` |
| `limit` | server → editor | `path, error` | a limit was hit; that buffer is dropped (saves are not affected) |
| `error` | server → editor | `path?, error` | a bad message (a path not in the manifest, an excluded path, …) |

A path must be a file of the current manifest: an unsaved buffer is only ever shown for a file the
streamer already shares. The server checks its own exclude rules again. Limits: one message ≤ 2 ×
the account's max file size + 64 KiB (larger closes the socket); unsaved text ≤ 8 MiB and ≤ 32
buffers per session (anonymous and Discord sessions: 1 MiB, 8); each buffer ≤ the max file size;
120 messages/s per session (burst 600; over it, a `buf` or `edit` answers `resync` and a cursor
move is skipped; `drop` and `saved` are never limited). Live messages count as activity for the idle timeout (at most every 30 s). The live layer
is memory only: it is never written to disk, never part of a manifest or a frozen snapshot, and it
is forgotten when the session ends, when the editor closes (see presence), and 2 minutes after the
last editor connection went away. Close codes: 4409 the session ended; 4401 the key was revoked
(or the account suspended, the throwaway session ended): the key is checked again every 30 s
while the socket is open. These two endpoints do not spend the key's (or throwaway token's)
request budget; they have the per-session live limit above (each `live` request costs one
message too).

`POST /api/v1/sessions/{id}/live` takes a batch of the same messages and answers the replies; the
agent uses it when a proxy refuses WebSocket upgrades, or holds them without an answer for 6 s
while `GET /healthz` answers (it tries the WebSocket again after 2 minutes). It sends at most one
batch every 100 ms.

**Viewer side.**

| Request | Response |
|---|---|
| `GET /live/{id}/ws` | WebSocket, read-only (anything the viewer sends is ignored): `{"t":"state","state":<live.json>}` first, then a `buf` (`path, v, lines`) per unsaved buffer, then `{"t":"ready"}`; afterwards `state` on every change of live.json, `buf`/`edit`/`drop` as the editor types, `cur` (`cursor`) for the live cursor, and `reload` (re-read live.json). Close codes: 4404 no such session, 4451 taken down, 4008 the viewer fell too far behind (reconnect) |
| `GET /live/{id}/buffers.json` | `{seq, buffers: {path: {v, text}}}`: the unsaved buffers, for viewers on long-poll or SSE |

`live.json` (and SSE, and `state` on the WebSocket) gains `live: {seq, buffers: {path: v}}` when
the session has unsaved buffers or a live cursor; the live cursor replaces `cursor`. A long-poll
with `lafter=<live seq>` is also woken by live-only changes (typing, the cursor; gathered for 80 ms);
without `lafter` it is woken only by the changes it always was, so older viewers see what they
always did. Unsaved text cannot be verified (it has no hash in any manifest): the viewer marks it
"unsaved" and shows the verified saved version again as soon as the buffer is saved or dropped.

### Editor presence (D173)

A share lasts until `:Codeshow stop`, so the streamer's Neovim may be closed while it is live.
The plugin sends `POST …/editor {"id", "open": true}` when the session starts or resumes and every
20 s, and `{"open": false}` when Neovim quits. The server keeps this in memory only. Once no editor
of the session has been seen for 60 s (or the last one said goodbye), `live.json` and the event
stream carry `"editor": "closed"` and **no cursor**, and the stored cursor is forgotten, so a
viewer arriving later is not told where the streamer was either. The next heartbeat brings it
back (`editor` absent); the next cursor update shows where the streamer is now. Several editors
(two Neovims in one project) may use one session: it is closed only when all of them are. A
session whose editor never sent a heartbeat since the server started (an older plugin) is never
shown as closed. Heartbeats bump `seq` only when the presence changes, and they are not activity:
the idle timeout still counts from the last push. The anonymous throwaway token may use this
endpoint too. Servers without it answer 404 `{"error":"no such API endpoint"}`; the plugin then
stops sending heartbeats.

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
/api/v1/sessions/{id}/cursor`, `POST /api/v1/sessions/{id}/editor`, `GET …/ws`, `POST …/live`, `POST /api/v1/sessions/{id}/end` (= delete) and `DELETE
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

## Comment links: a viewer's comments in the URL fragment (D210–D212)

A viewer's comments travel as `<viewer URL>#c=<payload>`. Only the browser (or `codeshow
comments`) reads it: no server endpoint receives, stores or serves comments, and the fragment is
never sent in a request.

    payload = base64url_nopad( 0x01 ‖ deflate_raw(body) )      version byte 0x01, RFC 1951 stream

The body (all integers unsigned LEB128 varints, shortest form only; strings = varint byte length
+ UTF-8; hashes = 32 raw bytes):

    kind        byte: 0 snapshot, 1 live session, 2 Discord (no fetchable source)
      kind 0:   hash         snapshot (manifest) hash
      kind 1:   str id       live session id;  hash manifest  (the manifest the viewer was on)
    title       str          session title ("" for none)
    author      str          the name the viewer typed ("" for none; never verified)
    time_base   varint       unix seconds of the oldest comment
    n_files     varint       1…20
    per file:   str path, hash sha256 (the blob commented on), varint n_comments (≥ 1)
      per comment: varint line (1-based), varint span (end − line), varint dt (seconds after
                   time_base), str text, str excerpt ("" = none)

Decoders must refuse, with an error and nothing shown: another version byte; more than 16,384
payload characters; more than 65,536 inflated bytes (checked while inflating; zip bombs stop at
the cap); a dynamic Huffman code that is incomplete (other than a single code of length 1), as
Go's compress/flate refuses; bytes after the deflate stream or after the body; a non-shortest varint; files > 20,
comments > 200 in total, title > 400 B, name > 128 B, path > 1,024 B, text > 4,000 B, excerpt
> 2,000 B, line > 10,000,000, span > 100,000, time > 2^34, dt > 2^32; invalid UTF-8; C0/C1
controls, DEL, bidi controls (U+061C, U+200E/F, U+202A–202E, U+2066–2069) and U+2028/2029
(text and excerpt may contain tab and newline); an empty comment; an absolute path, `..`, a
backslash or a duplicate path; a file without comments. Encoders produce only what decoders
accept. Go (`internal/comments`) and TypeScript (`viewer/src/comments.ts`) are checked against
the same fixtures (`internal/comments/testdata/fixtures.json`: bodies byte-for-byte, links, and
hostile payloads that both must refuse).

Writers keep the whole URL at most **1,800 characters** (one Discord message): excerpts are 3
lines of ≤ 80 characters first, then 1 line of ≤ 48, then none.

**Verifying a file** (the viewer): a manifest whose sha256 is its hash must list `path` with
`sha256`, and the blob fetched by `sha256` must hash to it. Manifests tried: the snapshot (kind
0), or the link's live manifest, then `live.json`'s `final` and `manifest` (kind 1; older live
manifests are pruned). Statuses: verified, changed (the path now has another sha; excerpts shown),
gone (404), takendown (451), tampered (bytes do not match), unavailable (network), discord
(kind 2: excerpts only).

## Viewer API: public, read-only, no key

| Request | Response |
|---|---|
| `GET /live/{id}/live.json` | `{version:1, session, title, started, updated, seq, manifest?, cursor?, ended, final?, throwaway?, editor?}` (`editor: "closed"`: see Editor presence) |
| `GET /live/{id}/live.json?after=<seq>&wait=<s>[&lafter=<live seq>]` | long-poll: answers when `seq > after` (or the live layer's seq > `lafter`), or after `wait` (≤ 30) seconds |
| `GET /live/{id}/events` | SSE, `event: state` with the same JSON; closes after `ended` |
| `GET /live/{id}/ws`, `GET /live/{id}/buffers.json` | the live layer (unsaved text, live cursor): see above |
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

`seq` increases on every change (manifest, cursor, editor presence, end). The viewer verifies every manifest and
blob against its hash, so the server (or a proxy) can't change what a viewer sees without
the viewer noticing.

With `public_listen`, a second listener serves only the viewer API (any `/api/` path is 404). That is
the only thing `codeshow live` exposes through tailscale funnel.

## Hosted-mode web pages (`codeshow serve --hosted`)

Server-rendered HTML under the public URL: `/home`, `/signin`, `/auth/github` (+ `/callback`),
`/auth/email` (+ `/sent`, `/verify`), `/signout`, `/dashboard` (keys, sessions, account deletion),
`/admin`, `/terms`, `/abuse`. These are for people, not programs; every POST needs a CSRF token.
See docs/HOSTED.md and docs/SECURITY.md.
