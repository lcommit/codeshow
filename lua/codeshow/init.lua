-- codeshow.nvim: let stream viewers browse the code you are streaming, read-only, in a light web viewer.
-- for the Web, following what you have open. See :help codeshow.
local config = require("codeshow.config")
local sync = require("codeshow.sync")

local M = {}

local group = vim.api.nvim_create_augroup("codeshow", { clear = true })
local cursor_timer
local rescan_timer
local hinted = {} -- buffers already told "not shared" this session

local function notify(msg, level)
  vim.notify("codeshow: " .. msg, level or vim.log.levels.INFO)
end

function M.setup(opts)
  config.setup(opts)
  return M
end

local function cursor_now()
  local S = sync.state()
  if not S then
    return
  end
  local buf = vim.api.nvim_get_current_buf()
  if vim.bo[buf].buftype ~= "" or vim.api.nvim_buf_get_name(buf) == "" then
    return -- help, terminal, quickfix, plugin windows, scratch: keep the last shared position
  end
  local rel = sync.relpath(vim.api.nvim_buf_get_name(buf))
  if not rel or not sync.is_shared(rel) then
    sync.set_cursor(nil) -- viewers see "private file"; not even its name leaves this computer
    return
  end
  local pos = vim.api.nvim_win_get_cursor(0)
  sync.set_cursor({
    file = rel,
    line = pos[1],
    col = pos[2] + 1,
    top = vim.fn.line("w0"),
    bottom = vim.fn.line("w$"),
  })
end

sync.on_scanned = function()
  cursor_now()
end

local function cursor_debounced()
  if not sync.state() then
    return
  end
  if not cursor_timer then
    cursor_timer = vim.uv.new_timer()
  end
  cursor_timer:stop()
  cursor_timer:start(config.options.cursor_debounce, 0, vim.schedule_wrap(cursor_now))
end

---Why the file in buf is not shared, or nil if it is (or will be once saved).
function M.private_reason(buf)
  local S = sync.state()
  if not S then
    return nil
  end
  local name = vim.api.nvim_buf_get_name(buf)
  if name == "" or vim.bo[buf].buftype ~= "" then
    return nil
  end
  local rel = sync.relpath(name)
  if not rel then
    return "outside the shared project"
  end
  local held = S.held and S.held[rel]
  if held then
    return "held back: " .. sync.held_text(rel, held.hits or {}) .. " — :Codeshow allow to share it"
  end
  if sync.is_shared(rel) then
    return nil
  end
  for _, e in ipairs(S.excluded or {}) do
    if e[1] == rel then
      return "never shared: " .. e[2]
    end
  end
  if config.allowed(S.rules, rel) and not vim.uv.fs_stat(vim.fs.normalize(name)) then
    return nil -- a new file: shared when saved (unless git ignores it)
  end
  return "not shared — :Codeshow share to share it"
end

local function hint(buf)
  if not config.options.private_hint or hinted[buf] then
    return
  end
  local why = M.private_reason(buf)
  if not why then
    return
  end
  hinted[buf] = true
  local msg = "codeshow: " .. why
  local room = math.max(20, (vim.v.echospace or 60) - 1)
  if vim.fn.strdisplaywidth(msg) > room then
    msg = vim.fn.strcharpart(msg, 0, room - 1) .. "…"
  end
  vim.api.nvim_echo({ { msg, "WarningMsg" } }, false, {}) -- one line, not in :messages, never blocks
end

local function attach()
  vim.api.nvim_clear_autocmds({ group = group })
  hinted = {}
  vim.api.nvim_create_autocmd("BufEnter", {
    group = group,
    callback = function(ev)
      vim.defer_fn(function()
        if vim.api.nvim_buf_is_valid(ev.buf) and ev.buf == vim.api.nvim_get_current_buf() then
          hint(ev.buf)
        end
      end, 300) -- after the scan and the cursor update settle
    end,
  })
  vim.api.nvim_create_autocmd("BufWritePost", {
    group = group,
    callback = function(ev)
      sync.file_written(vim.api.nvim_buf_get_name(ev.buf))
      cursor_debounced()
    end,
  })
  vim.api.nvim_create_autocmd({ "BufEnter", "CursorMoved", "CursorMovedI", "WinScrolled", "CursorHold" }, {
    group = group,
    callback = cursor_debounced,
  })
  vim.api.nvim_create_autocmd("FocusGained", {
    group = group,
    callback = function()
      sync.rescan()
    end,
  })
  vim.api.nvim_create_autocmd("VimLeavePre", {
    group = group,
    callback = function()
      pcall(sync.leave) -- a throwaway session is deleted (best effort, a few seconds at most)
      require("codeshow.http").clear_key()
    end,
  })
  if rescan_timer then
    rescan_timer:stop()
  end
  local every = config.options.rescan_interval
  if every and every > 0 then
    rescan_timer = rescan_timer or vim.uv.new_timer()
    rescan_timer:start(every, every, vim.schedule_wrap(function()
      sync.rescan()
    end))
  end
end

local function detach()
  vim.api.nvim_clear_autocmds({ group = group })
  if rescan_timer then
    rescan_timer:stop()
  end
  if cursor_timer then
    cursor_timer:stop()
  end
end

---Reason a folder must not be shared as a whole, or nil: the home folder, a folder above it,
---or a filesystem root would sweep in dotfiles (shell history, tokens, the codeshow key).
function M.unsafe_root(dir)
  local function norm(p)
    local r = p and vim.uv.fs_realpath(p)
    r = vim.fs.normalize(r or p or ""):gsub("/$", "")
    if vim.fn.has("win32") == 1 or vim.fn.has("mac") == 1 then
      r = r:lower()
    end
    return r
  end
  local d, home = norm(dir), norm(vim.uv.os_homedir())
  if d == "" or d:match("^%a:$") or vim.fs.dirname(d) == d then
    return "refusing to share a filesystem root; :Codeshow start <project folder>"
  end
  if home ~= "" and (d == home or home:sub(1, #d + 1) == d .. "/") then
    return "refusing to share your home folder (" .. dir .. "); open a project, or :Codeshow start <project folder>"
  end
  return nil
end

local function offer_setup(why, sub)
  if not config.binary() then
    return notify(why .. ": install the codeshow program and run `codeshow setup`, or pass server = … to setup()", vim.log.levels.ERROR)
  end
  vim.ui.select({ "Open codeshow " .. sub .. " now", "Not now" }, { prompt = "codeshow: " .. why }, function(_, idx)
    if idx == 1 then
      M.open_setup(sub)
    end
  end)
end

---Fetch the server's /site.json (no key). cb(table or nil).
function M._site(server, cb)
  require("codeshow.http").request({ method = "GET", url = server .. "/site.json", auth = false, timeout = 5 }, function(res)
    cb(res.status == 200 and type(res.body) == "table" and res.body or nil)
  end)
end

local function launch(dir, how, key, kind, here)
  local scan = require("codeshow.scan")
  if not dir or dir == "" then
    dir = here
    local proj = config.project_for(dir)
    dir = proj and proj.root or scan.find_root(dir)
  else
    dir = vim.fs.normalize(vim.fn.fnamemodify(dir, ":p")):gsub("/$", "")
  end
  if vim.fn.isdirectory(dir) ~= 1 then
    return notify(dir .. " is not a folder", vim.log.levels.ERROR)
  end
  -- Resolve symlinks so buffer names (which Neovim resolves) match the project folder.
  local realdir = vim.uv.fs_realpath(dir)
  dir = realdir and vim.fs.normalize(realdir) or dir
  local refuse = M.unsafe_root(dir)
  if refuse then
    return notify(refuse, vim.log.levels.ERROR)
  end
  kind = kind or {}
  if not kind.anonymous and not kind.discord then
    -- keep_snapshot = false (setup(), the project's or the global setting): always throwaway.
    kind.throwaway = how.throwaway == true or not config.keep_snapshot(dir)
  end
  local function go()
    if package.loaded["codeshow.prompt"] and package.loaded["codeshow.prompt"].is_open() then
      package.loaded["codeshow.prompt"].cancel() -- a question from the previous start: it no longer applies
    end
    local title = config.options.title or vim.fs.basename(dir)
    -- The configured choices follow this folder even when it is not a project root itself.
    local rules = config.rules_for(dir)
    sync.start(dir, title, key, rules, kind)
    attach()
    if not how.auto then
      M._auto_manual()
    end
    local what = kind.anonymous and " (anonymous throwaway session: deleted when you stop)"
      or kind.discord and " (Discord · throwaway: deleted when you stop)"
      or kind.throwaway and " (throwaway session: deleted when you stop)" or ""
    notify(("sharing %s → %s%s"):format(dir, kind.discord and "Discord via " .. kind.relay or config.server(), what))
    vim.defer_fn(cursor_now, 50)
  end
  local S = sync.state()
  if S and S.state ~= "ended" and S.state ~= "stopped" and S.state ~= "expired" then
    if S.throwaway then
      notify("restarting (the previous throwaway session is deleted)", vim.log.levels.WARN)
      return sync.delete_previous(go)
    end
    notify("restarting (the previous session stays live on the server until it ends or idles out)", vim.log.levels.WARN)
  end
  go()
end

---how: { throwaway = true } (:Codeshow start --throwaway), { auto = true } (auto-start).
function M.start(dir, how)
  how = how or {}
  if vim.fn.has("nvim-0.10") ~= 1 then
    return notify("needs Neovim 0.10 or newer", vim.log.levels.ERROR)
  end
  config.load_file(true) -- pick up changes made by `codeshow setup` / `codeshow share`
  local server = config.server()
  if not server then
    return offer_setup("not set up yet (no server)", "setup")
  end
  if not server:match("^https?://") then
    return notify("server must start with https:// (or http:// for localhost)", vim.log.levels.ERROR)
  end
  local key, _, warn = config.resolve_key()
  if warn then
    notify(warn, vim.log.levels.WARN)
  end
  local curl_ok = vim.fn.executable(config.options.curl) == 1
  -- Where we are now (an answer from the server may come later).
  local name = vim.api.nvim_buf_get_name(0)
  local here = (name ~= "" and vim.bo.buftype == "") and vim.fs.dirname(name) or vim.fn.getcwd()
  if not key then
    local function no_key()
      offer_setup("no key yet (" .. config.key_file() .. ")", "login")
    end
    if not curl_ok then
      return no_key()
    end
    -- A server may allow throwaway sessions without a key: ask (once per start).
    return M._site(server, function(site)
      if not (site and site.throwaway == "anonymous") then
        return no_key()
      end
      local http = require("codeshow.http")
      if not http.memory_method() then
        notify("anonymous throwaway sessions need curl 8.3 or newer (so the session token never touches the disk)", vim.log.levels.ERROR)
        return no_key()
      end
      if how.throwaway then
        return launch(dir, how, nil, { anonymous = true, throwaway = true }, here)
      end
      vim.ui.select({ "Yes", "No" }, { prompt = "codeshow: Start a throwaway session (deleted when you stop)?" }, function(_, idx)
        vim.schedule(function()
          if idx == 1 then
            launch(dir, how, nil, { anonymous = true, throwaway = true }, here)
          else
            no_key()
          end
        end)
      end)
    end)
  end
  if not curl_ok then
    return notify("curl not found", vim.log.levels.ERROR)
  end
  launch(dir, how, key, nil, here)
end

-- The server ended a throwaway session (idle, max length, operator): offer a new one, never
-- start one without asking.
sync.on_expired = function(root)
  detach()
  vim.ui.select({ "Start a new throwaway session", "Not now" },
    { prompt = "codeshow: the throwaway session has ended on the server. Start a new one?" }, function(_, idx)
      if idx == 1 then
        vim.schedule(function()
          M.start(root, { throwaway = true })
        end)
      end
    end)
end

-- The secret check (D150-D154) -------------------------------------------------------------------

local prompt = require("codeshow.prompt")
local last_share -- { path } of the :Codeshow share being asked about

sync.has_ui = function()
  return prompt.has_ui()
end

sync.on_secrets = function(list, what, cb)
  prompt.open(list, what, function(choice)
    if what == "share" and choice == 1 then
      notify(("held back for this session (not shared): %s"):format(sync.list_text(list, 10)), vim.log.levels.WARN)
    elseif what == "share" and choice == 2 then
      notify(("sharing anyway, for this session: %s"):format(sync.list_text(list, 10)), vim.log.levels.WARN)
    end
    cb(choice)
  end)
end

sync.on_secrets_cancel = function(what)
  if what == "share" then
    local p = last_share
    last_share = nil
    notify("cancelled: not sharing " .. (p and vim.fn.fnamemodify(p, ":~:.") or "it"), vim.log.levels.WARN)
    if p then
      M.share(p, false, { quiet = true })
    end
    return
  end
  detach()
  sync.discard()
  notify("not live: cancelled, nothing was sent. To keep a file out for good: :Codeshow unshare <file> or .gitignore it "
    .. "(`codeshow check` lists what looks like a secret).", vim.log.levels.WARN)
end

---:Codeshow allow [file]: share a held-back file anyway (this session only).
function M.allow(path)
  local S = sync.state()
  if not S or S.state == "ended" or S.state == "stopped" then
    return notify("not running", vim.log.levels.ERROR)
  end
  if not path or path == "" then
    local held = sync.held_list()
    path = vim.api.nvim_buf_get_name(0)
    if (path == "" or vim.bo.buftype ~= "") and #held == 1 then
      path = S.root .. "/" .. held[1].rel
    end
  end
  local rel
  if S.held[path] then
    rel = path -- as listed by :Codeshow status and completion (relative to the shared folder)
  elseif not path:match("^/") and not path:match("^%a:[/\\]") and not path:match("^~") and vim.uv.fs_stat(S.root .. "/" .. path)
    and not vim.uv.fs_stat(path) then
    rel = sync.relpath(S.root .. "/" .. path)
  else
    local abs = vim.fs.normalize(vim.fn.fnamemodify(path, ":p")):gsub("/$", "")
    rel = sync.relpath(vim.fs.normalize(vim.uv.fs_realpath(abs) or abs)) or sync.relpath(abs)
  end
  if not rel then
    return notify("not shared: it is outside the shared project " .. S.root, vim.log.levels.ERROR)
  end
  local hits, why = sync.allow(rel)
  if not hits then
    return notify(("cannot allow %s: %s"):format(rel, tostring(why)), vim.log.levels.ERROR)
  end
  hinted = {}
  vim.defer_fn(cursor_now, 10)
  if #hits == 0 then
    return notify(("sharing %s (nothing in it looks like a secret now)"):format(rel))
  end
  notify(("sharing %s anyway, for this session: %s"):format(rel, sync.held_text(rel, hits):gsub("^[^:]*: ", "")), vim.log.levels.WARN)
end

function M.stop(how)
  if prompt.is_open() then
    prompt.cancel()
    local st = sync.state()
    if not (st and st.session) then
      return -- the go-live question: nothing was sent yet; cancelling it is stopping
    end
    -- the :Codeshow share question while live: cancel it (that file stays out) and stop too
  end
  if not (how and how.auto) then
    M._auto_manual_stop()
  end
  local r = sync.stop()
  if not r then
    return notify("not running")
  end
  detach()
  if r == "expired" then
    return notify("the throwaway session had already ended on the server; nothing to delete")
  end
  local S = sync.state()
  if S and S.state ~= "ended" then
    notify(S.throwaway and "deleting the throwaway session…" or "ending the session (freezing the snapshot)…")
  end
end

local function ago(t)
  if not t then
    return "never"
  end
  local d = os.time() - t
  if d < 60 then
    return d .. "s ago"
  elseif d < 3600 then
    return math.floor(d / 60) .. "m ago"
  end
  return math.floor(d / 3600) .. "h ago"
end

---Status as a table (used by :Codeshow status, statuslines and tests).
function M.status()
  local S = sync.state()
  if not S then
    return { state = "off" }
  end
  return {
    state = S.state,
    server = S.server,
    root = S.root,
    title = S.title,
    session = S.session,
    link = S.frozen_link or S.link,
    live_link = S.link,
    frozen_link = S.frozen_link,
    key = S.key_hint, -- a prefix only; "anonymous throwaway" without a key (the token is never shown)
    throwaway = S.throwaway == true,
    anonymous = S.anonymous == true,
    discord = S.discord == true,
    discord_user = S.discord_user,
    deleted = S.deleted == true,
    idle_timeout = S.idle_timeout,
    max_duration = S.max_duration,
    files = sync.count_keys(S.files),
    excluded = #S.excluded,
    held = #sync.held_list(),
    secret_check = S.secret_mode,
    asking = S.gate == true,
    private = S.private or 0,
    queued = sync.pending(),
    in_flight = require("codeshow.http").in_flight(),
    last_push = S.last_push,
    last_error = S.last_error,
    failures = S.failures,
  }
end

---Statusline component: "● live", "◌ queued 3" (or "◌ offline"), "○ off", "✗ <problem>";
---throwaway sessions add " (throwaway)"; "✗ throwaway ended" when the server ended one.
---Example: vim.o.statusline = "%f %= %{v:lua.require'codeshow'.statusline()}"
function M.statusline()
  local st = M.status()
  if st.state == "off" or st.state == "ended" or st.state == "stopped" then
    return "○ off"
  end
  if st.state == "expired" then
    return "✗ throwaway ended"
  end
  local tag = st.discord and " (discord · throwaway)" or st.throwaway and " (throwaway)" or ""
  if st.state == "unauthorized" or st.state == "error" then
    return "✗ " .. (st.state == "unauthorized" and (st.anonymous and "refused" or "key rejected") or "error") .. tag
  end
  if st.asking then
    return "◌ asking" .. tag
  end
  if st.held and st.held > 0 then
    tag = tag .. (" ⚠ held %d"):format(st.held)
  end
  if st.queued > 0 then
    return ("◌ queued %d"):format(st.queued) .. tag
  end
  if st.state == "offline" or st.state == "throttled" then
    return "◌ " .. st.state .. tag
  end
  if st.state == "connected" then
    return "● live" .. tag
  end
  return "◌ " .. st.state .. tag -- starting, scanning, syncing
end

local function dur(secs)
  if not secs or secs <= 0 then
    return nil
  end
  if secs % 3600 == 0 then
    return (secs / 3600) .. " h"
  elseif secs >= 60 then
    return math.floor(secs / 60) .. " min"
  end
  return secs .. " s"
end

function M.print_status()
  local st = M.status()
  if st.state == "off" then
    return notify("off (:Codeshow start)")
  end
  local S = sync.state()
  local kind = st.discord and "discord · throwaway" or st.anonymous and "anonymous throwaway" or st.throwaway and "throwaway" or nil
  local lines = {
    ("codeshow: %s%s%s"):format(st.state, kind and (" (" .. kind .. ")") or "", st.queued > 0 and (", queued " .. st.queued) or ""),
    "  folder:    " .. st.root,
    "  server:    " .. st.server .. "   " .. (st.discord and ("signed in with Discord as " .. (st.discord_user or "?"))
      or ("key: " .. (st.anonymous and "none (anonymous throwaway session)" or st.key))),
    "  link:      " .. (st.discord and "none: viewers watch in the codeshow Activity of your Discord voice channel"
      or st.link or "(not connected yet)"),
    ("  files:     %d shared, %d excluded%s"):format(st.files, st.excluded,
      st.private > 0 and (", " .. st.private .. " not chosen for sharing (:Codeshow share)") or ""),
    "  last push: " .. ago(st.last_push),
  }
  if st.throwaway then
    local limits = {}
    if dur(st.idle_timeout) then
      limits[#limits + 1] = "after " .. dur(st.idle_timeout) .. " without changes"
    end
    if dur(st.max_duration) then
      limits[#limits + 1] = "after " .. dur(st.max_duration) .. " at most"
    end
    lines[#lines + 1] = "  throwaway: " .. (st.deleted and "deleted" or st.state == "expired" and "ended on the server"
      or ("deleted when you stop" .. (#limits > 0 and (", or " .. table.concat(limits, ", ")) or "")))
  end
  if st.last_error then
    lines[#lines + 1] = "  error:     " .. st.last_error
  end
  if st.asking then
    lines[#lines + 1] = "  waiting:   for your answer to \"" .. prompt.TITLE .. "\" (nothing is sent meanwhile)"
  end
  local held = sync.held_list()
  if #held > 0 then
    local hl = {}
    for i, h in ipairs(held) do
      if i > 8 then
        hl[#hl + 1] = ("… and %d more"):format(#held - 8)
        break
      end
      local first = h.hits[1]
      hl[#hl + 1] = ("%s (line %d: %s%s)%s"):format(h.rel, first and first.line or 0, first and first.name or "?",
        #h.hits > 1 and (", +" .. (#h.hits - 1)) or "", h.kept and " [viewers keep the version without it]" or "")
    end
    lines[#lines + 1] = "  held back: " .. table.concat(hl, ", ") .. "  (:Codeshow allow <file> shares one anyway)"
  end
  if st.secret_check == "off" then
    lines[#lines + 1] = "  secrets:   secret_check = \"off\": files are not checked for tokens"
  end
  if S.excluded and #S.excluded > 0 then
    local ex = {}
    for i, e in ipairs(S.excluded) do
      if i > 8 then
        ex[#ex + 1] = ("… and %d more"):format(#S.excluded - 8)
        break
      end
      ex[#ex + 1] = e[1] .. " (" .. e[2] .. ")"
    end
    lines[#lines + 1] = "  not shared: " .. table.concat(ex, ", ")
  end
  vim.api.nvim_echo({ { table.concat(lines, "\n") } }, true, {})
end

function M.link()
  local st = M.status()
  if st.discord then
    return notify("Discord sessions have no link: open the codeshow Activity in your voice channel; everyone there sees your code")
  end
  if not st.link then
    return notify("no link yet" .. (st.state ~= "off" and (" (" .. st.state .. ")") or " (:Codeshow start)"), vim.log.levels.WARN)
  end
  local how = require("codeshow.clipboard").copy(st.link)
  notify(("%s (copied via %s)"):format(st.link, how))
  return st.link
end

-- :Codeshow share / unshare ----------------------------------------------------------------------

---Session-only change when the codeshow program is missing (cannot be saved to config.toml).
local function share_in_memory(rel, on)
  local S = sync.state()
  S.rules = S.rules or { only = {}, exclude = {}, share = {} }
  local r = S.rules
  local function drop(list, pred)
    local out = {}
    for _, e in ipairs(list) do
      if not pred(e) then
        out[#out + 1] = e
      end
    end
    return out
  end
  if on then
    r.exclude = drop(r.exclude, function(e) return e == rel end)
    if not config.allowed(r, rel) then
      r.share[#r.share + 1] = rel
    end
  else
    r.share = drop(r.share, function(e) return e == rel or e:sub(1, #rel + 1) == rel .. "/" end)
    if config.allowed(r, rel) then
      r.exclude[#r.exclude + 1] = rel
    end
  end
  sync.set_rules(r, nil, { ask = on })
end

---Share (on = true) or stop sharing a file or folder: saved in config.toml and applied now.
function M.share(path, on, opts)
  opts = opts or {}
  if on == nil then
    on = true
  end
  if not path or path == "" then
    path = vim.api.nvim_buf_get_name(0)
    if path == "" or vim.bo.buftype ~= "" then
      return notify("no file here; :Codeshow " .. (on and "share" or "unshare") .. " <path>", vim.log.levels.ERROR)
    end
  end
  local abs = vim.fs.normalize(vim.fn.fnamemodify(path, ":p")):gsub("/$", "")
  local S = sync.state()
  local live = S and S.state ~= "ended" and S.state ~= "stopped"
  local bin = config.binary()
  if not bin then
    if not live then
      return notify("saving share settings needs the codeshow program; while live, :Codeshow share works for this session only", vim.log.levels.ERROR)
    end
    local rel = sync.relpath(abs)
    if not rel then
      return notify("not shared: it is outside the shared project " .. S.root, vim.log.levels.ERROR)
    end
    local why = require("codeshow.exclude").path(rel, config.options.exclude)
    if on and why then
      return notify("not shared: " .. why .. " (a built-in secret rule)", vim.log.levels.ERROR)
    end
    last_share = on and abs or nil
    share_in_memory(rel, on)
    return notify((on and "sharing %s for this session (install codeshow to keep it)" or "%s is no longer shared"):format(rel), vim.log.levels.WARN)
  end
  if on then
    last_share = abs
  end
  local r = vim.system({ bin, "config", on and "share" or "unshare", "--json", abs }, { text = true }):wait(10000)
  local okj, res = pcall(vim.json.decode, r.stdout or "", { luanil = { object = true, array = true } })
  if not okj or type(res) ~= "table" then
    return notify("codeshow config failed: " .. vim.trim(r.stderr or ""), vim.log.levels.ERROR)
  end
  if not res.ok then
    return notify(res.reason or "refused", vim.log.levels.ERROR)
  end
  config.load_file(true)
  if live and config.within(S.root, vim.fs.normalize(vim.uv.fs_realpath(abs) or abs)) then
    local rules = config.rules_for(S.root)
    hinted = {}
    sync.set_rules(rules, function()
      if opts.quiet or (sync.state() and sync.state().gate) then
        return vim.defer_fn(cursor_now, 10) -- quiet, or the question is open (its answer is announced)
      end
      local h = sync.state() and sync.state().held[res.rel]
      if on and h then
        notify(("%s is held back: %s"):format(res.rel, sync.held_text(res.rel, h.hits or {}):gsub("^[^:]*: ", "")), vim.log.levels.WARN)
      elseif on then
        notify(res.changed and ("now sharing " .. res.rel) or (res.rel .. " is already shared"))
      else
        notify(res.rel .. " is no longer shared (viewers who already opened it may still have a copy)")
      end
      vim.defer_fn(cursor_now, 10)
    end, { ask = on })
  else
    notify((on and "%s will be shared (saved in %s)" or "%s will not be shared (saved in %s)"):format(res.rel, config.file and config.file.path or "config.toml"))
    if on and res.project then
      local entry = require("codeshow.scan").read(res.project, res.rel)
      if entry and entry.hits then
        notify(("note: %s; codeshow will ask before it goes live"):format(sync.held_text(res.rel, entry.hits)), vim.log.levels.WARN)
      end
    end
  end
  return res
end

-- :Codeshow setup: the same TUI as `codeshow setup`, in a floating terminal ------------------------

function M.open_setup(sub)
  sub = sub or "setup"
  local bin = config.binary()
  if not bin then
    return notify("the codeshow program is not installed (it runs the setup); see :help codeshow-install", vim.log.levels.ERROR)
  end
  local name = vim.api.nvim_buf_get_name(0)
  local here = (name ~= "" and vim.bo.buftype == "") and vim.fs.dirname(name) or vim.fn.getcwd()
  local cwd = require("codeshow.scan").find_root(here)
  local buf = vim.api.nvim_create_buf(false, true)
  local width = math.max(40, math.min(120, vim.o.columns - 4))
  local height = math.max(12, math.min(48, vim.o.lines - 4))
  local win = vim.api.nvim_open_win(buf, true, {
    relative = "editor", width = width, height = height, style = "minimal", border = "rounded",
    row = math.floor((vim.o.lines - height) / 2) - 1, col = math.floor((vim.o.columns - width) / 2),
    title = " codeshow " .. sub .. " ", title_pos = "center",
  })
  local cmd = { bin, sub, "--from-nvim", "--cwd", cwd }
  local opts = {
    cwd = cwd,
    -- Colours follow 'background'; the program never asks the terminal.
    env = { CODESHOW_THEME = vim.o.background == "light" and "light" or "dark" },
    on_exit = function(_, code)
      vim.schedule(function()
        if vim.api.nvim_win_is_valid(win) then
          vim.api.nvim_win_close(win, true)
        end
        pcall(vim.api.nvim_buf_delete, buf, { force = true })
        config.load_file(true)
        M.autostart_refresh()
        if code == 0 then
          notify("settings saved" .. (config.server() and (" (server " .. config.server() .. ")") or ""))
        end
      end)
    end,
  }
  if vim.fn.has("nvim-0.11") == 1 then
    opts.term = true
    vim.fn.jobstart(cmd, opts)
  else
    vim.fn.termopen(cmd, opts)
  end
  vim.cmd.startinsert()
end

-- Auto-start when screen capture starts (projects with auto_start = true) --------------------------

local auto = { timer = nil, busy = false, started = false, quiet = 0, suppressed = false }

function M._auto_manual()
  auto.started = false -- a manual start is never stopped automatically
end

function M._auto_manual_stop()
  if auto.started or auto.last_active then
    auto.suppressed = true -- don't restart while this capture goes on
  end
  auto.started = false
end

local function auto_tick()
  if auto.busy then
    return
  end
  local S = sync.state()
  local running = S ~= nil and S.state ~= "ended" and S.state ~= "stopped"
  if running and not auto.started then
    return
  end
  local name = vim.api.nvim_buf_get_name(0)
  local here = (name ~= "" and vim.bo.buftype == "") and vim.fs.dirname(name) or vim.fn.getcwd()
  local proj = config.project_for(here)
  if not running and not (proj and proj.auto_start) then
    return
  end
  local bin = config.binary()
  if not bin then
    return
  end
  auto.busy = true
  local ok = pcall(vim.system, { bin, "capture", "--json" }, { text = true }, function(r)
    vim.schedule(function()
      auto.busy = false
      local okj, data = pcall(vim.json.decode, r.stdout or "", { luanil = { object = true, array = true } })
      if not okj or type(data) ~= "table" then
        return
      end
      auto.last_active = data.active == true
      if not data.active then
        auto.suppressed = false
      end
      local S2 = sync.state()
      local live = S2 ~= nil and S2.state ~= "ended" and S2.state ~= "stopped"
      if not live and data.active and not auto.suppressed and proj and proj.auto_start then
        local what = data.findings and data.findings[1] and data.findings[1].what or "screen capture"
        auto.started, auto.quiet = true, 0
        notify(("%s: starting to share %s automatically"):format(what, proj.root))
        M.start(proj.root, { auto = true })
      elseif live and auto.started then
        if data.active then
          auto.quiet = 0
        else
          auto.quiet = auto.quiet + 1
          if auto.quiet >= 2 then
            auto.started = false
            notify("screen capture ended: stopping the stream")
            M.stop({ auto = true })
          end
        end
      end
    end)
  end)
  if not ok then
    auto.busy = false
  end
end
M._auto_tick = auto_tick

---(Re)arm the capture poller: only when some project has auto_start = true.
function M.autostart_refresh()
  if auto.timer then
    auto.timer:stop()
  end
  local every = config.options.capture_interval
  local f = config.load_file()
  local any = false
  for _, p in ipairs(f and f.projects or {}) do
    any = any or p.auto_start == true
  end
  if not any or not every or every <= 0 then
    return false
  end
  auto.timer = auto.timer or vim.uv.new_timer()
  auto.timer:start(math.min(every, 2000), every, vim.schedule_wrap(auto_tick))
  return true
end

-- :Codeshow discord -----------------------------------------------------------------------------------
-- Sign in with Discord through the codeshow program (its browser + loopback flow; the token goes
-- to ~/.config/codeshow/discord-token, 0600), then share this project as a throwaway Discord
-- session through the relay. The token is read from that file into memory and handed to curl
-- from memory; it is never shown, never in a URL, never written anywhere else.

local discord_busy = false

---Run `codeshow discord <sub> --json [extra]` without blocking; cb(table or nil, error string).
local function discord_cli(sub, extra, cb)
  local bin = config.binary()
  if not bin then
    return cb(nil, "Discord sign-in needs the codeshow program (see :help codeshow-install)")
  end
  local cmd = { bin, "discord", sub, "--json", "--from-nvim" }
  vim.list_extend(cmd, extra or {})
  local ok, err = pcall(vim.system, cmd, { text = true }, function(r)
    vim.schedule(function()
      local okj, data = pcall(vim.json.decode, r.stdout or "", { luanil = { object = true, array = true } })
      if okj and type(data) == "table" then
        if data.ok == false then
          return cb(nil, tostring(data.error or "failed"))
        end
        return cb(data)
      end
      cb(nil, vim.trim(r.stderr or "") ~= "" and vim.trim(r.stderr) or ("codeshow discord " .. sub .. " failed"))
    end)
  end)
  if not ok then
    cb(nil, tostring(err))
  end
end

---The relay base (no trailing slash): discord_server in config.toml (or the build default), else server.
function M.discord_relay()
  local f = config.load_file()
  local s = f and f.discord_server or ""
  if s == "" then
    s = config.server() or ""
  end
  if s == "" then
    return nil
  end
  return (s:gsub("/+$", ""))
end

---Read the Discord sign-in token from its 0600 file (or $CODESHOW_DISCORD_TOKEN). Never shown.
local function discord_token()
  local env = vim.env.CODESHOW_DISCORD_TOKEN
  if env and env ~= "" then
    return vim.trim(env)
  end
  local f = config.load_file()
  local path = f and f.discord_token_file
  if not path or path == "" then
    return nil
  end
  local fd = vim.uv.fs_open(path, "r", 384)
  if not fd then
    return nil
  end
  local st = vim.uv.fs_fstat(fd)
  local data = st and vim.uv.fs_read(fd, math.min(st.size, 4096), 0) or nil
  vim.uv.fs_close(fd)
  data = data and vim.trim(data) or ""
  if not data:match("^cs_dsc_[%w_%-]+$") then
    return nil
  end
  return data
end

function M.discord_signin(cb)
  if discord_busy then
    return notify("a Discord sign-in is already running (finish it in your browser)", vim.log.levels.WARN)
  end
  discord_busy = true
  notify("opening your browser to sign in with Discord…")
  discord_cli("login", {}, function(res, err)
    discord_busy = false
    config.load_file(true)
    if not res then
      return notify("Discord sign-in failed: " .. err, vim.log.levels.ERROR)
    end
    notify(("signed in with Discord as %s (the sign-in expires %s)"):format(tostring(res.user), tostring(res.expires)))
    if cb then
      cb(res)
    end
  end)
end

---:Codeshow discord [start] [dir]: sign in if needed, then share as a Discord session.
function M.discord(dir)
  if vim.fn.has("nvim-0.10") ~= 1 then
    return notify("needs Neovim 0.10 or newer", vim.log.levels.ERROR)
  end
  if not config.binary() then
    return notify("Discord sign-in needs the codeshow program (see :help codeshow-install)", vim.log.levels.ERROR)
  end
  if vim.fn.executable(config.options.curl) ~= 1 then
    return notify("curl not found", vim.log.levels.ERROR)
  end
  if not require("codeshow.http").memory_method() then
    return notify("Discord sessions need curl 8.3 or newer (so the sign-in token is never written to a temporary file)", vim.log.levels.ERROR)
  end
  config.load_file(true)
  local relay = M.discord_relay()
  if not relay then
    return notify("no codeshow relay for Discord: set discord_server in config.toml (codeshow setup → Discord)", vim.log.levels.ERROR)
  end
  if not relay:match("^https://") and not relay:match("^http://localhost[:/]") and not relay:match("^http://127%.0%.0%.1[:/]")
    and not relay:match("^http://localhost$") and not relay:match("^http://127%.0%.0%.1$") then
    return notify("the Discord relay must use https:// (" .. relay .. ")", vim.log.levels.ERROR)
  end
  local name = vim.api.nvim_buf_get_name(0)
  local here = (name ~= "" and vim.bo.buftype == "") and vim.fs.dirname(name) or vim.fn.getcwd()
  local function go(user)
    local tok = discord_token()
    if not tok then
      return notify("no Discord sign-in token after signing in (" .. tostring(config.file and config.file.discord_token_file) .. ")", vim.log.levels.ERROR)
    end
    launch(dir, {}, tok, { discord = true, throwaway = true, server = relay .. "/discord", relay = relay, discord_user = user }, here)
    tok = nil
  end
  if not discord_token() then
    return M.discord_signin(function(res)
      go(res.user)
    end)
  end
  -- Check the saved sign-in first (expired or revoked: sign in again).
  discord_cli("status", {}, function(res, err)
    if not res then
      return notify("cannot check the Discord sign-in: " .. err, vim.log.levels.ERROR)
    end
    if not res.signed_in then
      notify("the saved Discord sign-in is no longer valid" .. (res.error and (" (" .. res.error .. ")") or "") .. "; signing in again", vim.log.levels.WARN)
      return M.discord_signin(function(r2)
        go(r2.user)
      end)
    end
    go(res.user)
  end)
end

local function discord_command(args)
  local sub = args[1]
  if sub == "signin" or sub == "login" then
    return M.discord_signin()
  elseif sub == "signout" or sub == "logout" then
    local S = sync.state()
    if S and S.discord and S.state ~= "ended" and S.state ~= "stopped" then
      M.stop()
    end
    return discord_cli("logout", {}, function(res, err)
      config.load_file(true)
      if not res then
        return notify("Discord sign-out failed: " .. err, vim.log.levels.ERROR)
      end
      notify(res.revoked and "signed out of Discord (the sign-in was revoked and its file deleted)"
        or "signed out of Discord here (its file is deleted; the relay could not be told)")
    end)
  elseif sub == "status" then
    return discord_cli("status", {}, function(res, err)
      if not res then
        return notify("Discord: " .. err, vim.log.levels.ERROR)
      end
      notify(res.signed_in and ("signed in with Discord as %s on %s (expires %s)"):format(tostring(res.user), tostring(res.server), tostring(res.expires))
        or ("not signed in with Discord (relay %s): :Codeshow discord signin"):format(tostring(res.server)))
    end)
  elseif sub == "start" then
    return M.discord(args[2])
  elseif sub == nil or not sub:match("^%-") then
    return M.discord(sub)
  end
  notify("usage: :Codeshow discord [start] [dir] | signin | signout | status", vim.log.levels.ERROR)
end

local subcommands = {
  discord = discord_command,
  start = function(args)
    local dir, how = nil, {}
    for _, a in ipairs(args) do
      if a == "--throwaway" then
        how.throwaway = true
      elseif a:sub(1, 2) == "--" then
        return notify("unknown option " .. a .. " (:Codeshow start [--throwaway] [dir])", vim.log.levels.ERROR)
      elseif not dir then
        dir = a
      end
    end
    M.start(dir, how)
  end,
  stop = M.stop,
  ["end"] = M.stop,
  status = M.print_status,
  link = M.link,
  share = function(args)
    M.share(args[1], true)
  end,
  unshare = function(args)
    M.share(args[1], false)
  end,
  allow = function(args)
    M.allow(args[1])
  end,
  setup = function()
    M.open_setup("setup")
  end,
  login = function()
    M.open_setup("login")
  end,
  sync = function()
    if not sync.state() then
      return notify("not running")
    end
    sync.retry_now()
    sync.rescan(function()
      notify("rescanned")
    end)
  end,
}

function M.command(opts)
  local args = opts.fargs
  local name = args[1] or "status"
  local fn = subcommands[name]
  if not fn then
    return notify("unknown subcommand " .. name .. " (start|stop|status|link|share|unshare|allow|setup|login|sync|discord)", vim.log.levels.ERROR)
  end
  fn(vim.list_slice(args, 2))
end

function M.complete(arglead, cmdline)
  local n = #vim.split(cmdline, "%s+", { trimempty = false })
  if n <= 2 then
    return vim.tbl_filter(function(c)
      return c:find(arglead, 1, true) == 1
    end, { "start", "stop", "status", "link", "share", "unshare", "allow", "setup", "login", "sync", "discord" })
  end
  if cmdline:match("^%S+%s+discord%s") then
    if n == 3 then
      local out = vim.tbl_filter(function(c)
        return c:find(arglead, 1, true) == 1
      end, { "start", "signin", "signout", "status" })
      return vim.list_extend(out, vim.fn.getcompletion(arglead, "dir"))
    end
    return vim.fn.getcompletion(arglead, "dir")
  end
  if cmdline:match("^%S+%s+start%s") then
    local out = {}
    if ("--throwaway"):find(arglead, 1, true) == 1 and not cmdline:find("%s%-%-throwaway%s") then
      out[1] = "--throwaway"
    end
    if arglead:sub(1, 1) ~= "-" then
      vim.list_extend(out, vim.fn.getcompletion(arglead, "dir"))
    end
    return out
  end
  if cmdline:match("^%S+%s+allow%s") then
    local out = {}
    for _, h in ipairs(sync.held_list()) do
      if h.rel:find(arglead, 1, true) == 1 then
        out[#out + 1] = h.rel
      end
    end
    return out
  end
  if cmdline:match("^%S+%s+u?n?share%s") then
    return vim.fn.getcompletion(arglead, "file")
  end
  return {}
end

return M
