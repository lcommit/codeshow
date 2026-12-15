-- Headless Neovim scenario for test/e2e/onboarding (run by main.go after `codeshow setup`).
-- No require("codeshow").setup{} here on purpose: a package user has no Lua at all, so the
-- plugin must come from the packaged site folder (via the line setup added) and its settings
-- from config.toml. Env: CS_DIRECT (the server, bypassing the recording proxy), CS_CONTROL
-- (the proxy's control address), CS_RESULT (JSON written at the end), CS_OFFLINE_MARK.
local result = { ok = true, steps = {} }
local function log(name, data)
  data = data or {}
  data.step = name
  table.insert(result.steps, data)
  io.stderr:write("[scenario] " .. name .. " " .. vim.json.encode(data) .. "\n")
end
local function fail(msg)
  result.ok = false
  result.error = result.error or msg
  log("FAIL", { msg = msg })
end
local function finish()
  local f = assert(io.open(vim.env.CS_RESULT, "w"))
  f:write(vim.json.encode(result))
  f:close()
  vim.cmd("qa!")
end

local echoes = {}
local orig_echo = vim.api.nvim_echo
vim.api.nvim_echo = function(chunks, history, opts)
  local s = {}
  for _, c in ipairs(chunks) do
    table.insert(s, c[1])
  end
  table.insert(echoes, table.concat(s))
  return orig_echo(chunks, history, opts)
end
local orig_notify = vim.notify
vim.notify = function(msg, level, opts)
  table.insert(echoes, msg)
  return orig_notify(msg, level, opts)
end

local function control(path)
  vim.system({ "curl", "-fsS", "-X", "POST", vim.env.CS_CONTROL .. path }):wait(5000)
end
local function get_json(url)
  local r = vim.system({ "curl", "-fsS", url }, { text = true }):wait(5000)
  local ok, v = pcall(vim.json.decode, r.stdout or "")
  return ok and v or nil
end

local cs_ok, cs = pcall(require, "codeshow")
if not cs_ok or vim.fn.exists(":Codeshow") ~= 2 then
  fail("the plugin is not loaded (no :Codeshow)")
  return finish()
end
log("plugin", { from = vim.api.nvim_get_runtime_file("lua/codeshow/init.lua", false)[1] })

local function wait(ms, cond, what)
  if not vim.wait(ms, cond, 50) then
    fail("timeout: " .. what .. " status=" .. vim.json.encode(cs.status()))
    return false
  end
  return true
end
local function synced()
  local st = cs.status()
  return st.state == "connected" and st.queued == 0 and st.in_flight == 0
end
local function live()
  return get_json(vim.env.CS_DIRECT .. "/live/" .. cs.status().session .. "/live.json") or {}
end
local function manifest()
  local l = live()
  if not l.manifest then
    return {}
  end
  return get_json(vim.env.CS_DIRECT .. "/snapshots/" .. l.manifest .. "/manifest.json") or {}
end
local function manifest_paths()
  local m, out = manifest(), {}
  for _, f in ipairs(m.files or {}) do
    out[f.path] = f.sha256 or f.sha or true
  end
  return out
end
local function sha256_file(p)
  local r = vim.system({ "shasum", "-a", "256", p }, { text = true }):wait()
  if r.code ~= 0 then
    r = vim.system({ "sha256sum", p }, { text = true }):wait()
  end
  return (r.stdout or ""):match("^(%x+)")
end

local function step_wait(ms)
  vim.wait(ms, function() return false end, 50)
end

-- 1. start in a shared file
vim.cmd("edit src/app.go")
vim.cmd("Codeshow start")
if not wait(20000, synced, "live after :Codeshow start") then return finish() end
local paths = manifest_paths()
log("started", { session = cs.status().session, statusline = cs.statusline(), files = vim.tbl_keys(paths) })
if not paths["src/app.go"] then fail("src/app.go not in the live manifest") end
for p in pairs(paths) do
  if not p:match("^src/") then fail("a file outside the chosen folder was shared: " .. p) end
end

-- 2. edit + save a shared file
vim.api.nvim_buf_set_lines(0, -1, -1, false, { "// EDIT-ONE-MARKER" })
vim.cmd("write")
if not wait(10000, function() return synced() and manifest_paths()["src/app.go"] == sha256_file("src/app.go") end, "save reached the server") then return finish() end
log("edited", { statusline = cs.statusline() })

-- 3. open + edit + save a file that is NOT shared
control("/mark?name=private-begin")
vim.cmd("edit notes/private.md")
vim.api.nvim_win_set_cursor(0, { 1, 0 })
vim.api.nvim_buf_set_lines(0, -1, -1, false, { "more private text " .. vim.env.CS_PRIVATE_MARKER })
vim.cmd("write")
step_wait(2500)
local cur = live().cursor
log("private", { cursor = cur, statusline = cs.statusline(), hint = echoes[#echoes] })
if not (cur and cur.private == true and cur.file == nil) then fail("cursor in a private file revealed something: " .. vim.json.encode(cur)) end
if manifest_paths()["notes/private.md"] then fail("private file in the manifest before :Codeshow share") end
local hinted = false
for _, e in ipairs(echoes) do
  if e:find("not shared", 1, true) and e:find(":Codeshow share", 1, true) then hinted = true end
end
if not hinted then fail("no 'not shared — :Codeshow share' hint") end
control("/mark?name=private-end")

-- 4. share it
vim.cmd("Codeshow share")
if not wait(10000, function() return synced() and manifest_paths()["notes/private.md"] ~= nil end, "shared file in the manifest") then return finish() end
step_wait(1000)
cur = live().cursor
log("shared", { cursor = cur, statusline = cs.statusline(), msg = echoes[#echoes] })
if not (cur and cur.file == "notes/private.md") then fail("cursor after share does not name the file: " .. vim.json.encode(cur)) end

-- 5. offline queue
vim.cmd("edit src/app.go")
control("/offline")
vim.api.nvim_buf_set_lines(0, -1, -1, false, { "// " .. vim.env.CS_OFFLINE_MARK })
local t0 = vim.uv.hrtime()
vim.cmd("write")
local write_ms = (vim.uv.hrtime() - t0) / 1e6
wait(15000, function() local s = cs.statusline(); return s:find("queued", 1, true) or s:find("offline", 1, true) end, "queued/offline while the server is unreachable")
local offline_line = cs.statusline()
log("offline", { statusline = offline_line, write_ms = write_ms, status = cs.status() })
step_wait(1500)
control("/online")
if not wait(30000, function() return synced() and manifest_paths()["src/app.go"] == sha256_file("src/app.go") end, "caught up after the outage") then return finish() end
log("caught-up", { statusline = cs.statusline() })

-- 6. stop
vim.cmd("Codeshow stop")
wait(10000, function() return cs.statusline() == "○ off" end, "off after stop")
log("stopped", { statusline = cs.statusline() })
result.echoes = echoes
finish()
