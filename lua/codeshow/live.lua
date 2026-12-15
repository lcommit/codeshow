-- Live typing and the live cursor (D190–D199). Neovim has no WebSocket or TLS client, so this
-- starts `codeshow agent` (one per Neovim; JSON lines on its stdin/stdout) and hands it:
--   * the unsaved text of shared files, as line-range edits with versions (nvim_buf_attach
--     on_lines, coalesced to at most one message per ~100 ms per buffer),
--   * the cursor, visual selection and visible range (at most ~20 per second).
-- The agent checks every edit for secrets before anything leaves, keeps one WebSocket to the
-- server, and falls back to plain HTTP. Without the codeshow program (plugin-only installs) none
-- of this runs: the cursor goes over curl as before and there is no live typing.
--
-- Nothing here waits on the agent: writes to its stdin are asynchronous; the on_lines callback
-- only records which lines changed.
local config = require("codeshow.config")

local M = {}

M.COALESCE_MS = 100 -- live typing: at most one message per buffer this often
M.CURSOR_MS = 50 -- live cursor: at most 20 per second

local proc -- the agent (vim.system object)
local proc_gen = 0
local out_buf = ""
local restarts = 0
local buffers = {} -- bufnr -> { rel, v, dirty = {s, oe, ne} | nil, need_full, timer_at, last, detached }
M.mode = nil -- agent connection: connecting|ws|http|offline|unavailable|ended (nil: no agent)
M.sent_edits = 0
M.live_held = {} -- rel -> { hits, fps }: unsaved text held back by the agent (fps: memory only)
local limited = {} -- rel -> true: told once that it is too large to stream
local connected_session

local function notify(msg, level)
  vim.notify("codeshow: " .. msg, level or vim.log.levels.INFO)
end

local function sync()
  return require("codeshow.sync")
end

local function state()
  return sync().state()
end

---Is live typing switched on (config, or :Codeshow typing)?
function M.typing_enabled()
  return config.options.live_typing ~= false
end

---Does the agent carry the cursor right now? Only once it is connected (WebSocket or its HTTP
---fallback); while it connects or the server is unreachable, the plugin's own path (curl, with
---its queue) carries the cursor too.
function M.available()
  return proc ~= nil and (M.mode == "ws" or M.mode == "http")
end

---May buffers stream (edits queue in the agent while it connects or is offline)?
local function streaming()
  return proc ~= nil and M.mode ~= nil and M.mode ~= "unavailable" and M.mode ~= "ended"
end

local function send(msg)
  if not proc then
    return false
  end
  local ok = pcall(function()
    proc:write(vim.json.encode(msg) .. "\n")
  end)
  return ok
end
M._send = send

-- Agent events ------------------------------------------------------------------------------------

local attach_all, detach, flush

local function on_event(ev)
  local S = state()
  if ev.ev == "status" then
    local was = M.mode
    M.mode = ev.mode
    if ev.mode == "unavailable" or ev.mode == "ended" then
      -- An older server (no live endpoints), or the session is over there: the plugin's own path.
      for b in pairs(buffers) do
        detach(b, false)
      end
      if was ~= ev.mode and M.on_unavailable then
        pcall(M.on_unavailable)
      end
    elseif ev.mode == "ws" or ev.mode == "http" then
      if M.on_available then
        pcall(M.on_available)
      end
    end
  elseif ev.ev == "held" then
    if not S then
      return
    end
    local rel = ev.path
    local prev = M.live_held[rel]
    local new = not prev
    for _, fp in ipairs(ev.fps or {}) do
      if not (prev and vim.tbl_contains(prev.fps or {}, fp)) then
        new = true
      end
    end
    M.live_held[rel] = { hits = ev.hits or {}, fps = ev.fps or {} }
    if new then
      local s = require("codeshow.sync")
      notify(("held back your typing in %s. Viewers keep the saved version. :Codeshow allow %s to share it anyway.")
        :format(s.held_text(rel, ev.hits or {}), rel), vim.log.levels.WARN)
    end
  elseif ev.ev == "released" then
    if M.live_held[ev.path] then
      M.live_held[ev.path] = nil
      notify(("sharing your typing in %s again (nothing in it looks like a secret now)"):format(ev.path))
    end
  elseif ev.ev == "resync" then
    for b, st in pairs(buffers) do
      if st.rel == ev.path then
        st.need_full = true
        flush(b)
      end
    end
  elseif ev.ev == "limit" then
    if not limited[ev.path] then
      limited[ev.path] = true
      notify(("not showing your typing in %s live: %s (saves are shared as usual)"):format(ev.path, tostring(ev.error)),
        vim.log.levels.WARN)
    end
  end
end

local function spawn()
  local bin = config.binary()
  if not bin then
    return false
  end
  proc_gen = proc_gen + 1
  local gen = proc_gen
  out_buf = ""
  local ok, p = pcall(vim.system, { bin, "agent" }, {
    stdin = true,
    stdout = function(_, data)
      if not data then
        return
      end
      out_buf = out_buf .. data
      local lines = {}
      while true do
        local nl = out_buf:find("\n", 1, true)
        if not nl then
          break
        end
        lines[#lines + 1] = out_buf:sub(1, nl - 1)
        out_buf = out_buf:sub(nl + 1)
      end
      if #lines > 0 then
        vim.schedule(function()
          if gen ~= proc_gen then
            return
          end
          for _, l in ipairs(lines) do
            local okj, ev = pcall(vim.json.decode, l, { luanil = { object = true, array = true } })
            if okj and type(ev) == "table" then
              on_event(ev)
            end
          end
        end)
      end
    end,
    stderr = function() end,
  }, function()
    vim.schedule(function()
      if gen ~= proc_gen then
        return
      end
      proc, M.mode = nil, nil
      connected_session = nil
      for _, st in pairs(buffers) do
        st.need_full = true
      end
      -- The agent died while sharing: start it again (a few times), else the plugin's own path.
      local S = state()
      if S and S.session and restarts < 5 and S.state ~= "ended" and S.state ~= "stopped" and S.state ~= "expired" then
        restarts = restarts + 1
        vim.defer_fn(function()
          M.connect()
        end, 1000)
      elseif M.on_unavailable then
        pcall(M.on_unavailable)
      end
    end)
  end)
  if not ok then
    return false
  end
  proc = p
  M.mode = "connecting"
  return true
end

---Connect the agent to the current session (start it if needed). Without the codeshow program,
---or for a session that has no live channel, nothing happens.
function M.connect()
  local S = state()
  if not S or not S.session then
    return false
  end
  if not proc and not spawn() then
    M.mode = nil
    return false
  end
  local key = require("codeshow.http")._credential()
  if not key then
    return false
  end
  local allowed = {}
  for rel, fps in pairs(S.allowed or {}) do
    allowed[rel] = vim.tbl_keys(fps)
  end
  for rel, h in pairs(M.live_held) do
    if S.allowed and S.allowed[rel] then
      for _, fp in ipairs(h.fps or {}) do
        if S.allowed[rel][fp] then
          allowed[rel] = allowed[rel] or {}
          table.insert(allowed[rel], fp)
        end
      end
    end
  end
  if vim.tbl_isempty(allowed) then
    allowed = vim.empty_dict()
  end
  local msg = { op = "connect", server = S.server, session = S.session, key = key,
    secret_check = S.secret_mode, allowed = allowed, http_only = M._http_only or nil }
  key = nil
  if connected_session ~= S.session then
    M.live_held, limited = {}, {}
    M.mode = "connecting"
  end
  connected_session = S.session
  send(msg)
  msg.key = nil
  for _, st in pairs(buffers) do
    st.need_full = true
  end
  attach_all()
  return true
end

---Stop streaming (stop, discard, the session ended): buffers are detached, the agent forgets.
function M.disconnect()
  for b in pairs(buffers) do
    detach(b, false)
  end
  if proc then
    send({ op = "disconnect" })
  end
  connected_session = nil
  M.live_held, limited = {}, {}
  if proc then
    M.mode = "connecting"
  end
end

---Quit: close the agent's stdin (it exits).
function M.shutdown()
  proc_gen = proc_gen + 1
  if proc then
    pcall(function()
      proc:write(nil)
    end)
    pcall(function()
      proc:kill(15)
    end)
  end
  proc, M.mode = nil, nil
end

-- Buffers -------------------------------------------------------------------------------------------

---Should buf stream its unsaved text? (a shared, not held-back file of the live session)
local function eligible(b)
  local S = state()
  if not S or not S.session or not M.typing_enabled() or not streaming() then
    return nil
  end
  if S.state == "ended" or S.state == "stopped" or S.state == "expired" or S.gate then
    return nil
  end
  if not vim.api.nvim_buf_is_loaded(b) or vim.bo[b].buftype ~= "" then
    return nil
  end
  local name = vim.api.nvim_buf_get_name(b)
  if name == "" then
    return nil
  end
  local rel = sync().relpath(name) or sync().relpath(vim.fs.normalize(vim.uv.fs_realpath(name) or name))
  if not rel or not sync().is_shared(rel) or (S.held and S.held[rel]) then
    return nil
  end
  local max = config.options.max_file_size or (1024 * 1024)
  local bytes = vim.api.nvim_buf_get_offset(b, vim.api.nvim_buf_line_count(b))
  if bytes > max then
    return nil
  end
  return rel
end

detach = function(b, drop)
  local st = buffers[b]
  if not st then
    return
  end
  st.detached = true -- on_lines returns true next time: Neovim detaches it
  buffers[b] = nil
  if drop ~= false then
    send({ op = "drop", path = st.rel })
  end
end

flush = function(b)
  local st = buffers[b]
  if not st or st.detached then
    return
  end
  st.timer_at = nil
  if not vim.api.nvim_buf_is_valid(b) then
    return detach(b)
  end
  local rel = eligible(b)
  if rel ~= st.rel then
    return detach(b) -- no longer shared, held back on save, typing off, renamed
  end
  if st.need_full then
    st.need_full, st.dirty = false, nil
    st.v = st.v + 1
    send({ op = "buf", path = st.rel, v = st.v, lines = vim.api.nvim_buf_get_lines(b, 0, -1, false) })
  elseif st.dirty then
    local d = st.dirty
    st.dirty = nil
    st.v = st.v + 1
    local lines = vim.api.nvim_buf_get_lines(b, d.s, d.ne, false)
    send({ op = "edit", path = st.rel, v = st.v, s = d.s, e = d.oe, lines = #lines > 0 and lines or vim.NIL })
  else
    return
  end
  st.last = vim.uv.now()
  M.sent_edits = M.sent_edits + 1
end
M._flush = function(b)
  return flush(b)
end

-- Leading edge, then at most once per COALESCE_MS.
local function schedule_flush(b)
  local st = buffers[b]
  if not st or st.timer_at then
    return
  end
  local now = vim.uv.now()
  local wait = math.max(0, (st.last or 0) + M.COALESCE_MS - now)
  st.timer_at = now + wait
  if wait == 0 then
    vim.schedule(function()
      flush(b)
    end)
  else
    vim.defer_fn(function()
      flush(b)
    end, wait)
  end
end

---Start streaming buf (if it is eligible). The first change sends it whole.
function M.attach(b)
  b = b or vim.api.nvim_get_current_buf()
  if buffers[b] then
    return true
  end
  local rel = eligible(b)
  if not rel then
    return false
  end
  local st = { rel = rel, v = 0, need_full = true }
  buffers[b] = st
  local ok = pcall(vim.api.nvim_buf_attach, b, false, {
    on_lines = function(_, buf, _, first, last_old, last_new)
      local s = buffers[buf]
      if s ~= st or st.detached then
        return true
      end
      if not st.need_full then
        local d = st.dirty
        if not d then
          st.dirty = { s = first, oe = last_old, ne = last_new }
        else
          -- Merge: d replaces old [d.s, d.oe) with current [d.s, d.ne); this change replaces
          -- current [first, last_old) with [first, last_new).
          local e = math.max(d.ne, last_old)
          local old_e = e - d.ne + d.oe
          d.s = math.min(d.s, first)
          d.oe = old_e
          d.ne = e + (last_new - last_old)
        end
      end
      schedule_flush(buf)
    end,
    on_reload = function(_, buf)
      if buffers[buf] == st then
        st.need_full = true
        schedule_flush(buf)
      end
    end,
    on_detach = function(_, buf)
      if buffers[buf] == st then
        buffers[buf] = nil
        send({ op = "drop", path = st.rel })
      end
    end,
  })
  if not ok then
    buffers[b] = nil
    return false
  end
  if vim.bo[b].modified then
    schedule_flush(b) -- unsaved changes from before: show them now
  end
  return true
end

attach_all = function()
  for _, b in ipairs(vim.api.nvim_list_bufs()) do
    M.attach(b)
  end
end
M.attach_all = function()
  attach_all()
end

---A buffer was written; its sha256 as saved (from the save path), or nil when it was not shared.
function M.saved(rel, sha)
  for b, st in pairs(buffers) do
    if st.rel == rel then
      if not eligible(b) then
        detach(b) -- held back or excluded on save: its live text goes too
      elseif sha then
        flush(b) -- the text up to the save goes first
        send({ op = "saved", path = rel, sha256 = sha })
      end
    end
  end
end

---Re-check every attached buffer (after a rescan, a hold, :Codeshow unshare).
function M.recheck()
  for b, st in pairs(buffers) do
    if eligible(b) ~= st.rel then
      detach(b)
    end
  end
  attach_all()
end

---:Codeshow allow for live-held text: the agent may send these tokens (this session only).
function M.allow(rel)
  local h = M.live_held[rel]
  local S = state()
  if not h or not S then
    return false
  end
  S.allowed[rel] = S.allowed[rel] or {}
  for _, fp in ipairs(h.fps or {}) do
    S.allowed[rel][fp] = true
  end
  send({ op = "allow", path = rel, fps = h.fps })
  M.live_held[rel] = nil
  return true
end

---Allowed fingerprints changed for rel (:Codeshow allow of a saved file): tell the agent.
function M.allowed_changed(rel)
  local S = state()
  if not S or not S.allowed or not S.allowed[rel] then
    return
  end
  send({ op = "allow", path = rel, fps = vim.tbl_keys(S.allowed[rel]) })
end

---:Codeshow typing on|off
function M.set_typing(on)
  config.options.live_typing = on
  if on then
    attach_all()
  else
    for b in pairs(buffers) do
      detach(b, true)
    end
  end
end

function M.attached()
  local n = 0
  for _ in pairs(buffers) do
    n = n + 1
  end
  return n
end

-- Cursor -------------------------------------------------------------------------------------------

local cursor_timer_at, cursor_last = nil, 0
local cursor_fn

---The cursor, visual selection and visible range of the current window (shared file), or
---{private = true}, or nil (a help/terminal/scratch window: keep the last one).
function M.cursor_table()
  local b = vim.api.nvim_get_current_buf()
  if vim.bo[b].buftype ~= "" or vim.api.nvim_buf_get_name(b) == "" then
    return nil
  end
  local rel = sync().relpath(vim.api.nvim_buf_get_name(b))
  if not rel or not sync().is_shared(rel) then
    return { private = true }
  end
  local pos = vim.api.nvim_win_get_cursor(0)
  local c = { file = rel, line = pos[1], col = pos[2] + 1, top = vim.fn.line("w0"), bottom = vim.fn.line("w$") }
  local mode = vim.fn.mode()
  if mode == "v" or mode == "V" or mode == "\22" then
    local v = vim.fn.getpos("v")
    local a, z = { v[2], v[3] }, { pos[1], pos[2] + 1 }
    if a[1] > z[1] or (a[1] == z[1] and a[2] > z[2]) then
      a, z = z, a
    end
    c.sel = { line = a[1], col = a[2], end_line = z[1], end_col = z[2], mode = mode == "\22" and "b" or mode }
  end
  return c
end

local function cursor_send()
  cursor_timer_at = nil
  if not M.available() then
    return
  end
  local c = M.cursor_table()
  if c == nil then
    return
  end
  cursor_last = vim.uv.now()
  send({ op = "cursor", cursor = c })
end

---A cursor event: leading edge, then at most once per CURSOR_MS.
function M.cursor_moved()
  if cursor_timer_at then
    return
  end
  local now = vim.uv.now()
  local wait = math.max(0, cursor_last + M.CURSOR_MS - now)
  cursor_timer_at = now + wait
  if wait == 0 then
    vim.schedule(cursor_send)
  else
    vim.defer_fn(cursor_send, wait)
  end
end
cursor_fn = M.cursor_moved

return M
