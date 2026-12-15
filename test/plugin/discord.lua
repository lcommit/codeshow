-- :Codeshow discord against a REAL codeshow server in Discord mode and a fake Discord, run by
-- discord_test.go:
--   nvim --headless --clean -l discord.lua <repo> <out> <codeshow binary> <mode>
-- mode "main":    sign in (the codeshow program + a scripted browser), start, edit; an Activity
--                 viewer (curl, as the Activity would) binds and follows; stop deletes; the token
--                 never in argv, messages, status or :checkhealth output.
-- mode "signout": :Codeshow discord signout.
-- Environment: CS_RELAY (the server), CS_FAKE (the fake Discord), CS_STREAMER, CS_VIEWER.
local repo, out, bin, mode = arg[1], arg[2], arg[3], arg[4] or "main"
vim.opt.rtp:prepend(repo)
vim.cmd.runtime("plugin/codeshow.lua")

local RELAY, FAKE = vim.env.CS_RELAY, vim.env.CS_FAKE
local STREAMER, VIEWER = vim.env.CS_STREAMER, vim.env.CS_VIEWER

local fails = {}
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
local function check(name, ok, detail)
  if not ok then
    fails[#fails + 1] = name .. (detail ~= nil and (": " .. vim.inspect(detail)) or "")
  end
  return ok
end
local function write(p, s)
  vim.fn.mkdir(vim.fs.dirname(p), "p")
  local f = assert(io.open(p, "wb")); f:write(s); f:close()
end
local function waitfor(ms, cond) return vim.wait(ms, cond, 20) end
local function emit(line)
  io.stdout:write(line .. "\n")
  io.stdout:flush()
end

local spawned = {}
local real_spawn = vim.uv.spawn
vim.uv.spawn = function(cmd, opts, cb)
  spawned[#spawned + 1] = table.concat(vim.list_extend({ cmd }, opts and opts.args or {}), " ")
  return real_spawn(cmd, opts, cb)
end
local notes = {}
local real_notify = vim.notify
vim.notify = function(msg, level, o)
  notes[#notes + 1] = { msg = tostring(msg), level = level }
  return real_notify(msg, level, o)
end
local function noted(pat)
  for _, n in ipairs(notes) do
    if n.msg:find(pat) then return n end
  end
end
vim.ui.select = function(_, _, cb) cb(nil, nil) end

local config = require("codeshow.config")
local sync = require("codeshow.sync")
local function state() return sync.state() and sync.state().state end

-- curl as the Activity / the fake's control API (test-only credentials; never the push token).
local function call(method, url, body, token)
  local args = { "curl", "-s", "-X", method, "-w", "\n%{http_code}", "-H", "Content-Type: application/json" }
  if token then vim.list_extend(args, { "-H", "Authorization: Bearer " .. token }) end
  if body then vim.list_extend(args, { "--data-binary", vim.json.encode(body) }) end
  args[#args + 1] = url
  local r = vim.system(args, { text = true }):wait(30000)
  local b, code = (r.stdout or ""):match("^(.*)\n(%d+)$")
  local ok, j = pcall(vim.json.decode, b or "")
  return tonumber(code), ok and j or b
end
local function activity(user, instance)
  local _, c = call("POST", FAKE .. "/_fake/code", { user = user })
  local code, r = call("POST", RELAY .. "/discord/api/token", { code = c.code, instance_id = instance })
  check("activity sign-in " .. user, code == 200 and type(r) == "table", { code, r })
  return type(r) == "table" and r.token or nil
end
local function blob_text(act, live, path)
  local code, m = call("GET", RELAY .. "/discord/snapshots/" .. live.manifest .. "/manifest.json", nil, act)
  if code ~= 200 then return nil end
  for _, f in ipairs(m.files or {}) do
    if f.path == path then
      local r = vim.system({ "curl", "-s", "-H", "Authorization: Bearer " .. act,
        RELAY .. "/discord/snapshots/" .. live.manifest .. "/blobs/" .. f.sha256 }, { text = true }):wait(10000)
      return r.stdout
    end
  end
end

local home = vim.env.HOME
local proj = home .. "/src/demo"
local cfgdir = vim.env.XDG_CONFIG_HOME .. "/codeshow"
write(cfgdir .. "/config.toml", ('server = "%s"\ndiscord_server = "%s"\ntheme = "dark"\n'):format(RELAY, RELAY))
config.setup({ binary = bin, cursor_debounce = 0, rescan_interval = 0, capture_interval = 0, copy_link_on_start = false })

if mode == "signout" then
  vim.cmd("Codeshow discord signout")
  check("signout message", waitfor(20000, function() return noted("signed out of Discord") ~= nil end), notes)
  check("signout revoked", noted("revoked") ~= nil, notes)
  vim.fn.writefile({ vim.json.encode(fails) }, out)
  vim.cmd("qa!")
end

write(proj .. "/main.go", "package main // DISCORD_SHARED_MARKER\n")
write(proj .. "/.env", "TOKEN=ENV_SECRET_MARKER_7731\n")
vim.system({ "git", "init", "-q", proj }):wait()

-- Completion offers the subcommand.
check("completion", vim.tbl_contains(require("codeshow").complete("dis", "Codeshow dis"), "discord"))
check("completion 2", vim.tbl_contains(require("codeshow").complete("sig", "Codeshow discord sig"), "signin"))

-- 1. :Codeshow discord with no token: signs in (browser), then starts.
vim.cmd("edit " .. proj .. "/main.go")
vim.cmd("Codeshow discord")
local ok = waitfor(40000, function()
  return state() == "connected" and sync.pending() == 0 and not sync.state().busy
end)
check("signed in and connected", ok, { state(), sync.state() and sync.state().last_error, vim.tbl_map(function(n) return n.msg end, notes) })
check("signed-in message", noted("signed in with Discord as Stream Er") ~= nil, vim.tbl_map(function(n) return n.msg end, notes))
check("live message", noted("live in Discord as Stream Er") ~= nil)
local S = sync.state() or {}
check("server is the relay", S.server == RELAY .. "/discord", S.server)
check("no link", S.link == nil, S.link)
local id = S.session
if id then emit("SESSION:" .. id) end

local cs = require("codeshow")
local st = cs.status()
check("status discord", st.discord and st.throwaway, st)
check("statusline", cs.statusline() == "● live (discord · throwaway)", cs.statusline())
cs.print_status()
local msgs = vim.api.nvim_exec2("messages", { output = true }).output
check(":Codeshow status kind", msgs:find("discord · throwaway", 1, true) ~= nil, msgs)

-- 2. The Activity: the streamer opens it (auto-binds), a viewer in the same instance follows.
call("POST", FAKE .. "/_fake/instance", { instance = "inst-1", users = { STREAMER, VIEWER } })
local actS, actV = activity(STREAMER, "inst-1"), activity(VIEWER, "inst-1")
local code, inst = call("GET", RELAY .. "/discord/api/instance", nil, actS)
check("streamer state", code == 200 and inst.you.streamer and #inst.you.live == 1 and #inst.you.bound == 0, inst)
code, inst = call("POST", RELAY .. "/discord/api/bind", vim.empty_dict(), actS)
check("bind", code == 200 and #inst.sessions == 1 and inst.sessions[1].id == id, { code, inst })
code, inst = call("GET", RELAY .. "/discord/api/instance", nil, actV)
check("viewer sees it", code == 200 and #inst.sessions == 1 and inst.sessions[1].user.name == "Stream Er", inst)
local live
code, live = call("GET", RELAY .. "/discord/live/" .. tostring(id) .. "/live.json", nil, actV)
check("viewer reads live.json", code == 200 and live.manifest, { code, live })
check("viewer reads the code", (blob_text(actV, live, "main.go") or ""):find("DISCORD_SHARED_MARKER") ~= nil)
check(".env not shared", blob_text(actV, live, ".env") == nil)
-- The public routes never serve it.
code = call("GET", RELAY .. "/live/" .. tostring(id) .. "/live.json")
check("not public", code == 404, code)

-- 3. Edit: the viewer sees the change.
vim.api.nvim_buf_set_lines(0, 0, -1, false, { "package main // DISCORD_EDIT_MARKER" })
vim.cmd("write")
local seen = waitfor(20000, function()
  local c, l = call("GET", RELAY .. "/discord/live/" .. id .. "/live.json", nil, actV)
  return c == 200 and l.manifest ~= live.manifest and (blob_text(actV, l, "main.go") or ""):find("DISCORD_EDIT_MARKER") ~= nil
end)
check("viewer sees the edit", seen)

-- 4. :checkhealth mentions the Discord sign-in, never the token.
local health = checkhealth_text()
check("checkhealth Discord", health:find("signed in with Discord as Stream Er", 1, true) ~= nil and health:find("0600", 1, true) ~= nil, health)
vim.cmd("bwipeout!")

-- 5. Stop: the session is deleted; the viewer gets 404 and the instance is empty.
vim.cmd("Codeshow stop")
check("stopped", waitfor(20000, function() return state() == "ended" end), { state(), sync.state().last_error })
check("deleted message", noted("session deleted") ~= nil)
code = call("GET", RELAY .. "/discord/live/" .. id .. "/live.json", nil, actV)
check("viewer 404 after stop", code == 404, code)
code, inst = call("GET", RELAY .. "/discord/api/instance", nil, actV)
check("instance empty after stop", code == 200 and #inst.sessions == 0, inst)

-- The token is never on screen or in argv.
local f = io.open(cfgdir .. "/discord-token", "rb")
local tok = f and vim.trim(f:read("*a")) or ""
if f then f:close() end
check("token file", tok:match("^cs_dsc_") ~= nil)
local function leaks(s) return tok ~= "" and s:find(tok:sub(8), 1, true) ~= nil end
msgs = vim.api.nvim_exec2("messages", { output = true }).output
check("token not in :messages", not leaks(msgs))
for _, n in ipairs(notes) do
  check("token not in a message", not leaks(n.msg))
end
check("token not in status", not leaks(vim.inspect(cs.status())))
check("token not in health", not leaks(health))
for _, a in ipairs(spawned) do
  check("token not in argv", not leaks(a), a:sub(1, 60))
end

vim.fn.writefile({ vim.json.encode(fails) }, out)
vim.cmd("qa!")
