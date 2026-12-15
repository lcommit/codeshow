-- Onboarding checks (config.toml, share/unshare, private files, statusline, auto-start,
-- :Codeshow setup), run by onboarding_test.go in a headless Neovim:
--   nvim --headless --clean -l onboarding.lua <repo> <scratch> <out> <codeshow binary> <cases.json>
-- The real codeshow binary reads/writes the scratch config.toml; HTTP is stubbed.
local repo, tmp, out, bin, cases_file = arg[1], arg[2], arg[3], arg[4], arg[5]
vim.opt.rtp:prepend(repo)
vim.cmd.runtime("plugin/codeshow.lua")
local fails = {}
local function check(name, ok, detail)
  if not ok then fails[#fails + 1] = name .. (detail ~= nil and (": " .. vim.inspect(detail)) or "") end
end
local function write(p, s)
  vim.fn.mkdir(vim.fs.dirname(p), "p")
  local f = assert(io.open(p, "wb")); f:write(s); f:close()
end
local function sh(cmd) return vim.system(cmd, { text = true }):wait() end
local function waitfor(ms, cond) return vim.wait(ms, cond, 10) end

local notes = {}
vim.notify = function(msg, level) notes[#notes + 1] = { msg = msg, level = level } end
local function noted(pat)
  for _, n in ipairs(notes) do
    if n.msg:find(pat) then return n end
  end
end

local cs = require("codeshow")
local config = require("codeshow.config")
local http = require("codeshow.http")
local sync = require("codeshow.sync")

-- 1. The Lua share rule is the Go rule (cases computed by userconfig.Project.Allowed).
local cases = vim.json.decode(table.concat(vim.fn.readfile(cases_file), "\n"))
for i, c in ipairs(cases) do
  local got = config.allowed(c.project, c.rel)
  check("allowed case " .. i, got == c.want, { case = c, lua = got })
end

-- A project in a scratch HOME, configured through config.toml.
local home = vim.env.HOME
local proj = home .. "/src/demo"
write(proj .. "/src/a.go", "package a // SHARED_A\n")
write(proj .. "/src/b.go", "package b // SHARED_B\n")
write(proj .. "/docs/notes.md", "PRIVATE_NOTES_MARKER\n")
write(proj .. "/README.md", "PRIVATE_README_MARKER\n")
write(proj .. "/.env", "TOKEN=ENV_MARKER\n")
sh({ "git", "init", "-q", proj })
local cfgdir = vim.env.XDG_CONFIG_HOME .. "/codeshow"
write(cfgdir .. "/config.toml", ([==[
server = "http://127.0.0.1:1"
theme = "dark"
[[project]]
path = "%s"
only = ["src"]
exclude = []
share = []
auto_start = true
]==]):format(proj))
write(cfgdir .. "/key", "cs_live_testkeytestkeytestkey\n")
vim.uv.fs_chmod(cfgdir .. "/key", 384)

config.setup({ binary = bin, cursor_debounce = 0, rescan_interval = 0, capture_interval = 0 })

-- 2. config.toml through `codeshow config --json`.
check("server from file", config.server() == "http://127.0.0.1:1", config.server())
local rules = config.project_for(proj .. "/src")
check("project rules", rules and rules.root == vim.uv.fs_realpath(proj) and rules.only[1] == "src" and rules.auto_start, rules)
check("no key in config json", not vim.inspect(config.file):find("cs_live_testkey"), config.file)

-- Stub server: record everything that would leave the machine.
local reqs, online = {}, true
http.request = function(o, cb)
  reqs[#reqs + 1] = { method = o.method, url = o.url, json = o.json, body = o.body }
  local res = { status = 200, body = {} }
  if not online then
    res = { status = 0, err = "connection refused" }
  elseif o.url:match("/api/v1/sessions$") then
    res = { status = 201, body = { id = "abcdefghijklmnopqrstuvwxyz", link = "http://x/#live=abc" } }
  elseif o.url:match("/blobs/missing$") then
    res = { status = 200, body = { missing = (o.json and o.json.hashes) or {} } }
  elseif o.url:match("/manifest$") then
    res = { status = 200, body = { manifest = string.rep("a", 64), seq = 1 } }
  elseif o.url:match("/end$") then
    res = { status = 200, body = { final = string.rep("f", 64), link = "http://x/#s=fff" } }
  end
  vim.defer_fn(function() cb(res) end, 5)
end
local function wire()
  local parts = {}
  for _, r in ipairs(reqs) do
    parts[#parts + 1] = r.url .. " " .. vim.json.encode(r.json or vim.NIL) .. " " .. (r.body or "")
  end
  return table.concat(parts, "\n")
end
local function settled()
  return waitfor(5000, function()
    local s = sync.state()
    return s and not s.busy and s.state == "connected" and sync.pending() == 0
  end)
end

-- 2b. (review fix) Starting in a sub-folder of a configured project keeps the project's
-- choices (it used to drop them and share everything), and a folder above a project applies
-- the project's choices to its files.
do
  local r1 = config.rules_for(proj .. "/docs")
  check("subfolder rules", r1 and not config.allowed(r1, "notes.md"), r1)
  local r2 = config.rules_for(proj .. "/src")
  check("subfolder rules src", r2 and config.allowed(r2, "a.go"), r2)
  local r3 = config.rules_for(home .. "/src")
  check("nested rules", r3 and not config.allowed(r3, "demo/docs/notes.md") and not config.allowed(r3, "demo/README.md")
    and config.allowed(r3, "demo/src/a.go") and config.allowed(r3, "other/x.go"), r3)
  check("no project, no rules", config.rules_for(home .. "/elsewhere") == nil)
  vim.cmd("edit " .. proj .. "/docs/notes.md")
  cs.start(proj .. "/docs")
  settled()
  local w0 = wire()
  check("start in an unchosen sub-folder sends none of it", not w0:find("PRIVATE_NOTES") and not w0:find("notes.md"), w0)
  check("sub-folder: nothing shared", next(sync.state().files) == nil, vim.tbl_keys(sync.state().files))
  sync.discard()
  reqs, notes = {}, {}
end

-- 3. Start in the project: only src/ is shared; the rest never reaches the server, not even names.
vim.cmd("edit " .. proj .. "/src/a.go")
cs.start()
settled()
local S = sync.state()
check("started at project root", S and S.root == vim.uv.fs_realpath(proj), S and S.root)
check("src shared", S.files["src/a.go"] and S.files["src/b.go"], vim.tbl_keys(S.files))
check("docs not shared", not S.files["docs/notes.md"] and not S.files["README.md"], vim.tbl_keys(S.files))
check("private count", S.private == 2, S.private) -- README.md, docs/notes.md (.env is a secret)
check("statusline live", cs.statusline() == "● live", cs.statusline())
local first_cursor
for _, r in ipairs(reqs) do if r.url:match("/cursor$") then first_cursor = r.json end end
check("cursor after start names the shared file", type(first_cursor) == "table" and first_cursor.file == "src/a.go", first_cursor)
local w = wire()
check("unchosen names never sent", not w:find("notes.md") and not w:find("README") and not w:find("PRIVATE_"), w)

-- 4. Opening an unshared file: the cursor says "private" and nothing else; a one-line hint.
reqs = {}
vim.cmd("edit " .. proj .. "/docs/notes.md")
vim.api.nvim_exec_autocmds("CursorMoved", {})
waitfor(2000, function() return #reqs > 0 and not sync.state().busy end)
local cur
for _, r in ipairs(reqs) do if r.url:match("/cursor$") then cur = r.json end end
check("private cursor", type(cur) == "table" and cur.private == true and cur.file == nil and cur.line == nil, cur)
check("private reason", (cs.private_reason(0) or ""):find(":Codeshow share"), cs.private_reason(0))
check("still nothing about notes", not wire():find("notes"), wire())
-- Saving a private file sends nothing either.
vim.cmd("silent write")
vim.wait(300)
check("saving a private file sends nothing", not wire():find("PRIVATE_NOTES"), wire())

-- 5. :Codeshow share → saved in config.toml and uploaded now.
reqs = {}
vim.cmd("Codeshow share")
waitfor(5000, function() return sync.state().files["docs/notes.md"] ~= nil end)
settled()
check("shared now", sync.state().files["docs/notes.md"] ~= nil, vim.tbl_keys(sync.state().files))
check("uploaded", wire():find("PRIVATE_NOTES_MARKER", 1, true) ~= nil, wire())
local toml = table.concat(vim.fn.readfile(cfgdir .. "/config.toml"), "\n")
check("saved in config.toml", toml:find('share = %["docs/notes.md"%]'), toml)

-- 6. Secrets are refused with the reason.
notes = {}
cs.share(proj .. "/.env", true)
local n = noted("not shared")
check(".env refused", n and n.msg:find("%.env") and n.level == vim.log.levels.ERROR, notes)
check(".env not uploaded", not wire():find("ENV_MARKER"), wire())

-- 7. :Codeshow unshare removes it from the live view.
reqs = {}
cs.share(proj .. "/src/b.go", false)
waitfor(5000, function() return sync.state().files["src/b.go"] == nil end)
settled()
local deleted = false
for _, r in ipairs(reqs) do
  if r.method == "PATCH" and r.json and type(r.json.delete) == "table" and vim.tbl_contains(r.json.delete, "src/b.go") then deleted = true end
end
check("unshare deletes from the manifest", deleted, wire())

-- 8. Offline: queued, statusline shows it, catches up.
online = false
write(proj .. "/src/a.go", "package a // EDITED_OFFLINE\n")
sync.file_written(proj .. "/src/a.go")
waitfor(3000, function() return sync.state().state == "offline" end)
check("statusline queued", cs.statusline() == "⚠ offline · 1 queued", cs.statusline())
online = true
sync.retry_now()
settled()
check("caught up", sync.state().state == "connected" and wire():find("EDITED_OFFLINE", 1, true), sync.state().state)

-- 9. Stop → "○ off".
cs.stop()
waitfor(3000, function() return sync.state().state == "ended" end)
check("statusline off", cs.statusline() == "○ off", cs.statusline())

-- 10. Auto-start: capture starts → sharing starts; capture ends → it stops.
vim.env.CODESHOW_CAPTURE_FAKE = "!OBS is running"
vim.cmd("edit " .. proj .. "/src/a.go")
sync.discard()
notes = {}
cs._auto_tick()
waitfor(5000, function() local s = sync.state(); return s and s.state == "connected" end)
check("auto-started", sync.state() and sync.state().state == "connected" and noted("OBS is running"), notes)
vim.env.CODESHOW_CAPTURE_FAKE = "none"
cs._auto_tick(); vim.wait(800)
check("one quiet poll does not stop", sync.state().state == "connected", sync.state().state)
cs._auto_tick(); waitfor(3000, function() return sync.state().state == "ended" end)
check("stopped when capture ended", sync.state().state == "ended", sync.state().state)
-- A manual stop during capture is not undone by the poller.
vim.env.CODESHOW_CAPTURE_FAKE = "!OBS is running"
cs._auto_tick(); waitfor(5000, function() return sync.state().state == "connected" end)
cs.stop(); waitfor(3000, function() return sync.state().state == "ended" end)
cs._auto_tick(); vim.wait(800)
check("manual stop respected", sync.state().state == "ended", sync.state().state)
config.options.capture_interval = 60000
check("autostart armed", cs.autostart_refresh() == true)
config.options.capture_interval = 0
check("autostart off when interval is 0", cs.autostart_refresh() == false)

-- 11. Not set up: :Codeshow start offers setup instead of failing.
local asked
vim.ui.select = function(items, opts, cb) asked = opts.prompt; cb(nil, 2) end
os.remove(cfgdir .. "/config.toml")
sync.discard()
config.setup({ binary = bin })
cs.start()
check("offers setup", asked and asked:find("not set up"), asked)

-- 12. :Codeshow setup opens the TUI in a floating terminal.
vim.env.CODESHOW_CAPTURE_FAKE = "none"
local before = #vim.api.nvim_list_wins()
cs.open_setup("setup")
local float, termbuf
waitfor(5000, function()
  for _, win in ipairs(vim.api.nvim_list_wins()) do
    if vim.api.nvim_win_get_config(win).relative ~= "" then float = win end
  end
  if not float then return false end
  termbuf = vim.api.nvim_win_get_buf(float)
  local text = table.concat(vim.api.nvim_buf_get_lines(termbuf, 0, -1, false), "\n")
  return text:find("Screen%-sharing caution") ~= nil
end)
local text = termbuf and table.concat(vim.api.nvim_buf_get_lines(termbuf, 0, -1, false), "\n") or ""
check("setup float shows the TUI", float and vim.bo[termbuf].buftype == "terminal" and text:find("codeshow setup"), text)
if termbuf then
  vim.api.nvim_chan_send(vim.bo[termbuf].channel, "\3") -- ctrl+c: quit setup
  waitfor(5000, function() return #vim.api.nvim_list_wins() == before end)
  check("float closes when setup exits", #vim.api.nvim_list_wins() == before, #vim.api.nvim_list_wins())
end

vim.fn.writefile({ vim.json.encode(fails) }, out)
vim.cmd("qa!")
