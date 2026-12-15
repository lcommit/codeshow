-- More RPC helpers for test/e2e/realtime.mjs (loaded after rpc.lua): typing goes through
-- nvim_input, i.e. the same path as keys from a UI, so TextChangedI/nvim_buf_attach see real
-- insert-mode edits. Each call returns `at`, the wall-clock ms when the keys were queued.
local H = CS_T.H

local function wall_ms()
  local s, us = vim.uv.gettimeofday()
  return s * 1000 + us / 1000
end

function H.edit(a)
  vim.cmd("edit " .. vim.fn.fnameescape(a.file))
  vim.cmd("doautocmd CursorMoved")
end

-- Insert mode at the end of line `line`.
function H.insert_start(a)
  vim.api.nvim_win_set_cursor(0, { a.line, 0 })
  vim.api.nvim_input("A")
end

function H.insert_stop()
  vim.api.nvim_input("<Esc>")
end

function H.type(a)
  local at = wall_ms()
  vim.api.nvim_input((a.text:gsub("<", "<lt>")))
  return { at = at }
end

function H.type_line(a)
  local at = wall_ms()
  vim.api.nvim_input("<CR>" .. a.text:gsub("<", "<lt>"))
  return { at = at }
end

function H.move(a)
  local at = wall_ms()
  vim.api.nvim_win_set_cursor(0, { a.line, a.col - 1 })
  vim.cmd("doautocmd CursorMoved")
  return { at = at }
end

-- Charwise visual selection from (from, 1) to (to, 1).
function H.select(a)
  vim.api.nvim_win_set_cursor(0, { a.from, 0 })
  vim.api.nvim_input("v" .. (a.to - a.from) .. "j0")
end

function H.write()
  vim.cmd("write")
  return { lines = vim.api.nvim_buf_line_count(0) }
end

-- Types n characters, one every `every` ms, at the end of line `line`, as fast typing would.
local fast = { done = true }
function H.type_fast(a)
  vim.api.nvim_win_set_cursor(0, { a.line, 0 })
  vim.api.nvim_input("A")
  fast = { done = false, sent = 0, t0 = vim.uv.hrtime() }
  local t = vim.uv.new_timer()
  t:start(a.every, a.every, vim.schedule_wrap(function()
    if fast.sent >= a.n then
      t:stop()
      t:close()
      vim.api.nvim_input("<Esc>")
      fast.done = true
      fast.ms = (vim.uv.hrtime() - fast.t0) / 1e6
      return
    end
    fast.sent = fast.sent + 1
    vim.api.nvim_input(string.char(97 + fast.sent % 26))
  end))
  return {}
end

function H.type_fast_done()
  return { done = fast.done, sent = fast.sent, ms = fast.ms and math.floor(fast.ms) }
end
