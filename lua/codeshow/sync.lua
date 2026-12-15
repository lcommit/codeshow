-- The sync engine. It keeps the *desired* state (the shared files, the cursor, "end
-- requested") and the *acknowledged* server state, and a single pump sends whatever differs,
-- one request at a time. Because each request is built from the latest desired state at send
-- time, rapid edits coalesce, and after an outage everything catches up in a few requests.
-- Nothing here ever waits on the network: all I/O is vim.system callbacks.
local config = require("codeshow.config")
local http = require("codeshow.http")
local scan = require("codeshow.scan")
local secrets = require("codeshow.secrets")
local history = require("codeshow.history")

local M = {}

local BATCH_BYTES = 8 * 1024 * 1024

-- Editor presence (D173): a heartbeat every HEARTBEAT_MS while this Neovim shares, a goodbye when
-- it quits. The server shows viewers "the streamer's editor is closed" after ~60 s of silence.
M.HEARTBEAT_MS = 20000
local function random_id()
  local ok, b = pcall(vim.uv.random, 9)
  if not ok or not b then
    b = tostring(vim.uv.hrtime()) .. tostring(math.random())
  end
  return "nvim-" .. (b:gsub(".", function(c) return ("%02x"):format(c:byte()) end)):sub(1, 18)
end
M.EDITOR_ID = random_id()

---@class codeshow.State
local S

local function notify(msg, level)
  vim.notify("codeshow: " .. msg, level or vim.log.levels.INFO)
end

local generation = 0

local function new_state(root, title, rules, kind)
  generation = generation + 1
  kind = kind or {}
  return {
    root = root,
    title = title,
    rules = rules,     -- the project's own choices (config.toml), or nil = everything
    throwaway = kind.throwaway == true or kind.anonymous == true, -- deleted on stop, never frozen
    anonymous = kind.anonymous == true, -- no key: a session-scoped token (memory only, in http)
    discord = kind.discord == true,     -- :Codeshow discord: shown in the Discord Activity, no link
    discord_user = kind.discord_user,   -- the Discord name the streamer signed in as
    private = 0,       -- files left out by those choices (never named to the server)
    server = kind.server or config.server(), -- Discord: <relay>/discord
    key_hint = nil,
    session = nil,     -- session id
    link = nil,        -- live viewer link
    frozen_link = nil, -- after end
    files = {},        -- desired: rel -> {sha, size}
    excluded = {},     -- { {rel, reason} }
    remote = nil,      -- acknowledged: rel -> sha (nil = server state unknown)
    remote_hash = nil, -- acknowledged manifest hash
    known_blobs = {},  -- sha -> true: the server has it
    excluded_dirty = true,
    cursor = nil,      -- desired cursor (table) or false (no shared file in view)
    cursor_sent = nil, -- encoded cursor last acknowledged
    want_end = false,
    state = "starting", -- starting|scanning|syncing|connected|offline|throttled|unauthorized|error|expired|ended|stopped
    busy = false,
    scanned = false,
    failures = 0,
    retry_timer = nil,
    last_push = nil,   -- os.time() of the last acknowledged write
    last_error = nil,
    started_at = os.time(),
    generation = generation,
    -- Secret check (D150-D154). Never holds a matched value: hits are line + rule name, fps are
    -- rule id + sha256 of the value, in memory only.
    secret_mode = kind.secret_mode or config.secret_check(), -- "ask" | "hold" | "off"
    held = {},         -- rel -> { hits, fps, sticky, kept }: not uploaded (kept: the last safe version, still shown)
    allowed = {},      -- rel -> { [fp] = true }: "Go live anyway" / :Codeshow allow, this session only
    gate = false,      -- waiting for the go-live (or share) question: nothing is sent meanwhile
    resumed = false,   -- picked up from active.json (a share that outlived an earlier Neovim)
    checking = false,  -- resuming: waiting for the server to confirm the session is still live
    no_presence = kind.discord == true, -- the server (or the Discord relay) has no presence API
    hb_timer = nil,
  }
end

function M.state()
  return S
end

local function url(path)
  return S.server .. path
end

local function count_keys(t)
  local n = 0
  for _ in pairs(t or {}) do
    n = n + 1
  end
  return n
end

---Changes not yet acknowledged by the server.
function M.pending()
  if not S then
    return 0
  end
  local n = 0
  if S.remote == nil then
    n = count_keys(S.files)
  else
    for rel, f in pairs(S.files) do
      if S.remote[rel] ~= f.sha then
        n = n + 1
      end
    end
    for rel in pairs(S.remote) do
      if not S.files[rel] then
        n = n + 1
      end
    end
  end
  if S.cursor ~= nil and vim.json.encode(S.cursor or vim.NIL) ~= S.cursor_sent then
    n = n + 1
  end
  if S.want_end then
    n = n + 1
  end
  return n
end

local pump

local function schedule_retry()
  if S.retry_timer then
    return
  end
  local o = config.options
  local delay = math.min(o.max_backoff, 1000 * 2 ^ math.min(S.failures - 1, 10))
  delay = math.floor(delay * (0.8 + 0.4 * math.random()))
  local gen = S.generation
  S.retry_at = vim.uv.now() + delay
  S.retry_timer = vim.defer_fn(function()
    if S and S.generation == gen then
      S.retry_timer = nil
      pump()
    end
  end, delay)
end

---Classify a failed response. Returns true if the pump should continue immediately.
local function failed(res, what)
  local gen = S.generation
  if res.status == 0 or res.status >= 500 or res.status == 429 then
    S.failures = S.failures + 1
    local was = S.state
    if res.status == 429 then
      -- Rate limited: keep everything queued and retry with backoff.
      local m = type(res.body) == "table" and res.body.error or "too many requests"
      S.state = "throttled"
      S.last_error = what .. ": " .. m
      if was ~= "throttled" then
        notify("the server is rate limiting (" .. m .. "); changes stay queued", vim.log.levels.WARN)
      end
      if S.generation == gen then
        schedule_retry()
      end
      return false
    end
    S.state = "offline"
    S.last_error = what .. ": " .. (res.err or ("HTTP " .. res.status))
    if was ~= "offline" and S.failures >= 2 then
      notify("server unreachable, will keep retrying (" .. S.last_error .. ")", vim.log.levels.WARN)
    end
    if S.generation == gen then
      schedule_retry()
    end
    return false
  end
  local msg = type(res.body) == "table" and res.body.error or tostring(res.body or "")
  if (S.anonymous and res.status == 401) or (S.throwaway and res.status == 404) then
    -- The server ended this throwaway session (idle, maximum length, operator): its token is
    -- gone (anonymous: 401) or the session is (keyed: 404). Never start a new one silently.
    M.expired()
    return false
  end
  if S.anonymous and res.status == 403 then
    S.state = "unauthorized"
    S.last_error = what .. ": refused: " .. msg
    notify(("the server refused this throwaway session's request (%s). Sharing has stopped."):format(msg), vim.log.levels.ERROR)
    return false
  end
  if S.discord and (res.status == 401 or res.status == 403) then
    S.state = "unauthorized"
    S.last_error = "Discord sign-in refused: " .. msg
    notify(("the relay refused your Discord sign-in (%s). Sharing has stopped; "
      .. "run :Codeshow discord signin, then :Codeshow discord."):format(msg), vim.log.levels.ERROR)
    return false
  end
  if res.status == 401 or res.status == 403 then
    -- Revoked, expired, suspended or wrong scope: stop sending (nothing is retried with a bad
    -- key) and say so plainly. Edits stay local; :Codeshow start with a good key resumes.
    S.state = "unauthorized"
    S.last_error = ("key %s rejected: %s"):format(S.key_hint or "?", msg)
    notify(("the server rejected key %s (%s). Sharing has stopped; nothing more is sent. "
      .. "Put a valid key in place, then :Codeshow start."):format(S.key_hint or "?", msg), vim.log.levels.ERROR)
    return false
  end
  S.state = "error"
  S.last_error = what .. ": HTTP " .. res.status .. " " .. msg
  notify(S.last_error, vim.log.levels.ERROR)
  return false
end

local function ok(res)
  return res.status >= 200 and res.status < 300
end

local function excluded_paths()
  local out = {}
  for _, e in ipairs(S.excluded) do
    out[#out + 1] = e[1]
  end
  table.sort(out)
  return out
end

---Apply the project's choices: files they did not choose stay entirely local (not even their
---names go to the server, so they are dropped from `excluded` too).
local function apply_rules(files, excluded)
  if not S.rules then
    return files, excluded, 0
  end
  local out, ex, private = {}, {}, 0
  for rel, f in pairs(files) do
    if config.allowed(S.rules, rel) then
      out[rel] = f
    else
      private = private + 1
    end
  end
  for _, e in ipairs(excluded) do
    if config.allowed(S.rules, e[1]) then
      ex[#ex + 1] = e
    end
  end
  return out, ex, private
end
M.apply_rules = function(files, excluded)
  return apply_rules(files, excluded)
end

local function mark_excluded(rel, reason)
  if S.files[rel] then
    S.files[rel] = nil
    S.excluded[#S.excluded + 1] = { rel, reason }
    S.excluded_dirty = true
    notify(("not sharing %s (%s)"):format(rel, reason), vim.log.levels.WARN)
  end
end

-- History and active shares (D170-D172) --------------------------------------------------------------

---Shares that outlive this Neovim (until :Codeshow stop): keyed ones. An anonymous throwaway
---token or a Discord sign-in only ever lives in memory, so those still end when Neovim quits.
local function persistent()
  return S ~= nil and not S.anonymous and not S.discord
end
M.persistent = function()
  return persistent()
end

local function event(ev, extra)
  local e = {
    event = ev, server = S.server, project = vim.fs.basename(S.root), root = S.root, session = S.session,
    throwaway = S.throwaway or nil, anonymous = S.anonymous or nil, discord = S.discord or nil,
  }
  for k, v in pairs(extra or {}) do
    e[k] = v
  end
  return e
end

local function record_start()
  history.append(event("start", { link = (not S.discord) and S.link or nil }))
  if persistent() then
    history.set_active({ root = S.root, server = S.server, session = S.session, link = S.link, title = S.title,
      throwaway = S.throwaway, started = history.iso(S.started_at) })
  end
end

---The share is over (stopped, deleted, ended on the server): history + no longer active.
local function record_end(ev, extra, sync_write)
  if not S or not S.session or S.recorded_end then
    return
  end
  S.recorded_end = true
  if sync_write then
    history.append_sync(event(ev, extra))
  else
    history.append(event(ev, extra))
  end
  if persistent() then
    history.remove_active(S.session)
  end
end

local function live_off()
  if M.on_live_off then
    pcall(M.on_live_off)
  end
end

local function stop_heartbeat()
  if S and S.hb_timer then
    pcall(function()
      S.hb_timer:stop()
      S.hb_timer:close()
    end)
    S.hb_timer = nil
  end
end

---The server ended this (keyed, not throwaway) share: idle timeout, takedown, stopped from another
---Neovim or `codeshow stop`. Stop sending, say so once, forget it locally.
local function server_ended(reason)
  if not S or S.state == "ended" or S.state == "stopped" then
    return
  end
  S.state = "ended"
  S.want_end = false
  S.last_error = "the server ended this session (" .. reason .. ")"
  stop_heartbeat()
  live_off()
  record_end("ended", { reason = reason })
  notify(("your share of %s has ended on the server (%s); :Codeshow start begins a new one"):format(
    vim.fs.basename(S.root), reason), vim.log.levels.WARN)
  if M.on_ended then
    pcall(M.on_ended)
  end
end

local function done_ok()
  S.failures = 0
  S.last_error = nil
  if S.state == "offline" or S.state == "throttled" or S.state == "syncing" or S.state == "starting" then
    S.state = "syncing"
  end
end


-- Secret check ------------------------------------------------------------------------------------

local function article(name)
  return (name:match("^[AEIOUaeiou]") or name:match("^npm")) and "an " or "a "
end

---Does this file entry carry a hit the streamer has not allowed (for rel, this session)?
local function blocked(rel, e)
  if not e or not e.fps or S.secret_mode == "off" then
    return false
  end
  local ok_fps = S.allowed[rel] or {}
  for fp in pairs(e.fps) do
    if not ok_fps[fp] then
      return true
    end
  end
  return false
end
M._blocked = function(rel, e)
  return blocked(rel, e)
end

---The hits of e that the streamer has not allowed (all of them when nothing is allowed).
local function new_hits(rel, hits)
  local ok_fps = S.allowed[rel]
  if not ok_fps then
    return hits
  end
  local out = {}
  for _, h in ipairs(hits or {}) do
    for _, fp in ipairs(h.fps or { "?" }) do
      if not ok_fps[fp] then
        out[#out + 1] = h
        break
      end
    end
  end
  return #out > 0 and out or hits
end

---"config.py: line 12 looks like an OpenAI API key" (+ "(and 2 more)"). Names and lines only.
local function held_text(rel, hits)
  local h = hits[1]
  local s = ("%s: line %d looks like %s%s"):format(rel, h.line, article(h.name), h.name)
  if #hits > 1 then
    s = s .. (" (and %d more)"):format(#hits - 1)
  end
  return s
end
M.held_text = held_text

---The (rel, hits) of every file in `files` that is blocked, sorted by path.
local function blocked_list(files)
  local list = {}
  for rel, e in pairs(files) do
    if blocked(rel, e) then
      list[#list + 1] = { rel = rel, hits = e.hits, fps = e.fps }
    end
  end
  table.sort(list, function(a, b)
    return a.rel < b.rel
  end)
  return list
end

local function hold(rel, e, sticky, kept)
  local h = S.held[rel]
  S.held[rel] = { hits = e.hits, fps = e.fps, sticky = sticky or (h and h.sticky) or false, kept = kept }
end

---Apply the check to a fresh file table (rescan, a save): a blocked file is held back. A file
---already shared keeps its last safe version on the server (`prev`, still shown to viewers); a
---file never shared is not sent at all. Held files whose secret is gone (or allowed) are shared
---again, unless the streamer held them explicitly ("Go live without these files"). With
---`collect`, new holds are returned instead of announced (for the :Codeshow share question).
---`complete`: files is the whole share group (a rescan): held files no longer in it are forgotten.
local function gate_files(files, prev, complete, collect)
  local fresh, present = {}, {}
  for rel in pairs(files) do
    present[rel] = true
  end
  for rel, e in pairs(files) do
    local h = S.held[rel]
    if blocked(rel, e) then
      local kept = h and h.kept
      if h == nil and prev and prev[rel] and not blocked(rel, prev[rel]) and prev[rel].sha ~= e.sha then
        kept = prev[rel] -- the version viewers already have, without the secret
      end
      if h and h.sticky then
        kept = nil
      end
      local is_new = h == nil
      if not is_new then
        for fp in pairs(e.fps) do
          if not (h.fps and h.fps[fp]) and not (S.allowed[rel] or {})[fp] then
            is_new = true -- another token in a file already held: say so too
          end
        end
      end
      hold(rel, e, nil, kept)
      files[rel] = kept or nil
      if is_new then
        fresh[#fresh + 1] = { rel = rel, hits = new_hits(rel, e.hits), fps = e.fps, kept = kept ~= nil }
      end
    elseif h and h.sticky then
      files[rel] = nil -- held for this session by the streamer's choice
    elseif h then
      S.held[rel] = nil
      notify(("sharing %s again (nothing in it looks like a secret now)"):format(rel))
    end
  end
  if complete then
    for rel in pairs(S.held) do
      if not present[rel] then
        S.held[rel] = nil -- deleted, or no longer chosen for sharing
      end
    end
  end
  table.sort(fresh, function(a, b)
    return a.rel < b.rel
  end)
  if collect then
    return fresh
  end
  for _, f in ipairs(fresh) do
    notify(("held back %s. %s:Codeshow allow %s to share it anyway."):format(held_text(f.rel, f.hits),
      f.kept and "Viewers keep the version they had. " or "", f.rel), vim.log.levels.WARN)
  end
  return fresh
end
M._gate_files = function(files, prev, complete, collect)
  return gate_files(files, prev, complete, collect)
end

---Hold every file of `list` for this session (the streamer chose "without these files", or there
---is no one to ask) and drop it from the share group.
local function hold_all(list)
  for _, f in ipairs(list) do
    S.held[f.rel] = { hits = f.hits, fps = f.fps, sticky = true }
    S.files[f.rel] = nil
  end
end

---Remember the streamer's "anyway" for these files (their current tokens, this session only).
local function allow_all(list)
  for _, f in ipairs(list) do
    S.allowed[f.rel] = S.allowed[f.rel] or {}
    for fp in pairs(f.fps or {}) do
      S.allowed[f.rel][fp] = true
    end
    S.held[f.rel] = nil
  end
end

local function list_text(list, max)
  local parts = {}
  for _, f in ipairs(list) do
    for _, h in ipairs(f.hits) do
      parts[#parts + 1] = ("%s:%d %s"):format(f.rel, h.line, h.name)
    end
  end
  if #parts > max then
    local n = #parts - max
    parts = vim.list_slice(parts, 1, max)
    parts[#parts + 1] = ("and %d more"):format(n)
  end
  return table.concat(parts, ", ")
end
M.list_text = list_text

-- Steps --------------------------------------------------------------------------------------

local function session_started(body, cb)
  S.session, S.link = body.id, body.link
  S.remote, S.remote_hash, S.cursor_sent = nil, nil, nil
  S.idle_timeout, S.max_duration = tonumber(body.idle_timeout), tonumber(body.max_duration)
  done_ok()
  record_start()
  M.start_heartbeat()
  if M.on_session then
    pcall(M.on_session) -- live typing and the live cursor (codeshow agent)
  end
  if S.discord then
    -- No link: viewers watch in the codeshow Activity of the voice channel the streamer opens it in.
    S.link = nil
    notify(("live in Discord as %s: open the codeshow Activity in a voice channel "
      .. "(throwaway: deleted when you stop)"):format(S.discord_user or "you"))
    return cb(true)
  end
  if config.options.copy_link_on_start then
    require("codeshow.clipboard").copy(S.link)
  end
  local stays = persistent() and "; it stays live when you quit Neovim, until :Codeshow stop" or ""
  if S.throwaway then
    notify("live at " .. S.link .. " (throwaway: deleted when you stop" .. stays .. ")")
  else
    notify("live at " .. S.link .. (stays ~= "" and (" (" .. stays:sub(3) .. ")") or ""))
  end
  cb(true)
end

-- Anonymous throwaway session: no key; the answer carries a token for this session only. It is
-- handed to http (memory only) and dropped from the response at once.
local function step_anonymous(cb)
  http.request({ method = "POST", url = url("/api/v1/throwaway"), json = { title = S.title }, auth = false }, function(res)
    local body = type(res.body) == "table" and res.body or nil
    local token = body and body.token
    if body then
      body.token = nil
    end
    if ok(res) and type(token) == "string" and token:match("^cs_tmp_[%w]+$") and body.id then
      http.set_token(token)
      token = nil
      S.limits = body.limits
      return session_started(body, cb)
    end
    if ok(res) then
      S.state = "error"
      S.last_error = "start throwaway session: the server's answer has no session token"
      notify(S.last_error, vim.log.levels.ERROR)
      return cb(false)
    end
    if res.status ~= 0 and body and body.error and (res.status == 404 or res.status == 429 or res.status == 503 or res.status < 500) then
      -- Not enabled, per-address limits, server full: retrying would not help; say why.
      S.state = "error"
      S.last_error = "start throwaway session: " .. tostring(body.error)
      notify("cannot start a throwaway session: " .. tostring(body.error), vim.log.levels.ERROR)
      return cb(false)
    end
    return cb(failed(res, "start throwaway session"))
  end)
end

local function step_session(cb)
  if S.anonymous then
    return step_anonymous(cb)
  end
  local body = { title = S.title }
  if S.throwaway then
    body.throwaway = true
  end
  http.request({ method = "POST", url = url("/api/v1/sessions"), json = body }, function(res)
    if not ok(res) then
      return cb(failed(res, "start session"))
    end
    if S.throwaway and res.body.throwaway ~= true then
      notify("this server does not know throwaway sessions (older version): the session is "
        .. "an ordinary one, but :Codeshow stop still deletes it", vim.log.levels.WARN)
    end
    session_started(res.body, cb)
  end)
end

-- Upload the blobs in `need` (sha -> rel) in batches.
local function upload_blobs(need, cb)
  local shas = vim.tbl_keys(need)
  table.sort(shas)
  local i = 1
  local function next_batch()
    if i > #shas then
      return cb(true)
    end
    local parts, size, batch = {}, 0, {}
    while i <= #shas and (size == 0 or size < BATCH_BYTES) do
      local sha = shas[i]
      local rel = need[sha]
      i = i + 1
      -- A file that left the share group while a request was in flight (unshared, held, deleted,
      -- excluded) is not read or sent at all: its bytes now may be the reason it left.
      local data, actual
      if S.files[rel] then
        data, actual = scan.read_for_upload(S.root, rel)
      end
      local hits, fps
      if data and S.secret_mode ~= "off" then
        -- The last word: the exact bytes about to leave are checked again.
        hits, fps = secrets.scan(data, true)
      end
      if not S.files[rel] then
        -- no longer shared: nothing to send
      elseif data and blocked(rel, { hits = hits, fps = fps }) then
        local fresh = not S.held[rel]
        S.held[rel] = { hits = hits, fps = fps, sticky = S.held[rel] and S.held[rel].sticky or false }
        S.files[rel] = nil -- its safe version is not on the server: not shared until allowed
        if fresh then
          notify(("held back %s. :Codeshow allow %s to share it anyway."):format(held_text(rel, new_hits(rel, hits)), rel), vim.log.levels.WARN)
        end
      elseif not data then
        if actual ~= "missing" then
          mark_excluded(rel, actual)
        else
          S.files[rel] = nil
        end
      else
        if actual ~= sha and S.files[rel] then
          S.files[rel].sha, S.files[rel].size = actual, #data
        end
        if not S.known_blobs[actual] then
          parts[#parts + 1] = actual .. " " .. #data .. "\n"
          parts[#parts + 1] = data
          size = size + #data
          batch[actual] = rel
        end
      end
    end
    if #parts == 0 then
      return next_batch()
    end
    http.request({ method = "POST", url = url("/api/v1/blobs"), body = table.concat(parts) }, function(res)
      if res.status == 422 and type(res.body) == "table" and res.body.rejected then
        local rejected = {}
        for _, r in ipairs(res.body.rejected) do
          if r.sha256 then
            rejected[r.sha256] = true
            if batch[r.sha256] then
              mark_excluded(batch[r.sha256], "server: " .. tostring(r.reason))
            end
          end
        end
        for sha in pairs(batch) do
          if not rejected[sha] then
            S.known_blobs[sha] = true
          end
        end
        done_ok()
        return next_batch()
      end
      if not ok(res) then
        return cb(failed(res, "upload"))
      end
      for sha in pairs(batch) do
        S.known_blobs[sha] = true
      end
      done_ok()
      next_batch()
    end)
  end
  next_batch()
end

local function file_list()
  local list = {}
  for rel, f in pairs(S.files) do
    list[#list + 1] = { path = rel, sha256 = f.sha, size = f.size }
  end
  table.sort(list, function(a, b)
    return a.path < b.path
  end)
  return list
end

local function handle_manifest_result(res, sent_files, cb)
  if ok(res) then
    S.remote, S.remote_hash = sent_files, res.body.manifest
    S.excluded_dirty = false
    S.last_push = os.time()
    done_ok()
    return cb(true)
  end
  if res.status == 409 and type(res.body) == "table" then
    if res.body.missing then
      for _, sha in ipairs(res.body.missing) do
        S.known_blobs[sha] = nil
      end
      return cb(true)
    end
    if res.body.error == "session has ended" then
      if S.throwaway then
        M.expired()
        return cb(false)
      end
      server_ended("it was ended there")
      return cb(false)
    end
    -- base mismatch: send everything next time
    S.remote, S.remote_hash = nil, nil
    return cb(true)
  end
  if res.status == 422 and type(res.body) == "table" and res.body.rejected then
    for _, r in ipairs(res.body.rejected) do
      if r.path then
        mark_excluded(r.path, "server: " .. tostring(r.reason))
      end
    end
    return cb(true)
  end
  if res.status == 404 and not S.throwaway then
    if S.resumed then
      -- A share picked up after a restart: never replace its link silently.
      server_ended("it is no longer on the server")
      return cb(false)
    end
    -- The server forgot the session (data reset): start a new one.
    record_end("ended", { reason = "no longer on the server" })
    S.recorded_end = nil
    S.session, S.remote, S.remote_hash = nil, nil, nil
    notify("the server no longer knows this session; starting a new one", vim.log.levels.WARN)
    return cb(true)
  end
  return cb(failed(res, "manifest"))
end

local function step_full_manifest(cb)
  -- Ask which blobs the server lacks, upload them, then send the whole list.
  local hashes, by_sha = {}, {}
  for rel, f in pairs(S.files) do
    if not S.known_blobs[f.sha] and not by_sha[f.sha] then
      hashes[#hashes + 1] = f.sha
      by_sha[f.sha] = rel
    end
  end
  local function send()
    local list = file_list()
    local sent = {}
    for _, f in ipairs(list) do
      sent[f.path] = f.sha256
    end
    http.request({
      method = "PUT",
      url = url("/api/v1/sessions/" .. S.session .. "/manifest"),
      json = { files = http.arr(list), excluded = http.arr(excluded_paths()) },
    }, function(res)
      handle_manifest_result(res, sent, cb)
    end)
  end
  if #hashes == 0 then
    return send()
  end
  http.request({ method = "POST", url = url("/api/v1/blobs/missing"), json = { hashes = hashes } }, function(res)
    if not ok(res) then
      return cb(failed(res, "check blobs"))
    end
    local need = {}
    local missing = {}
    for _, sha in ipairs(res.body.missing or {}) do
      missing[sha] = true
      need[sha] = by_sha[sha]
    end
    for _, sha in ipairs(hashes) do
      if not missing[sha] then
        S.known_blobs[sha] = true
      end
    end
    upload_blobs(need, function(cont)
      if not cont then
        return cb(false)
      end
      send()
    end)
  end)
end

local function step_patch(cb)
  local set, del, need = {}, {}, {}
  for rel, f in pairs(S.files) do
    if S.remote[rel] ~= f.sha then
      if not S.known_blobs[f.sha] then
        need[f.sha] = rel
      end
    end
  end
  upload_blobs(need, function(cont)
    if not cont then
      return cb(false)
    end
    local sent = vim.deepcopy(S.remote)
    for rel, f in pairs(S.files) do
      if S.remote[rel] ~= f.sha then
        set[#set + 1] = { path = rel, sha256 = f.sha, size = f.size }
        sent[rel] = f.sha
      end
    end
    for rel in pairs(S.remote) do
      if not S.files[rel] then
        del[#del + 1] = rel
        sent[rel] = nil
      end
    end
    if #set == 0 and #del == 0 and not S.excluded_dirty then
      return cb(true)
    end
    local body = { base = S.remote_hash, set = http.arr(set), delete = http.arr(del) }
    if S.excluded_dirty then
      body.excluded = http.arr(excluded_paths())
    end
    http.request({ method = "PATCH", url = url("/api/v1/sessions/" .. S.session .. "/manifest"), json = body }, function(res)
      handle_manifest_result(res, sent, cb)
    end)
  end)
end

local function manifest_dirty()
  if S.remote == nil then
    return true
  end
  if S.excluded_dirty then
    return true
  end
  for rel, f in pairs(S.files) do
    if S.remote[rel] ~= f.sha then
      return true
    end
  end
  for rel in pairs(S.remote) do
    if not S.files[rel] then
      return true
    end
  end
  return false
end

local function step_cursor(cb)
  local enc = vim.json.encode(S.cursor or vim.NIL)
  local body = S.cursor or vim.empty_dict()
  if type(S.cursor) == "table" and S.cursor.private then
    body = { private = true } -- a file that isn't shared: no name, no position
  end
  http.request({ method = "PUT", url = url("/api/v1/sessions/" .. S.session .. "/cursor"), json = body }, function(res)
    if ok(res) then
      S.cursor_sent = enc
      done_ok()
      return cb(true)
    end
    if res.status == 409 then
      if S.throwaway then
        M.expired()
      else
        server_ended("it was ended there")
      end
      return cb(false)
    end
    if res.status == 404 and not S.throwaway then
      if S.resumed then
        server_ended("it is no longer on the server")
        return cb(false)
      end
      record_end("ended", { reason = "no longer on the server" })
      S.recorded_end = nil
      S.session, S.remote, S.remote_hash = nil, nil, nil
      return cb(true)
    end
    cb(failed(res, "cursor"))
  end)
end

-- A throwaway session is deleted, never frozen.
local function step_delete(cb)
  http.request({ method = "DELETE", url = url("/api/v1/sessions/" .. S.session) }, function(res)
    local gone = (S.anonymous and res.status == 401) or res.status == 404
    if not ok(res) and not gone then
      return cb(failed(res, "delete"))
    end
    S.want_end = false
    S.state = "ended"
    S.deleted = true
    S.last_push = os.time()
    stop_heartbeat()
    live_off()
    record_end("stop", { deleted = true })
    if S.anonymous or S.discord then
      http.clear_key() -- drop the token from memory too (Discord: read again from its file on start)
    end
    notify(gone and "session deleted (the server had already ended it)" or "session deleted")
    cb(false)
  end)
end

local function step_end(cb)
  if S.throwaway then
    return step_delete(cb)
  end
  http.request({ method = "POST", url = url("/api/v1/sessions/" .. S.session .. "/end"), json = vim.empty_dict() }, function(res)
    if not ok(res) then
      return cb(failed(res, "end"))
    end
    S.want_end = false
    S.state = "ended"
    S.frozen_link = res.body.link
    S.last_push = os.time()
    stop_heartbeat()
    live_off()
    if res.body.deleted then -- an older server's answer for a throwaway session
      record_end("stop", { deleted = true })
    else
      record_end("stop", { frozen_link = S.frozen_link })
    end
    notify("stream ended; frozen snapshot: " .. tostring(S.frozen_link))
    cb(false)
  end)
end

-- The pump: at most one request chain in flight; re-runs until nothing differs.
pump = function()
  if not S or S.busy or not S.scanned then
    return
  end
  if S.state == "unauthorized" or S.state == "error" or S.state == "expired" or S.state == "ended" or S.state == "stopped" then
    return
  end
  if S.retry_timer then
    return -- waiting out a backoff
  end
  if S.gate then
    return -- the streamer has not answered the go-live question yet: nothing is sent
  end
  if S.checking then
    return -- resuming: the server has not confirmed yet that the session is still live
  end
  -- Never send a file with a hit the streamer has not allowed (whatever path put it here).
  for rel, e in pairs(S.files) do
    if blocked(rel, e) then
      gate_files(S.files, nil, false)
      break
    end
  end
  -- Never name a file that is no longer shared (it may have just been excluded).
  if S.cursor and S.cursor.file and not S.files[S.cursor.file] then
    S.cursor = { private = true }
  end
  local step
  if not S.session then
    if S.want_end then
      S.want_end = false
      S.state = "stopped"
      return
    end
    step = step_session
  elseif S.want_end and (S.end_only or S.throwaway) then
    -- throwaway: deleting it, so pending changes need not be sent first
    step = step_end -- stopping after an error: freeze what the server already accepted
  elseif manifest_dirty() then
    step = S.remote == nil and step_full_manifest or step_patch
  elseif S.cursor ~= nil and vim.json.encode(S.cursor or vim.NIL) ~= S.cursor_sent then
    step = step_cursor
  elseif S.want_end then
    step = step_end
  else
    if S.state == "syncing" or S.state == "starting" then
      S.state = "connected"
    end
    return
  end
  S.busy = true
  local gen = S.generation
  step(function(continue)
    if not S or S.generation ~= gen then
      return
    end
    S.busy = false
    if continue then
      vim.schedule(pump)
    end
  end)
end

M.pump = pump

-- Public API -----------------------------------------------------------------------------------

---kind: { throwaway = bool, anonymous = bool, discord = bool, server = url, discord_user = name }
---(anonymous: key is nil; the server hands out a session-scoped token that only ever lives in
---memory. discord: key is the Discord sign-in token, kept in memory too; server is <relay>/discord).
function M.start(root, title, key, rules, kind)
  if S then
    M.discard()
  end
  S = new_state(root, title, rules, kind)
  S.key_hint = S.anonymous and "anonymous throwaway" or S.discord and "Discord sign-in" or config.key_hint(key)
  S.state = "scanning"
  if S.anonymous then
    http.clear_key()
  elseif S.discord then
    http.set_token(key) -- memory only: never written to a header file
  else
    http.set_key(key)
  end
  local gen = S.generation
  scan.scan(root, function(files, excluded)
    if not S or S.generation ~= gen then
      return
    end
    if not files then
      S.state = "error"
      S.last_error = excluded
      S.scanned = true
      notify("not sharing: " .. tostring(excluded), vim.log.levels.ERROR)
      return
    end
    S.files, S.excluded, S.private = apply_rules(files, excluded)
    S.scanned = true
    S.state = "syncing"
    S.scan_done = os.time()
    local list = blocked_list(S.files)
    if #list > 0 then
      M.ask_secrets(list, "start")
    end
    if M.on_scanned then
      pcall(M.on_scanned) -- the cursor was recorded before the file list existed: redo it
    end
    pump()
  end)
end

---Files in `list` look like they contain secrets. "ask" with a UI: the question (M.on_secrets,
---set by init.lua); meanwhile nothing is sent. Otherwise (no UI attached, "hold"): held back.
---what: "start" (before the first upload) or "share" (:Codeshow share while live).
function M.ask_secrets(list, what)
  local ui = M.has_ui and M.has_ui()
  if S.secret_mode == "ask" and ui and M.on_secrets then
    S.gate = true
    local gen = S.generation
    M.on_secrets(list, what, function(choice)
      if not S or S.generation ~= gen then
        return
      end
      S.gate = false
      if choice == 2 then
        allow_all(list)
      elseif choice == 1 then
        hold_all(list)
      else -- 3, or the window was closed: init.lua cancels (start) or undoes the share
        hold_all(list)
        if M.on_secrets_cancel then
          return M.on_secrets_cancel(what)
        end
      end
      if what == "share" then
        return M.rescan() -- picks up the files allowed (and checks everything again)
      end
      -- Anything that changed while the question was open is checked again (and announced).
      gate_files(S.files, nil, false)
      if M.on_scanned then
        pcall(M.on_scanned)
      end
      pump()
    end)
    return
  end
  hold_all(list)
  notify(("held back %d file%s that look%s like %s secrets (not uploaded): %s. "
    .. ":Codeshow allow <file> shares one anyway."):format(#list, #list == 1 and "" or "s", #list == 1 and "s" or "",
    #list == 1 and "it contains" or "they contain", list_text(list, 10)), vim.log.levels.WARN)
end

---Rescan the whole project (files changed outside Neovim, deletions).
---opts.ask: new holds are asked about (:Codeshow share) instead of only announced.
function M.rescan(cb, opts)
  if not S or not S.scanned then
    return
  end
  if S.rescanning then
    -- One already running read the files with the old rules (a :Codeshow share right after
    -- another): run once more when it ends, so the new rules apply and cb is called.
    local again = S.rescan_again or { cbs = {} }
    again.cbs[#again.cbs + 1] = cb
    again.ask = again.ask or (opts and opts.ask)
    S.rescan_again = again
    return
  end
  S.rescanning = true
  local gen = S.generation
  local function next_rescan()
    local again = S and S.rescan_again
    if again then
      S.rescan_again = nil
      M.rescan(function()
        for _, f in ipairs(again.cbs) do
          f()
        end
      end, { ask = again.ask })
    end
  end
  scan.scan(S.root, function(files, excluded)
    if not S or S.generation ~= gen then
      return
    end
    S.rescanning = false
    if not files then
      notify("rescan failed: " .. tostring(excluded), vim.log.levels.WARN)
      return next_rescan()
    end
    files, excluded, S.private = apply_rules(files, excluded)
    local fresh
    if not S.gate then
      fresh = gate_files(files, S.files, true, opts and opts.ask)
    end
    S.files, S.excluded = files, excluded
    S.excluded_dirty = S.excluded_dirty or #excluded ~= #(S.last_excluded or {})
    S.last_excluded = excluded
    if fresh and #fresh > 0 and opts and opts.ask then
      -- :Codeshow share brought in files that look like they contain secrets: ask (they are
      -- held meanwhile, and stay held without a UI).
      for _, f in ipairs(fresh) do
        S.held[f.rel] = nil
      end
      M.ask_secrets(fresh, "share")
    end
    if M.on_files_changed then
      -- Live typing: a buffer that is no longer shared (unshared, excluded, held back) leaves
      -- codeshow agent now, not on its next keystroke (the agent resends what it has whole on
      -- every reconnect).
      pcall(M.on_files_changed)
    end
    pump()
    if cb then
      cb()
    end
    next_rescan()
  end)
end

---A buffer was written: re-read that one file.
function M.file_written(abs)
  if not S or S.state == "ended" or S.state == "stopped" then
    return
  end
  abs = vim.fs.normalize(abs)
  local prefix = S.root .. "/"
  if abs:sub(1, #prefix) ~= prefix then
    return
  end
  local rel = abs:sub(#prefix + 1)
  if not config.allowed(S.rules, rel) then
    return -- not chosen for sharing: stays on this computer
  end
  local function apply()
    local entry, why = scan.read(S.root, rel)
    if entry then
      if S.gate then
        S.files[rel] = entry -- checked when the go-live question is answered
      else
        local one = { [rel] = entry }
        gate_files(one, S.files, false)
        S.files[rel] = one[rel]
      end
      if M.on_saved then
        -- Live typing: the saved text replaces the unsaved one (or, held back, stops streaming).
        local f = S.files[rel]
        pcall(M.on_saved, rel, (f and f.sha == entry.sha and not S.held[rel]) and entry.sha or nil)
      end
    else
      if S.files[rel] then
        S.files[rel] = nil
      end
      if M.on_saved then
        pcall(M.on_saved, rel, nil) -- no longer shared: its unsaved text stops streaming too
      end
      if why and why ~= "missing" then
        local known = false
        for _, e in ipairs(S.excluded) do
          if e[1] == rel then
            known = true
          end
        end
        if not known then
          S.excluded[#S.excluded + 1] = { rel, why }
          S.excluded_dirty = true
        end
      end
    end
    pump()
  end
  if S.files[rel] then
    apply()
  else
    -- New file: share it only if git does not ignore it.
    local gen = S.generation
    scan.git_ignored(S.root, rel, function(ignored)
      if not S or S.generation ~= gen then
        return
      end
      if not ignored then
        apply()
      end
    end)
  end
end

---Record the cursor. c = nil: the streamer is in a file that isn't shared (viewers are told
---"private file" and nothing else).
function M.set_cursor(c)
  if not S or S.state == "ended" or S.state == "stopped" then
    return
  end
  if not c or not S.files[c.file] then
    c = { private = true }
  end
  S.cursor = c
  pump()
end

---Replace the project's choices (after :Codeshow share/unshare) and rescan.
function M.set_rules(rules, cb, opts)
  if not S then
    return
  end
  S.rules = rules
  M.rescan(cb, opts)
end

---:Codeshow allow: share rel anyway, with what it has now, for this session. Returns the
---hits allowed (or nil, reason).
function M.allow(rel)
  if not S then
    return nil, "not running"
  end
  local entry, why = scan.read(S.root, rel)
  if not entry then
    return nil, why
  end
  if not S.held[rel] and not S.files[rel] then
    -- Only a held-back (or shared) file: allow never shares an ignored or unchosen file.
    return nil, "it is not held back (:Codeshow status lists what is)"
  end
  if not entry.fps then
    S.held[rel] = nil
  else
    allow_all({ { rel = rel, fps = entry.fps } })
  end
  local was = S.files[rel]
  S.files[rel] = entry
  if not was or was.sha ~= entry.sha then
    pump()
  end
  return entry.hits or {}
end

---Held-back files: { {rel, hits, kept}, ... } sorted by path.
function M.held_list()
  local out = {}
  for rel, h in pairs(S and S.held or {}) do
    out[#out + 1] = { rel = rel, hits = h.hits or {}, kept = h.kept ~= nil, sticky = h.sticky }
  end
  table.sort(out, function(a, b)
    return a.rel < b.rel
  end)
  return out
end

---Is rel shared right now?
function M.is_shared(rel)
  return S ~= nil and rel ~= nil and S.files[rel] ~= nil
end

function M.relpath(abs)
  if not S or abs == "" then
    return nil
  end
  abs = vim.fs.normalize(abs)
  local prefix = S.root .. "/"
  if abs:sub(1, #prefix) == prefix then
    return abs:sub(#prefix + 1)
  end
end

---The server ended this throwaway session. Stop sending; tell the streamer; M.on_expired (set by
---init.lua) offers to start a new one. Nothing is started without asking.
function M.expired()
  if not S or S.state == "expired" then
    return
  end
  S.state = "expired"
  S.want_end = false
  S.last_error = "the throwaway session ended on the server"
  stop_heartbeat()
  live_off()
  record_end("ended", { deleted = true, reason = "ended on the server" })
  if S.anonymous then
    http.clear_key()
  end
  notify("this throwaway session has ended on the server (idle too long, its maximum length reached, "
    .. "or ended by the operator). Viewers' links no longer work; nothing more is sent.", vim.log.levels.WARN)
  if M.on_expired then
    local root, anonymous = S.root, S.anonymous
    vim.schedule(function()
      pcall(M.on_expired, root, anonymous)
    end)
  end
end

---Is a throwaway session live on the server (something to delete)?
local function throwaway_live()
  return S ~= nil and S.throwaway and S.session ~= nil
    and S.state ~= "ended" and S.state ~= "stopped" and S.state ~= "expired"
end

---Delete the current throwaway session now (restart), forget it locally, then cb().
function M.delete_previous(cb)
  if not throwaway_live() then
    return cb()
  end
  local req = { method = "DELETE", url = url("/api/v1/sessions/" .. S.session), timeout = 5 }
  record_end("stop", { deleted = true })
  S.generation = -1 -- stop the pump; in-flight answers are ignored
  -- http builds the curl call (with the current credential) before returning, so the credential
  -- can be dropped right after.
  http.request(req, function()
    cb()
  end)
  M.discard()
end

---VimLeavePre, best effort, a few seconds at most. A keyed share stays live (until :Codeshow
---stop, D171): the last changes get a moment to go out, then the server is told this editor is
---closed (viewers see it at once). An anonymous or Discord session cannot outlive Neovim (its
---token only lives in memory): it is deleted, as before.
function M.leave()
  if not S or not S.session or S.state == "ended" or S.state == "stopped" or S.state == "expired" then
    return false
  end
  stop_heartbeat()
  if not persistent() then
    if not throwaway_live() then
      return false
    end
    local res = http.request_sync({ method = "DELETE", url = url("/api/v1/sessions/" .. S.session), timeout = 3 }, 3500)
    local okd = res.status >= 200 and res.status < 300
    if okd or res.status == 404 or (S.anonymous and res.status == 401) then
      record_end("stop", { deleted = true }, true)
    end
    return okd
  end
  if S.state ~= "unauthorized" and S.state ~= "error" then
    -- Unsent changes (a :w just before :q): up to 1.5 s to send them.
    vim.wait(1500, function()
      return not S or (not S.busy and M.pending() == 0) or S.state == "offline" or S.retry_timer ~= nil
    end, 20)
  end
  if S and S.want_end and S.session then
    -- :Codeshow stop just before quitting: the stop wins over "stays live when you quit".
    -- Let an /end already in flight finish, else send it now (up to ~3 s in all).
    vim.wait(1500, function()
      return not S or S.state == "ended" or (not S.busy and S.retry_timer == nil)
    end, 20)
    if S and S.state ~= "ended" then
      local res = http.request_sync({ method = "POST", url = url("/api/v1/sessions/" .. S.session .. "/end"),
        json = vim.empty_dict(), timeout = 3 }, 3500)
      if (res.status >= 200 and res.status < 300) or res.status == 409 then
        S.want_end = false
        S.state = "ended"
        local link = type(res.body) == "table" and res.body.link or nil
        record_end("stop", link and { frozen_link = link } or {}, true)
        return true
      end
    end
    if S and S.state == "ended" then
      return true
    end
  end
  if S and S.session and not S.no_presence then
    local res = http.request_sync({ method = "POST", url = url("/api/v1/sessions/" .. S.session .. "/editor"),
      json = { id = M.EDITOR_ID, open = false }, timeout = 2 }, 2200)
    return res.status >= 200 and res.status < 300
  end
  return false
end

-- Heartbeat ------------------------------------------------------------------------------------------

local function heartbeat_answer(res, gen)
  if not S or S.generation ~= gen then
    return
  end
  if res.status == 404 and type(res.body) == "table" and res.body.error == "no such API endpoint" then
    S.no_presence = true -- an older server: no presence, nothing else changes
    stop_heartbeat()
    return
  end
  if res.status == 409 then
    if S.throwaway then
      return M.expired()
    end
    return server_ended("it was ended there")
  end
  if res.status == 404 then
    if S.throwaway then
      return M.expired()
    end
    return server_ended("it is no longer on the server")
  end
end

---Send one heartbeat now (cb(res) optional).
function M.heartbeat(cb)
  if not S or not S.session or S.no_presence then
    return cb and cb({ status = 0 })
  end
  local gen = S.generation
  http.request({ method = "POST", url = url("/api/v1/sessions/" .. S.session .. "/editor"),
    json = { id = M.EDITOR_ID, open = true }, timeout = 10 }, function(res)
    heartbeat_answer(res, gen)
    if cb then
      cb(res)
    end
  end)
end

function M.start_heartbeat()
  if not S or S.no_presence then
    return
  end
  stop_heartbeat()
  local gen = S.generation
  M.heartbeat()
  S.hb_timer = vim.uv.new_timer()
  S.hb_timer:start(M.HEARTBEAT_MS, M.HEARTBEAT_MS, vim.schedule_wrap(function()
    if not S or S.generation ~= gen then
      return
    end
    local st = S.state
    if st == "ended" or st == "stopped" or st == "expired" or st == "unauthorized" then
      return stop_heartbeat()
    end
    M.heartbeat()
  end))
end

-- Resume (D172) ----------------------------------------------------------------------------------------

---Pick up a share that outlived an earlier Neovim (active.json): same session, same link. The
---server is asked first whether it is still live; meanwhile the project is rescanned (edits made
---while Neovim was closed are sent too). Files with a token are held back without a question
---(the streamer already chose to share; :Codeshow allow shares one). cb(ok, why).
function M.resume(root, title, key, rules, share, cb)
  if S then
    M.discard()
  end
  S = new_state(root, title, rules, { throwaway = share.throwaway == true, server = share.server })
  S.session, S.link, S.resumed, S.checking = share.session, share.link, true, true
  S.key_hint = config.key_hint(key)
  S.started_at = history.parse_time(share.started) or os.time()
  S.state = "scanning"
  http.set_key(key)
  local gen = S.generation
  local function check()
    M.heartbeat(function(res)
      if not S or S.generation ~= gen then
        return
      end
      if S.state == "ended" or S.state == "expired" then
        return cb(false, S.last_error)
      end
      if res.status == 401 or res.status == 403 then
        S.checking = false
        failed(res, "resume")
        return cb(false, S.last_error)
      end
      S.checking = false
      if res.status == 0 or res.status >= 500 or res.status == 429 then
        -- Offline: resume anyway; the pump retries and the server answers later.
        S.failures = S.failures + 1
      end
      M.start_heartbeat()
      if M.on_session then
        pcall(M.on_session)
      end
      cb(true)
      pump()
    end)
  end
  scan.scan(root, function(files, excluded)
    if not S or S.generation ~= gen then
      return
    end
    if not files then
      S.state = "error"
      S.last_error = excluded
      S.scanned = true
      notify("not sharing: " .. tostring(excluded), vim.log.levels.ERROR)
      return
    end
    S.files, S.excluded, S.private = apply_rules(files, excluded)
    S.scanned = true
    if S.state == "scanning" then
      S.state = "syncing"
    end
    S.scan_done = os.time()
    local list = blocked_list(S.files)
    if #list > 0 then
      hold_all(list)
      notify(("held back %d file%s that look%s like %s secrets (not uploaded): %s. "
        .. ":Codeshow allow <file> shares one anyway."):format(#list, #list == 1 and "" or "s", #list == 1 and "s" or "",
        #list == 1 and "it contains" or "they contain", list_text(list, 10)), vim.log.levels.WARN)
    end
    if M.on_scanned then
      pcall(M.on_scanned)
    end
    pump()
  end)
  check()
end

---End a share this Neovim is not running (another project, or one not resumed): POST end (a
---throwaway one: DELETE) with the key. cb(ok, message).
function M.stop_remote(share, key, cb)
  local throwaway = share.throwaway == true
  local req = throwaway and { method = "DELETE", url = share.server .. "/api/v1/sessions/" .. share.session }
    or { method = "POST", url = share.server .. "/api/v1/sessions/" .. share.session .. "/end", json = vim.empty_dict() }
  local running = S
  if not running then
    http.set_key(key)
  end
  local function base_event(ev, extra)
    local e = { event = ev, server = share.server, project = vim.fs.basename(share.root), root = share.root,
      session = share.session, throwaway = throwaway or nil }
    for k, v in pairs(extra or {}) do
      e[k] = v
    end
    return e
  end
  http.request(req, function(res)
    if not S then
      http.clear_key()
    end
    local body = type(res.body) == "table" and res.body or {}
    if res.status >= 200 and res.status < 300 then
      history.remove_active(share.session)
      if throwaway or body.deleted then
        history.append(base_event("stop", { deleted = true }))
        return cb(true, "deleted the throwaway share of " .. vim.fs.basename(share.root))
      end
      history.append(base_event("stop", { frozen_link = body.link }))
      return cb(true, "stream ended; frozen snapshot: " .. tostring(body.link))
    end
    if res.status == 404 or res.status == 409 then
      history.remove_active(share.session)
      history.append(base_event("ended", { reason = "already ended on the server", deleted = throwaway or nil }))
      return cb(true, "that share had already ended on the server")
    end
    cb(false, res.status == 0 and ("server unreachable: " .. tostring(res.err))
      or ("HTTP " .. res.status .. " " .. tostring(body.error or "")))
  end)
end

---Request the end of the session (freeze; throwaway: delete). Retries until it succeeds.
function M.stop()
  if not S then
    return false
  end
  if S.state == "expired" then
    -- The server already deleted it: nothing to send.
    S.state, S.deleted = "ended", true
    return "expired"
  end
  if S.state == "unauthorized" or S.state == "error" then
    -- The changes the server refused (quota, rejected file) would be refused again: end with
    -- the last state it accepted instead of retrying them forever.
    S.end_only = S.state == "error" and S.session ~= nil
    S.state = "syncing"
  end
  S.want_end = true
  if S.retry_timer then
    -- try now instead of waiting out the backoff
    pcall(function()
      S.retry_timer:stop()
      S.retry_timer:close()
    end)
    S.retry_timer = nil
  end
  pump()
  return true
end

---Forget the session locally (no network).
function M.discard()
  if S then
    stop_heartbeat()
    live_off()
    S.generation = -1
    if S.retry_timer then
      pcall(function()
        S.retry_timer:stop()
        S.retry_timer:close()
      end)
    end
  end
  S = nil
  http.clear_key()
end

function M.retry_now()
  if S and S.retry_timer then
    pcall(function()
      S.retry_timer:stop()
      S.retry_timer:close()
    end)
    S.retry_timer = nil
  end
  if S and S.state == "offline" then
    S.failures = 0
  end
  pump()
end

M.count_keys = count_keys

return M
