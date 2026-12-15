#!/usr/bin/env bash
# Checks a running deployment end to end through its public (here: tailnet) URL with headless
# Neovim: :checkhealth, start, edit + :w, cursor, stop → frozen snapshot verified over HTTPS.
# Uses a temporary key that is revoked at the end. Leaves one small session titled
# "codeshow-deploy-check" in the server's data (harmless; frozen).
#   test/e2e/deploy-check.sh https://host:8451 [--config ~/.config/codeshow/server.toml]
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
cs.setup({ server = vim.env.CS_URL, rescan_interval = 0, cursor_debounce = 50 })
vim.cmd("checkhealth codeshow")
local health = table.concat(vim.api.nvim_buf_get_lines(0, 0, -1, false), "\n")
vim.cmd("bwipeout!")
vim.cmd("edit main.go")
vim.cmd("Codeshow start")
local function synced() local s = cs.status() return s.state == "connected" and s.queued == 0 and s.in_flight == 0 end
local ok1 = vim.wait(20000, synced, 50)
vim.api.nvim_buf_set_lines(0, -1, -1, false, { "// deploy-check edit" })
vim.cmd("write")
vim.api.nvim_win_set_cursor(0, { 3, 0 })
vim.cmd("doautocmd CursorMoved")
local ok2 = vim.wait(10000, synced, 50)
local live = cs.status().live_link
vim.cmd("Codeshow stop")
local ok3 = vim.wait(10000, function() return cs.status().state == "ended" end, 50)
local f = io.open(vim.env.CS_OUT, "w")
f:write(vim.json.encode({ health = health, synced = ok1 and ok2, ended = ok3, live = live, frozen = cs.status().frozen_link, session = cs.status().session }))
f:close()
vim.cmd("qa!")
LUA
CS_URL="$URL" CODESHOW_KEY="$KEY" CS_OUT="$W/out.json" nvim --headless --clean -n -i NONE \
  --cmd "set rtp^=$REPO" --cmd "runtime plugin/codeshow.lua" -c "luafile $W/drive.lua" >/dev/null 2>&1 || true
python3 - "$W/out.json" "$URL" "$KEY" <<'PY'
import json, sys, urllib.request, hashlib
out, url, key = json.load(open(sys.argv[1])), sys.argv[2].rstrip('/'), sys.argv[3]
fails = []
def check(c, m):
    print(("PASS " if c else "FAIL ") + m)
    if not c: fails.append(m)
h = out["health"]
check("reachable; key accepted" in h and key not in h, ":checkhealth codeshow: server reachable, key accepted, key not printed")
print("     " + "\n     ".join(l for l in h.splitlines() if l.strip().startswith(("- OK", "- WARNING", "- ERROR", "OK", "WARNING", "ERROR")))[:900])
check(out["synced"], "start + edit + :w + cursor synced over HTTPS")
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
