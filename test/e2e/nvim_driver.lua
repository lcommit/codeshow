-- Headless Neovim driver for test/e2e/nvim-smoke.sh. Drives codeshow.nvim against a real
-- server, takes it down mid-session, and measures whether the editor ever blocks.
-- Env: CS_SERVER, CODESHOW_KEY, CS_PROJECT, CS_RESULT, CS_STOP_CMD, CS_START_CMD, CS_OUTAGE_MS
local result = { steps = {}, ok = true }
local function log(name, data)
  data = data or {}
  data.step = name
  data.t = vim.uv.now()
  table.insert(result.steps, data)
  io.stderr:write("[driver] " .. name .. " " .. vim.json.encode(data) .. "\n")
end
local function fail(msg)
  result.ok = false
  result.error = msg
  log("FAIL", { msg = msg })
end
local function finish()
  local f = assert(io.open(vim.env.CS_RESULT, "w"))
  f:write(vim.json.encode(result))
  f:close()
  vim.cmd("qa!")
end

-- Event-loop stall monitor: a 10 ms timer; the largest gap between ticks is how long the
-- editor was unable to process input.
local last_tick, max_gap, gaps_over_100 = vim.uv.hrtime(), 0, 0
local mon = vim.uv.new_timer()
mon:start(10, 10, function()
  local now = vim.uv.hrtime()
  local gap = (now - last_tick) / 1e6
  if gap > max_gap then max_gap = gap end
  if gap > 100 then gaps_over_100 = gaps_over_100 + 1 end
  last_tick = now
end)
local function reset_monitor() max_gap, gaps_over_100 = 0, 0 end

local cs = require("codeshow")
cs.setup({ server = vim.env.CS_SERVER, rescan_interval = 0, cursor_debounce = 50, max_backoff = 4000 })

local function wait(ms, cond, what)
  local okw = vim.wait(ms, cond, 20)
  if not okw then fail("timeout waiting for " .. what .. " status=" .. vim.json.encode(cs.status())) end
  return okw
end
local function synced()
  local st = cs.status()
  return st.state == "connected" and st.queued == 0 and st.in_flight == 0
end
local function live()
  local r = vim.system({ "curl", "-fsS", vim.env.CS_SERVER .. "/live/" .. cs.status().session .. "/live.json" }, { text = true }):wait(5000)
  local okj, v = pcall(vim.json.decode, r.stdout or "")
  return okj and v or {}
end
local function wait_cursor(file, line, what)
  return wait(5000, function()
    local c = live().cursor
    return c and c.file == file and (line == nil or c.line == line)
  end, what)
end
local function timed_cmd(cmd)
  local t0 = vim.uv.hrtime()
  vim.cmd(cmd)
  return (vim.uv.hrtime() - t0) / 1e6
end

local P = vim.env.CS_PROJECT
vim.cmd("cd " .. P)
vim.cmd("edit " .. P .. "/main.go")
reset_monitor()
local t0 = vim.uv.now()
vim.cmd("Codeshow start")
if not wait(20000, synced, "initial sync") then return finish() end
local st = cs.status()
log("initial-sync", { ms = vim.uv.now() - t0, files = st.files, excluded = st.excluded, link = st.link, max_gap_ms = max_gap })
result.link = st.link
result.session = st.session

-- Cursor: move to line 5 in main.go.
vim.api.nvim_win_set_cursor(0, { 5, 0 })
vim.cmd("doautocmd CursorMoved")
wait_cursor("main.go", 5, "cursor main.go:5 on the server")
log("cursor-main", { cursor = live().cursor })

-- Edit + :w
vim.api.nvim_buf_set_lines(0, -1, -1, false, { "", "// edited by the smoke test" })
local wms = timed_cmd("write")
wait(5000, synced, "save sync")
log("saved-main", { write_ms = wms })

-- Change buffer.
vim.cmd("edit " .. P .. "/lib/util.go")
vim.api.nvim_win_set_cursor(0, { 2, 0 })
vim.cmd("doautocmd CursorMoved")
wait_cursor("lib/util.go", 2, "cursor lib/util.go:2 on the server")
log("buffer-util", { cursor = live().cursor })

-- Writing an excluded file must not share it.
vim.cmd("edit " .. P .. "/.env.local")
vim.api.nvim_buf_set_lines(0, 0, -1, false, { "SECRET_TOKEN=nvim-wrote-this-secret" })
vim.cmd("write")
vim.cmd("doautocmd CursorMoved")
wait(5000, function()
  local c = live().cursor
  return c ~= nil and c.private == true and c.file == nil and c.line == nil
end, "cursor says only 'private file' while in an excluded file")
wait(5000, synced, "excluded save")
log("saved-env", { cursor = live().cursor or "none (excluded file not revealed)" })
vim.cmd("edit " .. P .. "/main.go")
wait(5000, synced, "back to main")

-- Outage: stop the server, keep editing, measure.
vim.fn.system(vim.env.CS_STOP_CMD)
log("server-stopped", {})
reset_monitor()
local outage = tonumber(vim.env.CS_OUTAGE_MS or "30000")
local deadline = vim.uv.now() + outage
local writes, max_write = 0, 0
local i = 0
while vim.uv.now() < deadline do
  i = i + 1
  vim.api.nvim_buf_set_lines(0, -1, -1, false, { "// offline edit " .. i })
  local w = timed_cmd("write")
  writes = writes + 1
  if w > max_write then max_write = w end
  vim.api.nvim_win_set_cursor(0, { math.max(1, vim.api.nvim_buf_line_count(0) - 1), 0 })
  vim.cmd("doautocmd CursorMoved")
  vim.wait(1000, function() return false end, 10)
end
local off = cs.status()
log("during-outage", { state = off.state, queued = off.queued, writes = writes, max_write_ms = max_write,
  max_loop_gap_ms = max_gap, gaps_over_100ms = gaps_over_100, last_error = off.last_error })
result.outage = { state = off.state, queued = off.queued, writes = writes, max_write_ms = max_write, max_loop_gap_ms = max_gap, gaps_over_100ms = gaps_over_100 }

vim.fn.system(vim.env.CS_START_CMD)
local back = vim.uv.now()
log("server-started", {})
if not wait(60000, synced, "catch-up after outage") then return finish() end
result.catchup_ms = vim.uv.now() - back
log("caught-up", { ms = result.catchup_ms, last_line = vim.api.nvim_buf_get_lines(0, -2, -1, false)[1] })
result.last_line = vim.api.nvim_buf_get_lines(0, -2, -1, false)[1]

-- End → frozen.
vim.cmd("Codeshow stop")
wait(10000, function() return cs.status().state == "ended" end, "end")
result.frozen_link = cs.status().frozen_link
log("ended", { frozen = result.frozen_link })
result.max_loop_gap_overall_ms = max_gap
finish()
