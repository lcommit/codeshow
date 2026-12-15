#!/usr/bin/env bash
# Headless Neovim → codeshow server smoke test (real binaries, real HTTP).
#   test/e2e/nvim-smoke.sh            (CS_OUTAGE_MS=30000 by default)
# Proves: initial upload, save + cursor + buffer change reach the server, secrets (.env*, key
# files, a private key inside an innocent name, gitignored files) never reach it, the editor
# keeps working while the server is down, the plugin catches up, and end → frozen snapshot.
set -euo pipefail
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
W="$(mktemp -d)"; trap 'kill $(cat "$W/pid" 2>/dev/null) 2>/dev/null || true; rm -rf "$W"' EXIT
PORT="${CS_PORT:-7791}"
BIN="$W/codeshow"
(cd "$REPO" && go build -o "$BIN" ./cmd/codeshow)

# Scratch project with things that must never leave the machine.
P="$W/project"; mkdir -p "$P/lib" "$P/certs" "$P/build"
cd "$P"; git init -q; git config user.email t@example.test; git config user.name t
printf 'package main\n\nimport "fmt"\n\nfunc main() {\n\tfmt.Println("hi")\n}\n' > main.go
printf 'package lib\n\nfunc Add(a, b int) int { return a + b }\n' > lib/util.go
printf '# demo\n' > README.md
printf 'build/\n' > .gitignore
printf 'API_TOKEN=super-secret-dotenv-value\n' > .env
printf -- '-----BEGIN PRIVATE KEY-----\nsecret-pem-body\n-----END PRIVATE KEY-----\n' > certs/server.key
printf -- '-----BEGIN OPENSSH PRIVATE KEY-----\nsecret-ssh-body\n-----END OPENSSH PRIVATE KEY-----\n' > id_ed25519
printf 'notes\n-----BEGIN RSA PRIVATE KEY-----\nsecret-hidden-rsa\n-----END RSA PRIVATE KEY-----\n' > notes.txt
printf 'gitignored-build-output-secret\n' > build/out.log
printf 'db_password: secret-yaml-value\n' > secrets.yaml
printf '\x7fELF\x00\x01binary' > tool.bin
git add main.go lib/util.go README.md .gitignore && git commit -qm init
untracked_ok="new_untracked.go"; printf 'package main\n// untracked but not ignored\n' > "$untracked_ok"

DATA="$W/data"
# Never read the user's own ~/.config/codeshow (server.toml, key): everything here is scratch.
export XDG_CONFIG_HOME="$W/config"
export XDG_STATE_HOME="$W/state"
start_server() {
  "$BIN" serve --data "$DATA" --listen "127.0.0.1:$PORT" --public-url "http://127.0.0.1:$PORT/" >>"$W/server.log" 2>&1 &
  echo $! > "$W/pid"
  for _ in $(seq 50); do curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && return 0; sleep 0.1; done
  echo "server did not start"; cat "$W/server.log"; exit 1
}
start_server
KEY="$(cat "$DATA/initial-key")"

export CS_SERVER="http://127.0.0.1:$PORT" CODESHOW_KEY="$KEY" CS_PROJECT="$P" CS_RESULT="$W/result.json"
export CS_STOP_CMD="kill \$(cat '$W/pid')" CS_OUTAGE_MS="${CS_OUTAGE_MS:-30000}"
export CS_START_CMD="'$BIN' serve --data '$DATA' --listen 127.0.0.1:$PORT --public-url http://127.0.0.1:$PORT/ >>'$W/server.log' 2>&1 & echo \$! > '$W/pid'; sleep 0.3"
nvim --headless --clean -n -i NONE --cmd "set rtp^=$REPO" --cmd "runtime plugin/codeshow.lua" \
  -c "luafile $REPO/test/e2e/nvim_driver.lua" 2>"$W/nvim.log" || true

echo "--- driver"; cat "$W/nvim.log" | sed 's/cs_live_[a-z0-9]*/cs_live_<redacted>/g'
python3 - "$W/result.json" "$DATA" "$PORT" "$KEY" "$W/server.log" <<'PY'
import json, sys, os, urllib.request, hashlib
res_path, data, port, key, slog = sys.argv[1:]
r = json.load(open(res_path))
fails = []
def check(cond, msg):
    print(("PASS " if cond else "FAIL ") + msg)
    if not cond: fails.append(msg)
check(r.get("ok"), "driver finished without timeouts (%s)" % r.get("error"))
base = "http://127.0.0.1:%s" % port
live = json.load(urllib.request.urlopen("%s/live/%s/live.json" % (base, r["session"])))
check(live["ended"] and live["final"], "session ended with a final snapshot")
mb = urllib.request.urlopen("%s/snapshots/%s/manifest.json" % (base, live["final"])).read()
check(hashlib.sha256(mb).hexdigest() == live["final"], "final manifest hash matches its id")
m = json.loads(mb)
paths = [f["path"] for f in m["files"]]
print("     shared:", paths)
check(sorted(paths) == sorted([".gitignore", "README.md", "lib/util.go", "main.go", "new_untracked.go"]), "exactly the expected files are shared")
main = [f for f in m["files"] if f["path"] == "main.go"][0]
body = urllib.request.urlopen("%s/snapshots/%s/blobs/%s" % (base, live["final"], main["sha256"])).read().decode()
check("edited by the smoke test" in body and r.get("last_line","") in body, "final main.go has the online and the last offline edit")
# No secret byte sequence anywhere in the data dir (db + blobs).
secrets = [b"super-secret-dotenv-value", b"secret-pem-body", b"secret-ssh-body", b"secret-hidden-rsa",
           b"gitignored-build-output-secret", b"secret-yaml-value", b"nvim-wrote-this-secret", b"ELF"]
leaks = []
for root, _, files in os.walk(data):
    for fn in files:
        if fn == "initial-key": continue
        b = open(os.path.join(root, fn), "rb").read()
        for s in secrets:
            if s in b: leaks.append((fn, s))
check(not leaks, "no secret content in the server data dir %s" % leaks)
o = r["outage"]
check(o["state"] == "offline" and o["queued"] > 0, "during the outage: state offline, %d changes queued" % o["queued"])
check(o["max_write_ms"] < 100, ":w never blocked (max %.1f ms over %d writes)" % (o["max_write_ms"], o["writes"]))
check(o["max_loop_gap_ms"] < 150, "event loop never stalled (max gap %.1f ms, gaps >100ms: %d)" % (o["max_loop_gap_ms"], o["gaps_over_100ms"]))
check(r["catchup_ms"] < 15000, "caught up %.1f s after the server returned" % (r["catchup_ms"]/1000))
check(key not in open(slog).read(), "server log never contains the key")
json.dump({"result": r, "shared": paths, "leaks": leaks}, open(os.environ.get("CS_REPORT", "/dev/null"), "w"), indent=1)
sys.exit(1 if fails else 0)
PY
