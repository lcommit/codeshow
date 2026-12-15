-- Loaded into a headless Neovim by test/e2e/full.mjs, which drives it over the RPC socket:
--   nvim --server SOCK --remote-expr "v:lua.CS_T.call('name','<base64 json args>')"
-- Every call returns JSON {ok, r | err}. Nothing here waits: the test does the waiting, so a
-- slow answer means Neovim itself was busy.
CS_T = {}

local messages = {}
local orig_notify = vim.notify
vim.notify = function(msg, level, opts)
  table.insert(messages, { msg = msg, level = level, t = vim.uv.now() })
  return orig_notify(msg, level, opts)
end

-- Event-loop stall monitor: a 10 ms repeating timer; the largest gap between ticks is the longest
-- time Neovim could not have reacted to a keystroke.
local last, max_gap, over_100, ticks = vim.uv.hrtime(), 0, 0, 0
local mon = vim.uv.new_timer()
mon:start(10, 10, function()
  local now = vim.uv.hrtime()
  local gap = (now - last) / 1e6
  ticks = ticks + 1
  if gap > max_gap then
    max_gap = gap
  end
  if gap > 100 then
    over_100 = over_100 + 1
  end
  last = now
end)

local H = {}
CS_T.H = H -- more helpers: test/e2e/rt_driver.lua

function H.setup(a)
  require("codeshow").setup(a.opts)
end

function H.start(a)
  vim.cmd("cd " .. vim.fn.fnameescape(a.dir))
  vim.cmd("edit " .. vim.fn.fnameescape(a.dir .. "/" .. a.file))
  vim.cmd("Codeshow start")
end

function H.status()
  return require("codeshow").status()
end

function H.goto(a)
  if vim.fn.expand("%:.") ~= a.file then
    vim.cmd("edit " .. vim.fn.fnameescape(a.file))
  end
  local n = vim.api.nvim_buf_line_count(0)
  vim.api.nvim_win_set_cursor(0, { math.min(a.line, n), 0 })
  if a.top then
    vim.fn.winrestview({ topline = math.min(a.top, n) })
  end
  vim.cmd("doautocmd CursorMoved")
end

function H.append_write(a)
  vim.api.nvim_buf_set_lines(0, -1, -1, false, { a.text })
  local t0 = vim.uv.hrtime()
  vim.cmd("write")
  local ms = (vim.uv.hrtime() - t0) / 1e6
  vim.api.nvim_win_set_cursor(0, { vim.api.nvim_buf_line_count(0), 0 })
  vim.cmd("doautocmd CursorMoved")
  return { write_ms = ms, lines = vim.api.nvim_buf_line_count(0) }
end

function H.write_file(a) -- open, replace contents, :w (for excluded files)
  vim.cmd("edit " .. vim.fn.fnameescape(a.file))
  vim.api.nvim_buf_set_lines(0, 0, -1, false, a.lines)
  vim.cmd("write")
  vim.cmd("doautocmd CursorMoved")
end

function H.stop()
  vim.cmd("Codeshow stop")
end

function H.monitor_reset()
  max_gap, over_100, ticks = 0, 0, 0
end

function H.monitor()
  return { max_gap_ms = max_gap, gaps_over_100ms = over_100, ticks = ticks }
end

function H.messages()
  return messages
end

function H.exec(a)
  return { out = vim.api.nvim_exec2(a.cmd, { output = true }).output }
end

function CS_T.call(name, b64)
  local args = vim.json.decode(vim.base64.decode(b64))
  local ok, r = pcall(H[name], args)
  if ok then
    return vim.json.encode({ ok = true, r = r == nil and vim.NIL or r })
  end
  return vim.json.encode({ ok = false, err = tostring(r) })
end
