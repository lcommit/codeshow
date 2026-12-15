-- Throwaway-session checks against REAL codeshow servers, run by throwaway_test.go:
--   nvim --headless --clean -l throwaway.lua <repo> <out> <codeshow binary> <mode>
-- mode "main":  anonymous start (prompt answered here), keyed --throwaway, keep_snapshot from
--               config.toml / setup(), stop deletes, offline queueing, expiry → clear message and
--               no silent new session, the token never in argv / messages / status.
-- mode "leave": start an anonymous throwaway session and quit: VimLeavePre must delete it.
-- Environment: CS_SERVER_A (idle 30m), CS_SERVER_B (idle 2s), CS_KEY_A, CS_KEY_B (scratch keys).
-- Tokens are reported to the Go side on stdout ("TOKEN:…", kept in memory there) so it can
-- byte-search the scratch HOME/XDG/TMPDIR for them; they are never written to a file here.
local repo, out, bin, mode = arg[1], arg[2], arg[3], arg[4] or "main"
vim.opt.rtp:prepend(repo)
vim.cmd.runtime("plugin/codeshow.lua")

local A, B = vim.env.CS_SERVER_A, vim.env.CS_SERVER_B
local KEY_A, KEY_B = vim.env.CS_KEY_A, vim.env.CS_KEY_B
vim.env.CS_KEY_A, vim.env.CS_KEY_B = nil, nil -- not in the environment of anything we spawn
vim.env.CODESHOW_KEY = nil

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

-- Record every process the plugin starts (argv only; never stored on disk).
local spawned = {}
local real_spawn = vim.uv.spawn
vim.uv.spawn = function(cmd, opts, cb)
  spawned[#spawned + 1] = table.concat(vim.list_extend({ cmd }, opts and opts.args or {}), " ")
  return real_spawn(cmd, opts, cb)
end

-- Messages: keep the default behaviour (:messages), and record them.
local notes = {}
local real_notify = vim.notify
vim.notify = function(msg, level, o)
  notes[#notes + 1] = { msg = tostring(msg), level = level }
  return real_notify(msg, level, o)
end
local function noted(pat, from)
  for i = from or 1, #notes do
    if notes[i] and notes[i].msg:find(pat) then return notes[i] end
  end
end

-- vim.ui.select answered by the test.
local asked = {}
local answer = {} -- prompt pattern -> index
vim.ui.select = function(items, opts, cb)
  asked[#asked + 1] = opts.prompt
  for pat, idx in pairs(answer) do
    if opts.prompt:find(pat) then
      return cb(items[idx], idx)
    end
  end
  cb(nil, nil)
end

local cs = require("codeshow")
local config = require("codeshow.config")
local http = require("codeshow.http")
local sync = require("codeshow.sync")

local function token_in_memory()
  for i = 1, 60 do
    local n, v = debug.getupvalue(http.has_auth, i)
    if not n then break end
    if n == "current_key" then return v end
  end
end

local function curl_status(url)
  local r = vim.system({ "curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", url }, { text = true }):wait(10000)
  return tonumber(r.stdout)
end
local function live_json(server, id)
  local r = vim.system({ "curl", "-s", "-w", "\n%{http_code}", server .. "/live/" .. id .. "/live.json" }, { text = true }):wait(10000)
  local body, code = (r.stdout or ""):match("^(.*)\n(%d+)$")
  local ok, j = pcall(vim.json.decode, body or "")
  return tonumber(code), ok and j or nil
end
local function settled(ms)
  return waitfor(ms or 15000, function()
    local s = sync.state()
    return s and not s.busy and s.state == "connected" and sync.pending() == 0
  end)
end
local function state() return sync.state() and sync.state().state end

-- A project in the scratch HOME, with a secret and a file not chosen for sharing.
local home = vim.env.HOME
local proj = home .. "/src/demo"
write(proj .. "/main.go", "package main // THROWAWAY_SHARED_MARKER\n")
write(proj .. "/lib/util.go", "package lib\n")
write(proj .. "/.env", "TOKEN=ENV_SECRET_MARKER_7731\n")
write(proj .. "/notes/private.md", "PRIVATE_NOTES_MARKER_7731\n")
vim.system({ "git", "init", "-q", proj }):wait()
local cfgdir = vim.env.XDG_CONFIG_HOME .. "/codeshow"
local function config_toml(server, global_keep, project_keep)
  local s = ('server = "%s"\ntheme = "dark"\n'):format(server)
  if global_keep ~= nil then s = s .. ("keep_snapshot = %s\n"):format(tostring(global_keep)) end
  s = s .. ('[[project]]\npath = "%s"\nonly = []\nexclude = ["notes"]\nshare = []\nauto_start = false\n'):format(proj)
  if project_keep ~= nil then s = s .. ("keep_snapshot = %s\n"):format(tostring(project_keep)) end
  write(cfgdir .. "/config.toml", s)
end
local base_opts = { binary = bin, cursor_debounce = 0, rescan_interval = 0, capture_interval = 0, copy_link_on_start = false }

local function start_anonymous(server, label)
  config_toml(server)
  config.setup(base_opts)
  vim.env.CODESHOW_KEY = nil
  asked, answer = {}, { ["Start a throwaway session"] = 1 }
  vim.cmd("edit " .. proj .. "/main.go")
  local before = sync.state() and sync.state().session
  vim.cmd("Codeshow start")
  local ok = waitfor(15000, function()
    return state() == "connected" and sync.state().session ~= before and settled(10)
  end)
  check(label .. ": anonymous session connected", ok, { state(), sync.state() and sync.state().last_error, notes[#notes] and notes[#notes].msg })
  local tok = token_in_memory()
  if tok then emit("TOKEN:" .. tok) end
  if sync.state() and sync.state().session then emit("SESSION:" .. sync.state().session) end
  return tok
end

if mode == "leave" then
  local tok = start_anonymous(A, "leave")
  check("leave: token shape", type(tok) == "string" and tok:match("^cs_tmp_[a-z2-7]+$") ~= nil and #tok == 59, tok and #tok)
  vim.fn.writefile({ vim.json.encode(fails) }, out)
  vim.cmd("qa!") -- VimLeavePre deletes the session (the Go side checks live.json → 404)
  return
end

------------------------------------------------------------------------------------------------
-- 1. Anonymous: no key, the server allows it → asked once; Yes → a session with a cs_tmp_ token.
do
  local n0 = #notes
  local tok = start_anonymous(A, "anon")
  check("anon: asked exactly once", #asked == 1 and asked[1]:find("Start a throwaway session %(deleted when you stop%)%?"), asked)
  local S = sync.state()
  check("anon: kind", S and S.throwaway and S.anonymous, S and { S.throwaway, S.anonymous })
  check("anon: token shape", type(tok) == "string" and tok:match("^cs_tmp_[a-z2-7]+$") ~= nil and #tok == 59, tok and #tok)
  check("anon: token not in the state table", not vim.inspect(S):find("cs_tmp_"), "state contains the token")
  local st = cs.status()
  check("anon: status kind", st.throwaway and st.anonymous and st.key == "anonymous throwaway", { st.throwaway, st.anonymous, st.key })
  check("anon: statusline", cs.statusline() == "● live (throwaway)", cs.statusline())
  cs.print_status()
  local msgs = vim.fn.execute("messages")
  check("anon: :Codeshow status says throwaway", msgs:find("connected %(anonymous throwaway%)") and msgs:find("throwaway: deleted when you stop"), msgs)
  check("anon: link said", noted("live at .*throwaway: deleted when you stop", n0), notes)
  local code, lj = live_json(A, S.session)
  check("anon: live.json says throwaway", code == 200 and lj and lj.throwaway == true, { code, lj })
  -- exclusions still apply: the .env secret and the unchosen notes/ never leave
  check("anon: .env not shared", S.files[".env"] == nil and S.files["notes/private.md"] == nil, vim.tbl_keys(S.files))
  check("anon: main.go shared", S.files["main.go"] ~= nil, vim.tbl_keys(S.files))

  -- An edit is pushed with the token.
  write(proj .. "/main.go", "package main // THROWAWAY_EDIT_1\n")
  sync.file_written(proj .. "/main.go")
  check("anon: edit pushed", settled() and sync.state().remote["main.go"] == sync.state().files["main.go"].sha, state())

  -- Offline: requests fail at the network level → queued, retried, caught up (same token).
  local real_server = S.server
  S.server = "http://127.0.0.1:1"
  write(proj .. "/lib/util.go", "package lib // OFFLINE_EDIT\n")
  sync.file_written(proj .. "/lib/util.go")
  waitfor(5000, function() return state() == "offline" end)
  check("anon: offline", state() == "offline" and sync.pending() > 0, { state(), sync.pending() })
  check("anon: statusline queued", cs.statusline():find("^⚠ offline · %d+ queued %(throwaway%)$"), cs.statusline())
  S.server = real_server
  sync.retry_now()
  check("anon: caught up after offline", settled(), { state(), sync.state().last_error })
  check("anon: same token after offline", token_in_memory() == tok, "token changed")

  -- Stop → DELETE: "session deleted", the link is gone (404), the token is dropped.
  local id = S.session
  local n1 = #notes
  vim.cmd("Codeshow stop")
  waitfor(10000, function() return state() == "ended" end)
  check("anon: stop → ended", state() == "ended" and sync.state().deleted, state())
  check("anon: 'session deleted'", noted("^codeshow: session deleted$", n1), vim.list_slice(notes, n1 + 1))
  check("anon: no frozen link", sync.state().frozen_link == nil and not noted("frozen", n1))
  check("anon: live.json 404 after stop", (live_json(A, id)) == 404, (live_json(A, id)))
  check("anon: token dropped from memory", token_in_memory() == nil, "still set")
  check("anon: statusline off", cs.statusline() == "○ off", cs.statusline())
  -- The old token is dead (401) — sent through the environment, never argv.
  local r = vim.system({ "curl", "-s", "-o", "/dev/null", "-w", "%{http_code}", "-X", "POST",
    "--variable", "%T", "--expand-header", "Authorization: Bearer {{T}}", "-H", "Content-Type: application/json",
    "--data-binary", '{"hashes":[]}', A .. "/api/v1/blobs/missing" }, { env = { T = tok }, text = true }):wait(10000)
  check("anon: dead token → 401", r.stdout == "401", r.stdout)
end

------------------------------------------------------------------------------------------------
-- 1b. No → the existing no-key behaviour (offer `codeshow login`); nothing is started.
do
  config_toml(A)
  config.setup(base_opts)
  sync.discard()
  asked, answer = {}, { ["Start a throwaway session"] = 2, ["no key yet"] = 2 }
  vim.cmd("Codeshow start")
  waitfor(5000, function() return #asked >= 2 end)
  check("no: then offers login", #asked == 2 and asked[2]:find("no key yet"), asked)
  check("no: nothing started", sync.state() == nil, state())
end

------------------------------------------------------------------------------------------------
-- 1c. The fd-3 path (curl older than 8.3) also works and keeps the token off disk and argv.
do
  http._memory_method = "fd"
  local tok = start_anonymous(A, "fd3")
  check("fd3: token", tok and tok:match("^cs_tmp_"), tok and #tok)
  write(proj .. "/main.go", "package main // FD3_EDIT\n")
  sync.file_written(proj .. "/main.go")
  check("fd3: edit pushed", settled(), { state(), sync.state() and sync.state().last_error })
  local id = sync.state().session
  vim.cmd("Codeshow stop")
  waitfor(10000, function() return state() == "ended" end)
  check("fd3: deleted", state() == "ended" and (live_json(A, id)) == 404, state())
  http._memory_method = nil
end

------------------------------------------------------------------------------------------------
-- 1d. :Codeshow start while a throwaway session is live deletes that one first (the server's
--     concurrent-per-address limit would otherwise refuse the new one).
do
  start_anonymous(A, "restart-1")
  local old = sync.state().session
  start_anonymous(A, "restart-2")
  local new = sync.state() and sync.state().session
  check("restart: a new session", new and new ~= old, { old, new })
  check("restart: the old one is deleted", (live_json(A, old)) == 404, (live_json(A, old)))
  check("restart: said so", noted("previous throwaway session is deleted"), "no message")
  vim.cmd("Codeshow stop")
  waitfor(10000, function() return state() == "ended" end)
end

------------------------------------------------------------------------------------------------
-- 2. Keyed::Codeshow start --throwaway with a key → POST /sessions {throwaway:true}; no prompt.
do
  config_toml(A)
  config.setup(base_opts)
  vim.env.CODESHOW_KEY = KEY_A
  asked = {}
  vim.cmd("Codeshow start --throwaway")
  check("keyed: connected", settled(), { state(), sync.state() and sync.state().last_error })
  check("keyed: no prompt", #asked == 0, asked)
  local S = sync.state()
  check("keyed: kind", S.throwaway and not S.anonymous, { S.throwaway, S.anonymous })
  check("keyed: status key prefix", cs.status().key:match("^cs_live_") and #cs.status().key < 20, "key hint wrong")
  check("keyed: statusline", cs.statusline() == "● live (throwaway)", cs.statusline())
  local code, lj = live_json(A, S.session)
  check("keyed: live.json throwaway", code == 200 and lj and lj.throwaway == true, { code, lj })
  local id, n1 = S.session, #notes
  vim.cmd("Codeshow stop")
  waitfor(10000, function() return state() == "ended" end)
  check("keyed: 'session deleted'", noted("^codeshow: session deleted$", n1), vim.list_slice(notes, n1 + 1))
  check("keyed: live.json 404", (live_json(A, id)) == 404, (live_json(A, id)))
end

------------------------------------------------------------------------------------------------
-- 3. keep_snapshot = false in config.toml → every start is throwaway; a project override wins;
--    setup({ keep_snapshot }) wins over both.
local function start_plain(label)
  vim.cmd("edit " .. proj .. "/main.go")
  vim.cmd("Codeshow start")
  check(label .. ": connected", settled(), { state(), sync.state() and sync.state().last_error })
  return sync.state()
end
local function stop_and_wait()
  vim.cmd("Codeshow stop")
  waitfor(10000, function() return state() == "ended" end)
end
do
  vim.env.CODESHOW_KEY = KEY_A
  config_toml(A, false, nil)
  config.setup(base_opts)
  local S = start_plain("keep=false")
  check("keep=false: throwaway", S.throwaway and not S.anonymous, S.throwaway)
  local code, lj = live_json(A, S.session)
  check("keep=false: live.json throwaway", code == 200 and lj and lj.throwaway == true, { code, lj })
  local id = S.session
  stop_and_wait()
  check("keep=false: deleted", sync.state().deleted and (live_json(A, id)) == 404, (live_json(A, id)))

  config_toml(A, false, true) -- the project keeps snapshots
  local S2 = start_plain("project keep=true")
  check("project override: not throwaway", not S2.throwaway, S2.throwaway)
  local code2, lj2 = live_json(A, S2.session)
  check("project override: live.json not throwaway", code2 == 200 and lj2 and lj2.throwaway ~= true, { code2, lj2 })
  local n1 = #notes
  check("normal: statusline", cs.statusline() == "● live", cs.statusline())
  stop_and_wait()
  check("normal: frozen snapshot as before", sync.state().frozen_link and noted("frozen snapshot", n1), notes[#notes])

  config_toml(A, true, false) -- global keep, project throwaway
  local S3 = start_plain("project keep=false")
  check("project keep=false: throwaway", S3.throwaway, S3.throwaway)
  stop_and_wait()

  config_toml(A, true, true)
  config.setup(vim.tbl_extend("force", base_opts, { keep_snapshot = false }))
  local S4 = start_plain("setup keep_snapshot=false")
  check("setup() wins: throwaway", S4.throwaway, S4.throwaway)
  stop_and_wait()
  config.setup(base_opts)
end

------------------------------------------------------------------------------------------------
-- 4. Expiry (server B: idle_timeout 2s). Keyed throwaway: a push after expiry gets 404 → a
--    plain message, an offer to start a new one ("Not now"), and NO new session.
local function wait_gone(server, id)
  return waitfor(150000, function()
    vim.wait(500)
    return curl_status(server .. "/live/" .. id .. "/live.json") == 404
  end)
end
local function session_posts()
  local n = 0
  for _, a in ipairs(spawned) do
    if a:find("/api/v1/sessions$") or a:find("/api/v1/throwaway$") then n = n + 1 end
  end
  return n
end
do
  config_toml(B)
  config.setup(base_opts)
  vim.env.CODESHOW_KEY = KEY_B
  vim.cmd("edit " .. proj .. "/main.go")
  vim.cmd("Codeshow start --throwaway")
  check("expiry keyed: connected", settled(), { state(), sync.state() and sync.state().last_error })
  local id = sync.state().session
  check("expiry keyed: reaped by the server", wait_gone(B, id), id)
  asked, answer = {}, { ["has ended on the server"] = 2 }
  local n1, posts = #notes, session_posts()
  write(proj .. "/main.go", "package main // AFTER_EXPIRY\n")
  sync.file_written(proj .. "/main.go")
  waitfor(10000, function() return state() == "expired" and #asked > 0 end)
  check("expiry keyed: state expired", state() == "expired", { state(), sync.state().last_error })
  check("expiry keyed: plain message", noted("throwaway session has ended on the server %(idle too long", n1), vim.list_slice(notes, n1 + 1))
  check("expiry keyed: offered a new one", asked[1] and asked[1]:find("Start a new one%?"), asked)
  check("expiry keyed: no 'starting a new one' silently", not noted("starting a new one", n1), vim.list_slice(notes, n1 + 1))
  vim.wait(1500)
  check("expiry keyed: no new session created", session_posts() == posts and sync.state().session == id and state() == "expired",
    { session_posts() - posts, state() })
  check("expiry keyed: statusline", cs.statusline() == "✗ throwaway ended", cs.statusline())
  local n2 = #notes
  vim.cmd("Codeshow stop")
  check("expiry keyed: stop says it had ended", noted("had already ended on the server", n2), vim.list_slice(notes, n2 + 1))
end

-- Anonymous on B: expiry → 401 "this throwaway session has ended" → same message; answering
-- "Start a new throwaway session" starts one (only then), without asking the first question again.
do
  local tok1 = start_anonymous(B, "expiry anon")
  local id = sync.state() and sync.state().session
  check("expiry anon: reaped by the server", id and wait_gone(B, id), id)
  asked, answer = {}, { ["has ended on the server"] = 1, ["Start a throwaway session"] = 2 }
  local n1, posts = #notes, session_posts()
  write(proj .. "/main.go", "package main // AFTER_EXPIRY_ANON\n")
  sync.file_written(proj .. "/main.go")
  waitfor(15000, function()
    local s = sync.state()
    return s and s.session and s.session ~= id and s.state == "connected"
  end)
  check("expiry anon: plain message", noted("throwaway session has ended on the server", n1), vim.list_slice(notes, n1 + 1))
  check("expiry anon: asked only 'start a new one'", #asked == 1 and asked[1]:find("Start a new one%?"), asked)
  check("expiry anon: new session after consent", sync.state().session ~= id and sync.state().anonymous, state())
  check("expiry anon: exactly one creation", session_posts() == posts + 1, session_posts() - posts)
  local tok2 = token_in_memory()
  if tok2 then emit("TOKEN:" .. tok2) end
  check("expiry anon: a fresh token", tok2 and tok2 ~= tok1, "same token")
  vim.cmd("Codeshow stop")
  waitfor(10000, function() return state() == "ended" end)
  check("expiry anon: stopped", state() == "ended", state())
end

------------------------------------------------------------------------------------------------
-- 5. Completion keeps --throwaway; :checkhealth never shows a token.
do
  local c = cs.complete("--th", "Codeshow start --th")
  check("completion", vim.tbl_contains(c, "--throwaway"), c)
  local c2 = cs.complete("", "Codeshow start ")
  check("completion (empty)", vim.tbl_contains(c2, "--throwaway"), c2)
end
do
  vim.env.CODESHOW_KEY = nil
  start_anonymous(A, "health")
  local text = checkhealth_text()
  check("health: says anonymous throwaway", text:find("anonymous throwaway"), text)
  check("health: no token", not text:find("cs_tmp_"), "token in checkhealth")
  vim.cmd("bwipeout!")
  vim.cmd("edit " .. proj .. "/main.go")
  vim.cmd("Codeshow stop")
  waitfor(10000, function() return state() == "ended" end)
end

------------------------------------------------------------------------------------------------
-- 6. The token never in argv, messages or notifications.
for _, a in ipairs(spawned) do
  if a:find("cs_tmp_") or a:find("cs_live_") then
    check("argv carries no token or key", false, a:gsub("cs_%a+_%w+", "cs_…"))
    break
  end
end
local msgs = vim.fn.execute("messages")
check(":messages has no token", not msgs:find("cs_tmp_"), "token in :messages")
for _, n in ipairs(notes) do
  if n.msg:find("cs_tmp_") then
    check("notifications have no token", false, "token in a notification")
    break
  end
end
-- Neovim's private temp dir (where key header files go) is removed when Neovim exits, so the Go
-- side cannot see it: search it here, while it still exists.
do
  local tdir = vim.fs.dirname(vim.fn.tempname())
  for name, typ in vim.fs.dir(tdir, { depth = 10 }) do
    if typ == "file" then
      local f = io.open(tdir .. "/" .. name, "rb")
      local data = f and f:read("*a") or ""
      if f then f:close() end
      check("nvim temp dir has no token", not data:find("cs_tmp_", 1, true), name)
    end
  end
end
-- Write the ShaDa (registers, history) into the scratch state dir so the disk scan covers it.
pcall(function()
  vim.o.shadafile = vim.env.XDG_STATE_HOME .. "/nvim/shada/main.shada"
  vim.fn.mkdir(vim.env.XDG_STATE_HOME .. "/nvim/shada", "p")
  vim.cmd("wshada!")
end)
emit("MESSAGES-BEGIN")
emit(msgs)
emit("MESSAGES-END")

vim.fn.writefile({ vim.json.encode(fails) }, out)
vim.cmd("qa!")
