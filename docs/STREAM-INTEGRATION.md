# Integrating codeshow with a streaming tool

This describes how a stream controller, such as the author's own `stream` tool on the laptop, can
drive codeshow. Nothing here is implemented in that tool yet. These are the hook points and the
exact calls, all of which exist and are exercised by `test/e2e/full.mjs`.

There are two ways to reach codeshow:

1. **Through the running Neovim** (preferred). The plugin owns the session, the exclusions and
   the offline queue, so the tool just asks it to start and stop and reads its status. Neovim
   listens on an RPC socket.
2. **Through the server API** with a key. Use it when Neovim is not running, for example to
   freeze a forgotten session at the end of a stream or to list links for the description.

## A fixed Neovim socket

In the streamer's Neovim config, open a well-known socket so the tool can find it:

```lua
-- init.lua
local sock = (vim.env.XDG_RUNTIME_DIR or vim.fn.stdpath("run")) .. "/nvim-stream.sock"
pcall(vim.fn.serverstart, sock)   -- fails harmlessly if another Neovim already owns it
```

From the tool (any language), one call per action, with the result as JSON:

```sh
NV="${XDG_RUNTIME_DIR:-/tmp}/nvim-stream.sock"
# status: {state, link, live_link, frozen_link, queued, files, excluded, last_error, key (prefix)}
nvim --server "$NV" --remote-expr 'luaeval("vim.json.encode(require(\"codeshow\").status())")'
# start sharing a folder (default: git root of the current buffer)
nvim --server "$NV" --remote-expr 'luaeval("require(\"codeshow\").start(\"/home/me/src/project\") or 0")'
# stop: freezes the snapshot; viewers switch to the frozen link
nvim --server "$NV" --remote-expr 'luaeval("require(\"codeshow\").stop() and 1 or 0")'
```

Every call returns at once: the plugin never waits on the network, so a down server never hangs
the stream tool. The e2e test measured round trips under 50 ms during a 30 s server outage.

## Hook points

### 1. Setup review: `code view: <folder> → <link>`

When the tool shows its pre-stream review, add one line for codeshow:

- **folder:** the project to share. Use the current Neovim buffer's git root, or the tool's own
  project setting.
- **link:** start sharing *during setup*, not at go-live. Then the live link already exists, and
  the review line and the stream description can show it. Nobody has the link before you publish
  it, so sharing a few minutes early exposes nothing.

```text
code view: ~/src/project → https://codeshow.example.com/#live=k3x…   (5 files, 6 not shared)
```

Read `status()`:
- `state` should be `connected` with `queued` 0;
- `files` and `excluded` are useful to show;
- `state = "unauthorized"` or `last_error` should make the review show a red line.

You can also show `:Codeshow status`'s "not shared" list. It is exactly what the publish review
shows.

For a pre-flight check without starting a session, ask the server who the key belongs to:

```sh
curl -fsS -H @<(printf 'Authorization: Bearer %s\n' "$(cat ~/.config/codeshow/key)") \
  https://codeshow.example.com/api/v1/whoami        # 200 = key ok; 401 body says why
```

### 2. Go-live

If setup already started codeshow, there is nothing to do. Otherwise call `start` and wait for
`state == "connected"`, polling `status()` every 500 ms for up to about 20 s. Don't block the
stream on it. If the server is unreachable, the plugin keeps everything queued and catches up on
its own; show `offline, queued N` in the tool's status area.

### 3. Stream end: freeze

Call `stop()`. The plugin sends the end request (and retries it if the network is flaky). The
server freezes the last state into a content-addressed snapshot, and every open viewer tab
switches to it. Then poll `status()` until `state == "ended"` and read `frozen_link`.

If Neovim is already closed, freeze through the server (ends every live session of the key's
account):

```sh
CODESHOW_SERVER=https://codeshow.example.com codeshow end        # key: $CODESHOW_KEY or ~/.config/codeshow/key
```

As a last resort, the server freezes sessions with no activity for `idle_end` (12 h).

### 4. Link in the description

- **While live:** the `live_link` from step 1.
- **After the stream:** the `frozen_link`. It never changes and keeps working, and the viewer
  verifies its hash. Update the VOD description with it.

To find links without Neovim, for example from a scheduled job, give the tool its own
**read-private** key. It can list sessions but cannot push. In a hosted dashboard, create it with
only the read-private scope; on your own server, run
`codeshow keys new --name stream-tool --scopes read-private`.

```sh
curl -fsS -H @<(printf 'Authorization: Bearer %s\n' "$STREAM_TOOL_KEY") \
  https://codeshow.example.com/api/v1/sessions
# {"sessions":[{"id":"…","title":"project","started":"…","ended":true,
#               "link":"…#live=…","final":"<sha256>","frozen_link":"…#s=<sha256>"}, …]}
```

### 5. Optional: publish the frozen snapshot to GitHub Pages

`codeshow publish` makes a permanent static copy on Pages. It is interactive on purpose (a
full-screen review), so the tool should **not** run it automatically. At most, it should remind
the streamer: "run `codeshow publish` to archive this snapshot on Pages".

## Failure modes the tool should expect

| status() shows | meaning | what the tool should do |
|---|---|---|
| `offline`, `queued N` | server unreachable; changes queued | keep streaming; show it; it catches up |
| `throttled` | server rate limit (hosted) | same as offline |
| `unauthorized` + `last_error` | key revoked, expired or account suspended | red line in the review; the streamer needs a new key |
| `error` + `last_error` | a quota (storage, live sessions, project size) or a takedown | show the message; it names the limit |
| `ended` | frozen; `frozen_link` set | put the link in the description |
| `off` | codeshow not started in this Neovim | start it, or skip the code view |

## Keys for a streaming setup

- One key per machine (`laptop`, `stream-tool`) with an expiry, so each can be revoked alone.
- The plugin reads `~/.config/codeshow/key` (0600) or `$CODESHOW_KEY`. The tool should never
  print it; show the prefix from `status().key` instead.
- If a key leaks on stream, revoke it in the dashboard (or `codeshow keys revoke <prefix>`). The
  plugin stops at its next save and says so.
