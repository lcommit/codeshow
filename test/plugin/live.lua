-- Live typing: what the plugin hands `codeshow agent` (a fake one that records its stdin), run by
-- live_test.go in a headless Neovim (`nvim --headless --clean -l live.lua <repo> <scratch> <out>`).
-- The HTTP layer is stubbed; nothing leaves the process.
--
-- The agent keeps every buffer it was given and sends them all again, whole, on every reconnect
-- and when its queue overflows. So a buffer that stops being shared (unshared, excluded by a rule,
-- held back on a rescan) must be dropped from the agent at once, not on its next keystroke.
local repo, tmp, out = arg[1], arg[2], arg[3]
vim.opt.rtp:prepend(repo)
local fails = {}
local function check(name, ok, detail)
  if not ok then fails[#fails + 1] = name .. (detail and (": " .. vim.inspect(detail)) or "") end
end
local function write(p, s)
  vim.fn.mkdir(vim.fs.dirname(p), "p")
  local f = assert(io.open(p, "wb")); f:write(s); f:close()
end
local function waitfor(ms, cond) return vim.wait(ms, cond, 10) end

-- The fake agent: says it is connected over the WebSocket, records every message.
local log = tmp .. "/agent-stdin.log"
local fake = tmp .. "/bin/codeshow"
write(fake, table.concat({
  "#!/bin/sh",
  'if [ "$1" = agent ]; then',
  '  echo \'{"ev":"ready"}\'',
  '  echo \'{"ev":"status","mode":"ws"}\'',
  '  exec cat >> "' .. log .. '"',
  "fi",
  "exit 1",
}, "\n") .. "\n")
vim.uv.fs_chmod(fake, 493)
local function msgs()
  local f = io.open(log, "r")
  if not f then return {} end
  local o = {}
  for l in f:lines() do
    local ok, m = pcall(vim.json.decode, l)
    if ok then
      m.key = m.key and "(set)" or nil -- never in a failure message
      o[#o + 1] = m
    end
  end
  f:close()
  return o
end
local function find(pred)
  for i, m in ipairs(msgs()) do
    if pred(m) then return i, m end
  end
end

local cs = require("codeshow") -- installs the live hooks
local config = require("codeshow.config")
local http = require("codeshow.http")
local sync = require("codeshow.sync")
local live = require("codeshow.live")

local root = tmp .. "/proj"
write(root .. "/main.go", "package main\n")
write(root .. "/other.go", "package other\n")
write(root .. "/third.go", "package third\n")

http.request = function(o, cb)
  local res = { status = 200, body = {} }
  if o.url:match("/api/v1/sessions$") then
    res = { status = 201, body = { id = "abcdefghijklmnopqrstuvwxyz", link = "http://x/#live=abc" } }
  elseif o.url:match("/blobs/missing$") then
    res = { status = 200, body = { missing = (o.json and o.json.hashes) or {} } }
  elseif o.url:match("/blobs$") then
    res = { status = 200, body = { stored = 1 } }
  elseif o.url:match("/manifest$") then
    res = { status = 200, body = { manifest = string.rep("a", 64), seq = 1 } }
  end
  vim.defer_fn(function() cb(res) end, 5)
end
config.setup({ server = "http://127.0.0.1:1", key = "cs_live_x", key_file = tmp .. "/nokey", binary = fake,
  rescan_interval = 0 })
sync.start(root, "t", "cs_live_x")
waitfor(5000, function() local s = sync.state(); return s and s.state == "connected" and s.scanned end)
check("connected", sync.state() and sync.state().state == "connected", sync.state() and sync.state().state)
waitfor(3000, function() return live.mode == "ws" end)
check("agent connected", live.mode == "ws", live.mode)

local function type_in(rel, text)
  vim.cmd.edit(root .. "/" .. rel)
  local b = vim.api.nvim_get_current_buf()
  live.attach(b)
  vim.api.nvim_buf_set_lines(b, 1, 1, false, { text })
  return b
end

-- 1. Typing in a shared file reaches the agent.
type_in("other.go", "var unsaved = 1")
check("typing handed to the agent", waitfor(2000, function()
  return find(function(m) return m.op == "buf" and m.path == "other.go" end) ~= nil
end), msgs())

-- 2. The file is unshared (a rule; :Codeshow unshare does the same): the agent drops it at once,
-- with no further typing (else its next reconnect sends the text again).
local before = #msgs()
local done = false
sync.set_rules({ exclude = { "other.go" } }, function() done = true end)
waitfor(5000, function() return done end)
check("rescan ran", done)
check("unshared buffer dropped from the agent without another keystroke", waitfor(2000, function()
  local i = find(function(m) return m.op == "drop" and m.path == "other.go" end)
  return i ~= nil and i > before
end), msgs())

-- 3. A file held back by a rescan (it changed on disk to contain a secret): dropped too.
local tb = type_in("third.go", "var also_unsaved = 2")
check("third.go handed to the agent", waitfor(2000, function()
  return find(function(m) return m.op == "buf" and m.path == "third.go" end) ~= nil
end), msgs())
before = #msgs()
write(root .. "/third.go", "package third\nvar k = \"ghp_" .. "Zq7Xw9Rt2Lm5Kp8Vb3Nc6Hd1Fg4Js0Ay2Ue9\"\n")
done = false
sync.rescan(function() done = true end)
waitfor(5000, function() return done end)
check("held file on rescan", sync.state().held and sync.state().held["third.go"] ~= nil, sync.state().held)
check("held buffer dropped from the agent", waitfor(2000, function()
  local i = find(function(m) return m.op == "drop" and m.path == "third.go" end)
  return i ~= nil and i > before
end), msgs())
local _ = tb

-- 4. Nothing about the never-shared files went to the agent as text.
for _, m in ipairs(msgs()) do
  if (m.op == "buf" or m.op == "edit") and m.lines then
    for _, l in ipairs(type(m.lines) == "table" and m.lines or {}) do
      check("no token in an edit", not l:find("ghp_", 1, true), m.path)
    end
  end
end

vim.fn.writefile({ vim.json.encode(fails) }, out)
vim.cmd("qa!")
