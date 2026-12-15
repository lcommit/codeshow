-- Local history of shares and the shares that are live until :Codeshow stop (D170-D172).
--
--   $XDG_STATE_HOME/codeshow/history.jsonl   one JSON object per event (start, stop, ended)
--   $XDG_STATE_HOME/codeshow/active.json     {"v":1,"shares":[…]}: live until :Codeshow stop
--
-- (~/.local/state/codeshow on macOS too; %LOCALAPPDATA%\codeshow on Windows.) Both are 0600 in
-- a 0700 folder. They never hold a key or a token and never file contents: server, project
-- folder, session id, links, times. The `codeshow` program reads and writes the same files
-- (`codeshow history`, `codeshow link`, `codeshow stop`).
--
-- Writes never block the editor: they go through a queue of libuv requests (asynchronous). Only
-- the goodbye on quitting writes synchronously (Neovim is exiting). Reads are synchronous and
-- small (active.json is a few hundred bytes; history.jsonl is kept to the last MAX lines).
local M = {}

M.MAX = 1000 -- events kept in history.jsonl
local TRIM_AT = 64 * 1024 -- past this size, each append counts the lines (and trims past MAX)

local uv = vim.uv

local function iso(t)
  return os.date("!%Y-%m-%dT%H:%M:%SZ", t or os.time())
end
M.iso = iso

---Parse "2026-12-15T17:02:11Z" into os.time() (UTC); nil if not that shape.
function M.parse_time(s)
  local y, mo, d, h, mi, se = tostring(s or ""):match("^(%d+)-(%d+)-(%d+)T(%d+):(%d+):(%d+)")
  if not y then
    return nil
  end
  local t = os.time({ year = tonumber(y), month = tonumber(mo), day = tonumber(d), hour = tonumber(h), min = tonumber(mi), sec = tonumber(se), isdst = false })
  -- os.time reads the table as local time: correct by the local offset (UTC → local).
  local now = os.time()
  local offset = os.difftime(os.time(os.date("*t", now)), os.time(os.date("!*t", now)))
  return t + offset
end

function M.dir()
  local base = vim.env.XDG_STATE_HOME
  if base and base ~= "" and base:match("^/") then
    return vim.fs.joinpath(base, "codeshow")
  end
  if vim.fn.has("win32") == 1 and vim.env.LOCALAPPDATA and vim.env.LOCALAPPDATA ~= "" then
    return vim.fs.joinpath(vim.env.LOCALAPPDATA, "codeshow")
  end
  return vim.fs.joinpath(uv.os_homedir() or "~", ".local", "state", "codeshow")
end

function M.history_path()
  return vim.fs.joinpath(M.dir(), "history.jsonl")
end

function M.active_path()
  return vim.fs.joinpath(M.dir(), "active.json")
end

local dir_checked
local function ensure_dir_sync()
  local d = M.dir()
  if dir_checked == d then
    return true
  end
  if not uv.fs_stat(d) then
    vim.fn.mkdir(vim.fs.dirname(d), "p", 448)
    uv.fs_mkdir(d, 448) -- 0700
  end
  if not uv.fs_stat(d) then
    return false
  end
  uv.fs_chmod(d, 448) -- a folder made by something else (or an older version) is closed too
  dir_checked = d
  return true
end

-- The write queue: one job at a time, each job(done) uses only asynchronous libuv calls.
local queue, running = {}, false

local function run_next()
  if running or #queue == 0 then
    return
  end
  running = true
  local job = table.remove(queue, 1)
  local finished = false
  local function done()
    if finished then
      return
    end
    finished = true
    running = false
    vim.schedule(run_next)
  end
  local ok = pcall(job, done)
  if not ok then
    done()
  end
end

local exit_hook = false

local function enqueue(job)
  if not exit_hook then
    -- Neovim quitting right after a change (:Codeshow stop, then :q): finish the writes first.
    exit_hook = true
    vim.api.nvim_create_autocmd("VimLeavePre", {
      group = vim.api.nvim_create_augroup("codeshow_history", { clear = true }),
      callback = function()
        M.flush(1500)
      end,
    })
  end
  queue[#queue + 1] = job
  run_next()
end

---Wait (at most ms) for queued writes (tests, and before reading what was just written).
function M.flush(ms)
  vim.wait(ms or 2000, function()
    return not running and #queue == 0
  end, 5)
end

---Asynchronously write data to path via a temporary file and a rename (0600).
local function write_atomic(path, data, cb)
  local tmp = path .. ".tmp" .. tostring(uv.os_getpid())
  uv.fs_open(tmp, "w", 384, function(err, fd)
    if err or not fd then
      return cb(false)
    end
    uv.fs_write(fd, data, -1, function()
      uv.fs_fchmod(fd, 384, function()
        uv.fs_close(fd, function()
          uv.fs_rename(tmp, path, function(rerr)
            if rerr then
              uv.fs_unlink(tmp, function() end)
            end
            cb(not rerr)
          end)
        end)
      end)
    end)
  end)
end

local function read_sync(path)
  local fd = uv.fs_open(path, "r", 384)
  if not fd then
    return nil
  end
  local st = uv.fs_fstat(fd)
  local data = st and uv.fs_read(fd, st.size, 0) or nil
  uv.fs_close(fd)
  return data
end

local function clean(ev)
  local out = { v = 1, t = ev.t or iso() }
  for k, v in pairs(ev) do
    if v ~= nil and v ~= "" and v ~= false and k ~= "key" and k ~= "token" then
      out[k] = v
    end
  end
  return out
end

-- Keep the last MAX lines (called from inside a queue job).
local function trim(path, cb)
  uv.fs_open(path, "r", 384, function(err, fd)
    if err or not fd then
      return cb()
    end
    uv.fs_fstat(fd, function(_, st)
      if not st then
        return uv.fs_close(fd, cb)
      end
      uv.fs_read(fd, st.size, 0, function(_, data)
        uv.fs_close(fd, function()
          local lines = vim.split(data or "", "\n", { trimempty = true })
          if #lines <= M.MAX then
            return cb()
          end
          local keep = { unpack(lines, #lines - M.MAX + 1) }
          write_atomic(path, table.concat(keep, "\n") .. "\n", function()
            cb()
          end)
        end)
      end)
    end)
  end)
end

---Append one event (asynchronously). ev: { event = "start"|"stop"|"ended", server, project, root,
---session, link, frozen_link, deleted, throwaway, anonymous, discord, reason }.
function M.append(ev)
  local line = vim.json.encode(clean(ev)) .. "\n"
  enqueue(function(done)
    if not ensure_dir_sync() then
      return done()
    end
    local path = M.history_path()
    uv.fs_open(path, "a", 384, function(err, fd)
      if err or not fd then
        return done()
      end
      uv.fs_fchmod(fd, 384, function() -- 0600 even if the file was made another way
      uv.fs_write(fd, line, -1, function()
        uv.fs_fstat(fd, function(_, st)
          uv.fs_close(fd, function()
            if st and st.size > TRIM_AT then
              return trim(path, done)
            end
            done()
          end)
        end)
      end)
      end)
    end)
  end)
end

---Append synchronously (VimLeavePre only: Neovim is exiting, queued jobs would be lost).
function M.append_sync(ev)
  M.flush(500)
  if not ensure_dir_sync() then
    return
  end
  local fd = uv.fs_open(M.history_path(), "a", 384)
  if fd then
    uv.fs_fchmod(fd, 384)
    uv.fs_write(fd, vim.json.encode(clean(ev)) .. "\n", -1)
    uv.fs_close(fd)
  end
end

---All events, oldest first (bad lines skipped).
function M.events()
  M.flush(1000)
  local data = read_sync(M.history_path())
  local out = {}
  for _, l in ipairs(vim.split(data or "", "\n", { trimempty = true })) do
    local ok, ev = pcall(vim.json.decode, l, { luanil = { object = true, array = true } })
    if ok and type(ev) == "table" and type(ev.event) == "string" then
      out[#out + 1] = ev
    end
  end
  return out
end

-- Active shares ------------------------------------------------------------------------------------

---The active shares: { {root, server, session, link, title, throwaway, started}, ... }.
function M.active()
  local data = read_sync(M.active_path())
  local ok, j = pcall(vim.json.decode, data or "", { luanil = { object = true, array = true } })
  if not ok or type(j) ~= "table" or type(j.shares) ~= "table" then
    return {}
  end
  local out = {}
  for _, s in ipairs(j.shares) do
    if type(s) == "table" and type(s.root) == "string" and type(s.session) == "string" then
      out[#out + 1] = s
    end
  end
  return out
end

-- Changes to active.json: read-modify-write inside a queue job (the CLI may have changed it).
local function update_active(fn)
  enqueue(function(done)
    if not ensure_dir_sync() then
      return done()
    end
    local list = fn(M.active())
    write_atomic(M.active_path(), vim.json.encode({ v = 1, shares = list }) .. "\n", function()
      done()
    end)
  end)
end

---Record a share as active (replaces another one of the same folder).
function M.set_active(share)
  local entry = {
    root = share.root, server = share.server, session = share.session, link = share.link,
    title = share.title, throwaway = share.throwaway == true, started = share.started or iso(),
  }
  update_active(function(list)
    local out = {}
    for _, s in ipairs(list) do
      if s.root ~= entry.root and s.session ~= entry.session then
        out[#out + 1] = s
      end
    end
    out[#out + 1] = entry
    return out
  end)
end

function M.remove_active(session)
  update_active(function(list)
    local out = {}
    for _, s in ipairs(list) do
      if s.session ~= session then
        out[#out + 1] = s
      end
    end
    return out
  end)
end

---Is abs (a file or folder) the folder root or inside it?
local function within(root, abs)
  return abs == root or abs:sub(1, #root + 1) == root .. "/"
end
M.within = within

---The active share for a path (a folder or a file), or nil.
function M.active_for(path)
  if not path or path == "" then
    return nil
  end
  local abs = vim.fs.normalize(uv.fs_realpath(path) or path)
  local best
  for _, s in ipairs(M.active()) do
    if within(s.root, abs) and (not best or #s.root > #best.root) then
      best = s
    end
  end
  return best
end

-- One entry per share --------------------------------------------------------------------------------

---Shares, newest first: { time, project, root, server, session, kind, link, throwaway }.
---kind: "live" (active), "snapshot" (stopped, frozen link), "deleted" (throwaway: the code is
---gone), "discord" (no link), "ended" (ended on the server), "unknown" (started, no end known).
function M.entries()
  local by, order = {}, {}
  for _, ev in ipairs(M.events()) do
    local id = ev.session or ("?" .. #order)
    local e = by[id]
    if not e then
      e = { session = ev.session, kind = "unknown" }
      by[id] = e
      order[#order + 1] = id
    end
    e.server = ev.server or e.server
    e.project = ev.project or e.project
    e.root = ev.root or e.root
    if ev.event == "start" then
      e.time = ev.t
      e.link = ev.link or e.link
      e.live_link = ev.link or e.live_link
      e.throwaway = ev.throwaway == true or e.throwaway
      e.discord = ev.discord == true or e.discord
      if e.discord then
        e.kind = "discord"
      end
    elseif ev.event == "stop" or ev.event == "ended" then
      e.time = e.time or ev.t
      if ev.deleted or e.throwaway then
        e.kind, e.link = "deleted", nil
      elseif ev.frozen_link then
        e.kind, e.link = "snapshot", ev.frozen_link
      elseif e.discord then
        e.kind = "discord"
      else
        e.kind, e.link = "ended", nil -- the live link is dead and nothing was frozen
      end
      e.reason = ev.reason
    end
  end
  for _, s in ipairs(M.active()) do
    local e = by[s.session]
    if not e then
      e = { session = s.session, time = s.started, project = s.title, root = s.root, server = s.server }
      by[s.session] = e
      order[#order + 1] = s.session
    end
    e.kind, e.link, e.throwaway = "live", s.link, s.throwaway == true
  end
  local out = {}
  for _, id in ipairs(order) do
    local e = by[id]
    if e.discord then
      e.link = nil
    end
    if e.kind == "deleted" or e.kind == "discord" or (e.kind == "unknown" and e.throwaway) then
      e.link = nil -- a throwaway with no end recorded (Neovim crashed): its code is gone or soon will be
    end
    out[#out + 1] = e
  end
  table.sort(out, function(a, b)
    return (a.time or "") > (b.time or "")
  end)
  return out
end

---The share whose link still works: a live one first, else the newest frozen snapshot; for this
---project (root), else any. Never a share that ended, was deleted or may have ended (its live
---link is dead or soon will be). Same rule as `codeshow link`. Returns entry, mine.
function M.latest_link(root)
  local list = M.entries()
  local function pick(match)
    for _, kind in ipairs({ "live", "snapshot" }) do
      for _, e in ipairs(list) do
        if e.kind == kind and e.link and match(e) then
          return e
        end
      end
    end
  end
  if root then
    local real = {} -- symlinks resolved on both sides (/tmp and /private/tmp on macOS), once per root
    local function rp(p)
      if real[p] == nil then
        real[p] = vim.fs.normalize(uv.fs_realpath(p) or p)
      end
      return real[p]
    end
    local e = pick(function(x)
      return x.root ~= nil and (within(x.root, root) or within(rp(x.root), rp(root)))
    end)
    if e then
      return e, true
    end
  end
  local e = pick(function()
    return true
  end)
  if e then
    return e, false
  end
end

M.KIND_TEXT = {
  live = "live now",
  snapshot = "snapshot",
  deleted = "throwaway — deleted",
  discord = "Discord (no link)",
  ended = "ended on the server",
  unknown = "may have ended",
}

---"Dec 15 17:02" (local time).
function M.when(t)
  local secs = M.parse_time(t)
  if not secs then
    return "?"
  end
  return os.date("%b %d %H:%M", secs)
end

return M
