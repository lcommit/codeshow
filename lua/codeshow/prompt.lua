-- The go-live question (D151): a modal float listing the shared files that look like they
-- contain secrets, by path, line and kind of token. Never the matched value, not even masked:
-- the streamer may already be on air. It never blocks the event loop (the answer is a callback);
-- nothing is sent while it is open.
local M = {}

M.TITLE = "ARE YOU SURE YOU WANT TO GO LIVE?"
M.HEADING = "These shared files look like they contain secrets:"
M.MAX = 10
-- Keys that pick "anyway" or the default are ignored this long after the question appears: a
-- streamer typing a command when it pops up must not answer it by accident (Esc, q: always).
M.GRACE_MS = 400

M.CHOICES = {
  start = { "Go live without these files", "Go live anyway", "Cancel" },
  share = { "Share without these files", "Share anyway", "Cancel" },
}
M.NOTES = {
  start = "Nothing has been sent yet. Your choice holds for this session only.",
  share = "Nothing new has been sent yet. Your choice holds for this session only.",
}

---Is a UI attached (someone to ask)? Headless and --embed without a UI: no.
function M.has_ui()
  return #vim.api.nvim_list_uis() > 0
end

---The lines of the question for list = { {rel, hits = { {line, name}, ... }}, ... }.
function M.lines(list, what)
  what = M.CHOICES[what] and what or "start"
  local out = { M.TITLE, "", M.HEADING }
  local rows = {}
  for _, f in ipairs(list) do
    for _, h in ipairs(f.hits or {}) do
      rows[#rows + 1] = ("  %s:%d  %s"):format(f.rel, h.line, h.name)
    end
  end
  for i, r in ipairs(rows) do
    if i > M.MAX then
      out[#out + 1] = ("  … and %d more"):format(#rows - M.MAX)
      break
    end
    out[#out + 1] = r
  end
  out[#out + 1] = ""
  out[#out + 1] = M.NOTES[what]
  out[#out + 1] = ""
  local hints = { "  (default: Enter)", "", "  (Esc)" }
  for i, c in ipairs(M.CHOICES[what]) do
    out[#out + 1] = ("  %d  %s%s"):format(i, c, hints[i])
  end
  return out
end

local current -- { win, buf, done }

---Close an open question as "Cancel" (e.g. :Codeshow stop while it is open).
function M.cancel()
  if current then
    current.answer(3)
  end
end

function M.is_open()
  return current ~= nil
end

---Show the question; cb(1 | 2 | 3) exactly once. 1 is the default (Enter); Esc, q and closing
---the window are 3 (Cancel).
function M.open(list, what, cb)
  if current then
    current.answer(3)
  end
  what = M.CHOICES[what] and what or "start"
  local lines = M.lines(list, what)
  local buf = vim.api.nvim_create_buf(false, true)
  vim.api.nvim_buf_set_lines(buf, 0, -1, false, lines)
  vim.bo[buf].modifiable = false
  vim.bo[buf].bufhidden = "wipe"
  vim.bo[buf].filetype = "codeshow-prompt"
  local width = 0
  for _, l in ipairs(lines) do
    width = math.max(width, vim.fn.strdisplaywidth(l))
  end
  width = math.min(math.max(width + 2, 50), math.max(20, vim.o.columns - 4))
  local height = math.min(#lines, math.max(5, vim.o.lines - 4))
  local win = vim.api.nvim_open_win(buf, true, {
    relative = "editor", width = width, height = height, style = "minimal", border = "rounded",
    row = math.max(0, math.floor((vim.o.lines - height) / 2) - 1), col = math.max(0, math.floor((vim.o.columns - width) / 2)),
    title = " codeshow ", title_pos = "center", zindex = 250,
  })
  vim.wo[win].cursorline = true
  vim.wo[win].wrap = false
  local ns = vim.api.nvim_create_namespace("codeshow-prompt")
  vim.api.nvim_buf_set_extmark(buf, ns, 0, 0, { end_col = #lines[1], hl_group = "ErrorMsg" })
  vim.api.nvim_buf_set_extmark(buf, ns, 2, 0, { end_col = #lines[3], hl_group = "WarningMsg" })
  local first = #lines - 2 -- the line of choice 1 (1-based)
  pcall(vim.api.nvim_win_set_cursor, win, { first, 2 })

  local state = { win = win, buf = buf, done = false, opened = vim.uv.now() }
  local function early()
    vim.uv.update_time()
    return vim.uv.now() - state.opened < M.GRACE_MS
  end
  current = state
  function state.answer(n)
    if state.done then
      return
    end
    state.done = true
    if current == state then
      current = nil
    end
    pcall(vim.api.nvim_del_augroup_by_name, "codeshow-prompt")
    if vim.api.nvim_win_is_valid(win) then
      pcall(vim.api.nvim_win_close, win, true)
    end
    vim.schedule(function()
      cb(n)
    end)
  end
  local function map(lhs, fn)
    vim.keymap.set("n", lhs, fn, { buffer = buf, nowait = true, silent = true })
  end
  for i = 1, 3 do
    map(tostring(i), function()
      if i ~= 3 and early() then
        return
      end
      state.answer(i)
    end)
  end
  map("<CR>", function()
    if early() then
      return
    end
    local row = vim.api.nvim_win_get_cursor(win)[1]
    local n = row - first + 1
    state.answer((n >= 1 and n <= 3) and n or 1)
  end)
  for _, k in ipairs({ "<Esc>", "q" }) do
    map(k, function()
      state.answer(3)
    end)
  end
  local group = vim.api.nvim_create_augroup("codeshow-prompt", { clear = true })
  vim.api.nvim_create_autocmd("WinClosed", {
    group = group,
    pattern = tostring(win),
    callback = function()
      state.answer(3)
    end,
  })
  -- Modal: leaving the window brings focus back (the question must be answered).
  vim.api.nvim_create_autocmd("WinEnter", {
    group = group,
    callback = function()
      if not state.done and vim.api.nvim_win_is_valid(win) and vim.api.nvim_get_current_win() ~= win then
        vim.schedule(function()
          if not state.done and vim.api.nvim_win_is_valid(win) then
            vim.api.nvim_set_current_win(win)
          end
        end)
      end
    end,
  })
  return state
end

return M
