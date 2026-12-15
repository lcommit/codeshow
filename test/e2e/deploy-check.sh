#!/usr/bin/env bash
# Checks a running deployment end to end through its public URL with headless Neovim:
# :checkhealth, start, edit + :w, cursor, stop → frozen snapshot verified over HTTPS. Live updates
# are checked THROUGH THE PUBLIC URL THE PRINTED LINK USES (D176): the update stream
# (live/<id>/events, server-sent events) and the long-poll the viewer uses (live.json?after=…)
# must each deliver a save within 5 s, and (with Playwright) the viewer page itself must show it.
# A proxy that buffers or compresses the stream (Caddy `encode`) fails here. Live typing (D190):
# the editor's WebSocket (codeshow agent, on the server address) and the viewer page's WebSocket
# (on the public link) must both connect, and unsaved typing must reach the page within 5 s.
# Uses a temporary key that is revoked at the end. Leaves one small session titled
# "codeshow-deploy-check" in the server's data (harmless; frozen).
#   test/e2e/deploy-check.sh https://host [--config ~/.config/codeshow/server.toml] [--data DIR]
# Playwright: PLAYWRIGHT_DIR (default ~/.cache/codeshow-lite/playwright); skipped if missing.
set -euo pipefail
URL="${1:?server URL}"; shift
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CS="${CODESHOW_BIN:-codeshow}"
W="$(mktemp -d)"; trap 'rm -rf "$W"' EXIT
KEY="$("$CS" keys new --name deploy-check --expires 1h "$@" 2>/dev/null)"
KID="$("$CS" keys list "$@" | awk '$3=="deploy-check" && $NF=="active"{print $1}' | tail -1)"
revoke() { "$CS" keys revoke "$KID" "$@" >/dev/null && echo "temporary key $KID revoked"; }
trap 'revoke "$@"; rm -rf "$W"' EXIT
P="$W/codeshow-deploy-check"; mkdir -p "$P"; cd "$P"; git init -q
printf 'package main\n\nfunc main() {}\n' > main.go; printf 'SECRET=deploy-check-secret\n' > .env
cat > "$W/drive.lua" <<'LUA'
local cs = require("codeshow")
local W = vim.env.CS_W
-- :checkhealth's text. Neovim 0.13 fills the buffer asynchronously: wait until it stops growing.
local function checkhealth_text()
  vim.cmd("checkhealth codeshow")
  local n, since = -1, vim.uv.now()
  vim.wait(15000, function()
    local c = vim.api.nvim_buf_line_count(0)
    if c ~= n then
      n, since = c, vim.uv.now()
    end
    return c > 3 and vim.uv.now() - since > 300
  end, 20)
  return table.concat(vim.api.nvim_buf_get_lines(0, 0, -1, false), "\n")
end
cs.setup({ server = vim.env.CS_URL, rescan_interval = 0, cursor_debounce = 50, copy_link_on_start = false, binary = vim.env.CS_BIN })
local health = checkhealth_text()
vim.cmd("bwipeout!")
vim.cmd("edit main.go")
vim.cmd("Codeshow start")
local function synced() local s = cs.status() return s.state == "connected" and s.queued == 0 and s.in_flight == 0 end
local function flag(name) return vim.uv.fs_stat(W .. "/" .. name) ~= nil end
local function put(name, s) local f = io.open(W .. "/" .. name, "w"); f:write(s or ""); f:close() end
local ok1 = vim.wait(20000, synced, 50)
put("live", vim.json.encode({ live = cs.status().live_link, session = cs.status().session }))
-- The watchers (update stream, long-poll, viewer page) are connected: save an edit, note when.
local saves = {}
for i, marker in ipairs({ "deploy-check-stream", "deploy-check-page" }) do
  vim.wait(30000, function() return flag("go" .. i) end, 50)
  vim.api.nvim_buf_set_lines(0, -1, -1, false, { "// " .. marker })
  vim.cmd("write")
  saves[i] = vim.uv.now()
  vim.wait(10000, synced, 20)
  put("saved" .. i, tostring(os.time()))
end
-- Unsaved typing (not saved): the viewer page must show it over the live layer.
vim.wait(30000, function() return flag("go3") end, 50)
local live_mode = cs.status().live
vim.api.nvim_buf_set_lines(0, -1, -1, false, { "// deploy-check-typing" })
vim.wait(10000, function() return flag("seen3") end, 50)
vim.cmd("silent edit!")
vim.api.nvim_win_set_cursor(0, { 3, 0 })
vim.cmd("doautocmd CursorMoved")
local ok2 = vim.wait(10000, synced, 50)
local live = cs.status().live_link
vim.wait(30000, function() return flag("done") end, 50)
vim.cmd("Codeshow stop")
local ok3 = vim.wait(10000, function() return cs.status().state == "ended" end, 50)
local f = io.open(vim.env.CS_OUT, "w")
f:write(vim.json.encode({ live_mode = live_mode or vim.NIL, health = health, synced = ok1 and ok2, ended = ok3, live = live, frozen = cs.status().frozen_link, session = cs.status().session }))
f:close()
vim.cmd("qa!")
LUA
# The viewer page through the public link (Playwright, if available): shows a save within 5 s.
PW="${PLAYWRIGHT_DIR:-$HOME/.cache/codeshow-lite/playwright}"
cat > "$W/page.mjs" <<'JS'
import { createRequire } from 'node:module';
import fs from 'node:fs';
const [pwDir, W] = process.argv.slice(2);
const req = createRequire(pwDir + '/');
process.env.PLAYWRIGHT_BROWSERS_PATH ||= pwDir + '/browsers';
const { chromium } = req('playwright');
const wait = (ms) => new Promise(r => setTimeout(r, ms));
const { live } = JSON.parse(fs.readFileSync(W + '/live', 'utf8'));
const browser = await chromium.launch();
const page = await browser.newPage();
await page.goto(live);
let out = { opened: false, updated: false };
try {
	await page.getByText('main.go').first().click({ timeout: 15000 });
	await page.waitForSelector('.cm-content', { timeout: 15000 });
	out.opened = true;
	while (!fs.existsSync(W + '/saved1')) await wait(50);
	await wait(300);
	fs.writeFileSync(W + '/go2', '');
	const t0 = Date.now();
	await page.waitForFunction(() => document.querySelector('.cm-content')?.textContent.includes('deploy-check-page'), null, { timeout: 5000 });
	out.updated = true;
	out.ms = Date.now() - t0;
	out.transport = await page.getAttribute('#app', 'data-transport');
	fs.writeFileSync(W + '/go3', '');
	const t1 = Date.now();
	await page.waitForFunction(() => document.querySelector('.cm-content')?.textContent.includes('deploy-check-typing'), null, { timeout: 5000 });
	out.typed_ms = Date.now() - t1;
} catch (e) {
	out.error = String(e.message || e).split('\n')[0];
}
for (const f of ['go2', 'go3', 'seen3']) { if (!fs.existsSync(W + '/' + f)) fs.writeFileSync(W + '/' + f, ''); }
fs.writeFileSync(W + '/page.json', JSON.stringify(out));
await browser.close();
JS
export XDG_STATE_HOME="$W/state" # never the real ~/.local/state/codeshow
CS_BIN="$(command -v "$CS")" CS_URL="$URL" CODESHOW_KEY="$KEY" CS_OUT="$W/out.json" CS_W="$W" nvim --headless --clean -n -i NONE \
  --cmd "set rtp^=$REPO" --cmd "runtime plugin/codeshow.lua" -c "luafile $W/drive.lua" >/dev/null 2>&1 &
NVIM_PID=$!
python3 - "$W" "$PW" <<'PY' || true
import json, os, sys, threading, time, urllib.request, subprocess
W, pw = sys.argv[1], sys.argv[2]
def wait_for(name, secs=40):
    t = time.time()
    while not os.path.exists(os.path.join(W, name)):
        if time.time() - t > secs: return False
        time.sleep(0.05)
    return True
res = {"stream_ms": None, "poll_ms": None}
if not wait_for("live"):
    json.dump(res, open(os.path.join(W, "watch.json"), "w")); sys.exit(0)
info = json.load(open(os.path.join(W, "live")))
view = info["live"].split("#")[0].rstrip("/")
sid = info["session"]
first = json.load(urllib.request.urlopen("%s/live/%s/live.json" % (view, sid), timeout=10))
seq0, man0 = first["seq"], first.get("manifest")
saved_at = {}
def stream():  # the update stream (server-sent events), read as it arrives
    try:
        r = urllib.request.urlopen(urllib.request.Request("%s/live/%s/events" % (view, sid), headers={"Accept": "text/event-stream"}), timeout=30)
        buf = b""
        while True:
            line = r.readline()
            if not line: return
            if line.startswith(b"data: "):
                st = json.loads(line[6:])
                if st.get("manifest") and st["manifest"] != man0 and "t" in saved_at:
                    res["stream_ms"] = int((time.time() - saved_at["t"]) * 1000); return
    except Exception as e:
        res["stream_error"] = str(e)
def poll():  # the viewer's long-poll
    try:
        st = json.load(urllib.request.urlopen("%s/live/%s/live.json?after=%d&wait=25" % (view, sid, seq0), timeout=30))
        while not (st.get("manifest") and st["manifest"] != man0):
            st = json.load(urllib.request.urlopen("%s/live/%s/live.json?after=%d&wait=25" % (view, sid, st["seq"]), timeout=30))
        res["poll_ms"] = int((time.time() - saved_at["t"]) * 1000) if "t" in saved_at else 0
    except Exception as e:
        res["poll_error"] = str(e)
ths = [threading.Thread(target=stream, daemon=True), threading.Thread(target=poll, daemon=True)]
for th in ths: th.start()
time.sleep(1.0)  # both connected (the stream has sent its first state)
saved_at["t"] = time.time()
open(os.path.join(W, "go1"), "w").close()
for th in ths: th.join(timeout=8)
page = None
if os.path.exists(os.path.join(pw, "node_modules", "playwright")):
    subprocess.run(["node", os.path.join(W, "page.mjs"), pw, W], timeout=90, capture_output=True)
    try: page = json.load(open(os.path.join(W, "page.json")))
    except Exception: page = {"error": "no result"}
else:
    open(os.path.join(W, "go2"), "w").close()
res["page"] = page
json.dump(res, open(os.path.join(W, "watch.json"), "w"))
PY
touch "$W/go2" "$W/go3" "$W/seen3" "$W/done"
wait "$NVIM_PID" || true
python3 - "$W/out.json" "$URL" "$KEY" "$W/watch.json" <<'PY'
import json, sys, urllib.request, hashlib
out, url, key = json.load(open(sys.argv[1])), sys.argv[2].rstrip('/'), sys.argv[3]
watch = json.load(open(sys.argv[4]))
fails = []
def check(c, m):
    print(("PASS " if c else "FAIL ") + m)
    if not c: fails.append(m)
h = out["health"]
check("reachable; key accepted" in h and key not in h, ":checkhealth codeshow: server reachable, key accepted, key not printed")
print("     " + "\n     ".join(l for l in h.splitlines() if l.strip().startswith(("- OK", "- WARNING", "- ERROR", "OK", "WARNING", "ERROR")))[:900])
check(out["synced"], "start + edit + :w + cursor synced over HTTPS")
check(out.get("live_mode") == "ws", "editor live channel (codeshow agent) on a WebSocket via the server address (%s)" % out.get("live_mode"))
s, p = watch.get("stream_ms"), watch.get("poll_ms")
check(s is not None and s <= 5000, "update stream (events) via the public link delivered the save in %s ms %s" % (s, watch.get("stream_error", "")))
check(p is not None and p <= 5000, "long-poll (live.json) via the public link delivered the save in %s ms %s" % (p, watch.get("poll_error", "")))
pg = watch.get("page")
if pg is None:
    print("SKIP viewer page (no Playwright in PLAYWRIGHT_DIR)")
else:
    check(pg.get("opened") and pg.get("updated"), "viewer page via the public link showed the save in %s ms %s" % (pg.get("ms"), pg.get("error", "")))
    check(pg.get("transport") == "ws", "viewer page live over a WebSocket via the public link (transport: %s)" % pg.get("transport"))
    check(pg.get("typed_ms") is not None and pg["typed_ms"] <= 5000, "viewer page showed unsaved typing in %s ms" % pg.get("typed_ms"))
check(out["ended"] and out["frozen"], "stop froze the session: %s" % out.get("frozen"))
final = out["frozen"].split("#s=")[1]
# The viewer lives where the printed link says (e.g. <host>/session/ behind a path-routing proxy).
view = out["frozen"].split("#")[0].rstrip("/")
live = json.load(urllib.request.urlopen("%s/live/%s/live.json" % (view, out["session"])))
check(live["ended"] and live["final"] == final, "live.json (via proxy) reports ended + final")
mb = urllib.request.urlopen("%s/snapshots/%s/manifest.json" % (view, final)).read()
m = json.loads(mb)
check(hashlib.sha256(mb).hexdigest() == final, "frozen manifest verifies over HTTPS")
check([f["path"] for f in m["files"]] == ["main.go"], ".env not shared (files: %s)" % [f["path"] for f in m["files"]])
idx = urllib.request.urlopen(view + "/").read().decode()
check("codeshow viewer" in idx and "Content-Security-Policy" in idx, "viewer index served over HTTPS")
sys.exit(1 if fails else 0)
PY
