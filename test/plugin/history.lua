-- History, :Codeshow link/history, and shares that outlive Neovim (D170-D173), against a REAL
-- codeshow server. Run by history_test.go as a normal (headless) Neovim start, so the plugin
-- loads, VimEnter fires and a live share is resumed exactly as for a streamer:
--   nvim --headless --clean --cmd "set rtp^=<repo>" -c "luafile history.lua" [file]
-- Environment: CS_MODE, CS_OUT (results), CS_SERVER, CS_LINK/CS_SESSION (from earlier phases),
-- CS_FLAGS (a folder for hand-offs with the Go side). The key comes in CODESHOW_KEY.
local mode, out = vim.env.CS_MODE, vim.env.CS_OUT
local SERVER = vim.env.CS_SERVER

local fails, passes = {}, 0
local function check(name, ok, detail)
  if not ok then
    fails[#fails + 1] = mode .. ": " .. name .. (detail ~= nil and (": " .. vim.inspect(detail)) or "")
  else
    passes = passes + 1
  end
  return ok
end
local function write(p, s)
  vim.fn.mkdir(vim.fs.dirname(p), "p")
  local f = assert(io.open(p, "wb")); f:write(s); f:close()
end
local function read(p)
  local f = io.open(p, "rb")
  if not f then return nil end
  local s = f:read("*a"); f:close(); return s
end
local function waitfor(ms, cond) return vim.wait(ms, cond, 10) end
local results = {}

-- Everything the plugin says.
local notes = {}
local real_notify = vim.notify
vim.notify = function(msg, level, o)
  notes[#notes + 1] = { msg = tostring(msg), level = level }
  return real_notify(msg, level, o)
end
local function noted(pat, from, plain)
  for i = from or 1, #notes do
    if notes[i] and notes[i].msg:find(pat, 1, plain) then return notes[i] end
  end
end
local function count_noted(pat)
  local n = 0
  for _, x in ipairs(notes) do
    if x.msg:find(pat, 1, true) then n = n + 1 end
  end
  return n
end

-- The clipboard: recorded here (the real one is never touched by a test).
local copies = {}
package.loaded["codeshow.clipboard"] = { copy = function(t) copies[#copies + 1] = t; return "test clipboard" end }
-- vim.ui.select: the test chooses.
local select_items, select_pick = nil, 1
vim.ui.select = function(items, opts, cb)
  select_items = {}
  for _, it in ipairs(items) do
    select_items[#select_items + 1] = opts.format_item and opts.format_item(it) or tostring(it)
  end
  cb(items[select_pick], select_pick)
end

local function curl_json(url, method)
  local args = { "curl", "-s", url }
  if method then
    args = { "curl", "-s", "-X", method, "-H", "Authorization: Bearer " .. vim.env.CODESHOW_KEY, "-H", "Content-Type: application/json", "-d", "{}", url }
  end
  local r = vim.system(args, { text = true }):wait(10000)
  local okj, j = pcall(vim.json.decode, r.stdout or "", { luanil = { object = true, array = true } })
  return okj and j or nil
end

local function finish()
  results.passes = passes
  results.fails = fails
  results.notes = vim.tbl_map(function(n) return n.msg end, notes)
  vim.fn.writefile({ vim.json.encode(results) }, out)
  vim.cmd("qa!")
end

local function main()
  local cs = require("codeshow")
  local sync = require("codeshow.sync")
  local hist = require("codeshow.history")
  local config = require("codeshow.config")
  config.setup({ cursor_debounce = 0, rescan_interval = 0, capture_interval = 0 })
  local function state() return sync.state() and sync.state().state end
  local function settled(ms)
    return waitfor(ms or 15000, function()
      local s = sync.state()
      return s and not s.busy and s.state == "connected" and sync.pending() == 0
    end)
  end
  local function server_files(id)
    local lj = curl_json(SERVER .. "/live/" .. id .. "/live.json")
    local m = lj and lj.manifest and curl_json(SERVER .. "/snapshots/" .. lj.manifest .. "/manifest.json")
    local o = {}
    for _, f in ipairs(m and m.files or {}) do o[f.path] = f.sha256 end
    return o, lj, lj and lj.manifest
  end
  local function blob(manifest, sha)
    return vim.system({ "curl", "-s", SERVER .. "/snapshots/" .. manifest .. "/blobs/" .. sha }, { text = true }):wait(10000).stdout
  end
  local function events()
    hist.flush(2000)
    return hist.events()
  end
  local function perm(p)
    local st = vim.uv.fs_stat(p)
    return st and ("%o"):format(bit.band(st.mode, 511)) or "missing"
  end
  local home = vim.env.HOME
  local flags = vim.env.CS_FLAGS

  ----------------------------------------------------------------------------------------------
  if mode == "start" then
    -- Like the owner's: a non-git folder, a keyed session, keep_snapshot = true, `nvim main.c`.
    local p = vim.fn.getcwd()
    local t0 = vim.uv.hrtime()
    vim.cmd("Codeshow start")
    check("live", settled(), { state(), sync.state() and sync.state().last_error })
    results.ms_to_live = math.floor((vim.uv.hrtime() - t0) / 1e6)
    local S = sync.state()
    results.session, results.link = S.session, S.link
    check("notice says it outlives Neovim", noted("live at " .. S.link .. " (it stays live when you quit Neovim, until :Codeshow stop)", 1, true),
      vim.tbl_map(function(n) return n.msg end, notes))
    check("statusline", cs.statusline() == "● live", cs.statusline())
    local ev = events()
    check("history: one start with the live link", #ev == 1 and ev[1].event == "start" and ev[1].link == S.link
      and ev[1].session == S.session and ev[1].root == p and ev[1].project == vim.fs.basename(p) and ev[1].server == SERVER, ev)
    hist.flush(2000)
    local act = hist.active()
    check("active: the share", #act == 1 and act[1].session == S.session and act[1].link == S.link and act[1].root == p and act[1].throwaway == false, act)
    check("history file 0600", perm(hist.history_path()) == "600", perm(hist.history_path()))
    check("active file 0600", perm(hist.active_path()) == "600", perm(hist.active_path()))
    check("state dir 0700", perm(hist.dir()) == "700", perm(hist.dir()))
    check("state dir under XDG_STATE_HOME", hist.dir() == vim.env.XDG_STATE_HOME .. "/codeshow", hist.dir())
    -- an edit, then quit: the share stays live
    vim.api.nvim_buf_set_lines(0, -1, -1, false, { "// EDIT_BEFORE_QUIT" })
    vim.cmd("silent write")
    check("edit pushed", settled(), state())
    local files, lj = server_files(S.session)
    check("server has main.c", files["main.c"] ~= nil, files)
    check("viewers see the cursor while open", lj and lj.cursor and lj.cursor.file == "main.c" and lj.editor == nil, lj)
    return finish() -- qa!: VimLeavePre says goodbye; nothing is ended

  ----------------------------------------------------------------------------------------------
  elseif mode == "resume" or mode == "twin" then
    local link, session = vim.env.CS_LINK, vim.env.CS_SESSION
    check("resumed (notice)", waitfor(15000, function() return noted("still live at " .. link .. " (resumed)", 1, true) ~= nil end),
      vim.tbl_map(function(n) return n.msg end, notes))
    check("same session", sync.state() and sync.state().session == session, sync.state() and sync.state().session)
    check("one notice only", count_noted("(resumed)") == 1, count_noted("(resumed)"))
    check("synced", settled(), { state(), sync.state() and sync.state().last_error })
    check("no new start in history", #vim.tbl_filter(function(e) return e.event == "start" end, events()) == 1, events())
    if mode == "twin" then
      -- A second Neovim in the same project: pushes to the same session.
      local p = vim.fn.getcwd()
      vim.cmd("edit " .. p .. "/other.c")
      vim.api.nvim_buf_set_lines(0, 0, -1, false, { "int twin(void) { return 2; } // TWIN_EDIT" })
      vim.cmd("silent write")
      check("twin edit pushed", waitfor(15000, function() return server_files(session)["other.c"] ~= nil end), server_files(session))
      return finish()
    end
    local files, lj, man = server_files(session)
    check("edit made while closed is on the server", files["main.c"] and (blob(man, files["main.c"]) or ""):find("EDITED_WHILE_CLOSED", 1, true) ~= nil, files)
    check("token file held back, not uploaded", files["config.py"] == nil and sync.state().held["config.py"] ~= nil, { files, sync.held_list() })
    check("held notice (no question)", noted("held back 1 file that looks like it contains secrets (not uploaded): config.py:2 GitHub token", 1, true),
      vim.tbl_map(function(n) return n.msg end, notes))
    check("viewers: editor open again, new cursor", waitfor(5000, function()
      local _, l = server_files(session)
      return l and l.editor == nil and l.cursor and l.cursor.file == "main.c"
    end), select(2, server_files(session)))
    check("statusline live (one held)", cs.statusline() == "● live ⚠ held 1", cs.statusline())
    vim.cmd("Codeshow link")
    check(":Codeshow link copies the live link", copies[#copies] == link, copies)
    -- hand-off: the Go side runs a second Neovim ("twin") in this project now
    write(flags .. "/resumed", "1")
    check("twin finished", waitfor(60000, function() return vim.uv.fs_stat(flags .. "/twin-done") ~= nil end))
    -- both Neovims pushed to the one session; this one catches up with a rescan (last write wins)
    sync.rescan()
    check("twin's file kept after a rescan here", waitfor(15000, function() return server_files(session)["other.c"] ~= nil and settled(100) end), server_files(session))
    local _, l2 = server_files(session)
    check("the twin quitting does not close the editor here", l2 and l2.editor == nil, l2)
    return finish()

  ----------------------------------------------------------------------------------------------
  elseif mode == "elsewhere" then
    -- A Neovim in a folder that is not the project: nothing to resume here.
    local link = vim.env.CS_LINK
    vim.wait(1500)
    check("not resumed here", sync.state() == nil, state())
    vim.cmd("Codeshow link")
    check("link from history (the live one of the other project)", copies[#copies] == link, copies)
    check("says which share", noted("no link for this project; newest: raytracer", 1, true), vim.tbl_map(function(n) return n.msg end, notes))
    -- the clipboard was cleared meanwhile: :Codeshow link again
    copies = {}
    vim.cmd("Codeshow link")
    check("link again after the clipboard was cleared", copies[1] == link, copies)
    local st = vim.fn.execute("Codeshow status")
    check("status lists the share elsewhere", st:find("also live:", 1, true) ~= nil and st:find(link, 1, true) ~= nil, st)
    -- :Codeshow stop from here ends it (frozen)
    local n0 = #notes
    vim.cmd("Codeshow stop")
    check("stopped from another Neovim", waitfor(15000, function() return noted("stream ended; frozen snapshot: ", n0, true) ~= nil end),
      vim.list_slice(vim.tbl_map(function(n) return n.msg end, notes), n0 + 1))
    hist.flush(2000)
    check("active cleared", #hist.active() == 0, hist.active())
    local ev = events()
    local last = ev[#ev]
    check("history: stop with the frozen link", last and last.event == "stop" and (last.frozen_link or ""):find("#s=", 1, true) ~= nil, last)
    results.frozen = last and last.frozen_link
    vim.cmd("Codeshow link")
    check("link is now the frozen snapshot", copies[#copies] == results.frozen, copies)
    select_pick = 1
    vim.cmd("Codeshow history")
    check("history lists the share as a snapshot", select_items and #select_items == 1 and select_items[1]:find("snapshot", 1, true)
      and select_items[1]:find(results.frozen, 1, true), select_items)
    check("choosing copies its link", copies[#copies] == results.frozen, copies)
    results.history_lines = select_items
    -- In the project's own folder (its share has ended): its frozen link, and which share it is.
    vim.cmd("cd " .. home .. "/src/raytracer")
    vim.wait(500)
    local n1 = #notes
    vim.cmd("Codeshow link")
    local lm = noted(results.frozen .. " (copied via test clipboard) — raytracer, ", n1, true)
    check("in the project: its link and which share", lm and lm.msg:find(", snapshot$") ~= nil and sync.state() == nil,
      vim.list_slice(vim.tbl_map(function(n) return n.msg end, notes), n1 + 1))
    results.frame_link = lm and lm.msg
    vim.cmd("cd " .. home .. "/elsewhere")
    -- a keyed throwaway share in scratchpad: quitting does not delete it
    config.load_file(true)
    vim.cmd("Codeshow start --throwaway " .. home .. "/src/scratchpad")
    check("throwaway live", settled(), { state(), sync.state() and sync.state().last_error })
    results.throwaway_session = sync.state().session
    hist.flush(2000)
    check("throwaway is an active share", #hist.active() == 1 and hist.active()[1].throwaway == true, hist.active())
    return finish()

  ----------------------------------------------------------------------------------------------
  elseif mode == "throwaway-stop" then
    check("throwaway resumed", waitfor(15000, function() return noted("(resumed)", 1, true) ~= nil end), vim.tbl_map(function(n) return n.msg end, notes))
    check("same throwaway session", sync.state() and sync.state().session == vim.env.CS_SESSION and sync.state().throwaway)
    settled()
    vim.cmd("Codeshow stop")
    check("deleted by stop", waitfor(15000, function() return noted("session deleted", 1, true) ~= nil end))
    hist.flush(2000)
    check("active cleared", #hist.active() == 0, hist.active())
    select_pick = 1
    copies = {}
    vim.cmd("Codeshow history")
    check("history: throwaway — deleted, newest first", select_items and select_items[1]:find("throwaway — deleted", 1, true)
      and select_items[1]:find("(the code is gone)", 1, true), select_items)
    check("choosing it copies nothing and says the code is gone", #copies == 0 and noted("its code is gone", 1, true), copies)
    results.history_lines = select_items
    -- blog: a keyed share the server will end while Neovim is closed
    vim.cmd("Codeshow start " .. home .. "/src/blog")
    check("blog live", settled(), state())
    results.session3 = sync.state().session
    vim.cmd("Codeshow history")
    check("history: live now first", select_items and select_items[1]:find("live now", 1, true), select_items)
    results.frame_history = select_items
    return finish()

  ----------------------------------------------------------------------------------------------
  elseif mode == "ended-resume" then
    -- The server ended blog's share while Neovim was closed: one notice, forgotten locally.
    check("told once", waitfor(15000, function() return noted("your share of blog has ended on the server", 1, true) ~= nil end),
      vim.tbl_map(function(n) return n.msg end, notes))
    hist.flush(2000)
    check("active cleared", #hist.active() == 0, hist.active())
    local ev = events()
    check("history: ended", ev[#ev].event == "ended" and ev[#ev].session == vim.env.CS_SESSION, ev[#ev])
    check("off", cs.statusline() == "○ off", cs.statusline())
    vim.cmd("edit " .. vim.fn.getcwd() .. "/b.c")
    vim.wait(1000)
    check("not told again", count_noted("has ended on the server") == 1, count_noted("has ended on the server"))
    return finish()

  ----------------------------------------------------------------------------------------------
  elseif mode == "idle-start" or mode == "crash-start" then
    local how = mode == "idle-start" and " --throwaway" or ""
    vim.cmd("Codeshow start" .. how)
    check("live", settled(), { state(), sync.state() and sync.state().last_error })
    results.session = sync.state().session
    if mode == "crash-start" then
      -- Write the result now; the Go side kills this Neovim (no goodbye).
      results.passes = passes
      results.fails = fails
      vim.fn.writefile({ vim.json.encode(results) }, out)
      vim.wait(600000, function() return false end, 100)
    end
    return finish()

  elseif mode == "trim" then
    -- 1200 events: the file keeps the last 1000; the editor never waits for the disk.
    local gaps, last = 0, vim.uv.hrtime()
    local timer = vim.uv.new_timer()
    timer:start(1, 1, vim.schedule_wrap(function()
      local now = vim.uv.hrtime()
      gaps = math.max(gaps, (now - last) / 1e6)
      last = now
    end))
    local t0 = vim.uv.hrtime()
    for i = 1, 1200 do
      hist.append({ event = "start", server = SERVER, project = "p" .. i, root = "/tmp/p" .. i, session = ("s%04d"):format(i), link = SERVER .. "/#live=x" .. i })
    end
    results.append_ms = (vim.uv.hrtime() - t0) / 1e6
    hist.flush(20000)
    vim.wait(200)
    timer:stop()
    results.max_gap_ms = gaps
    local ev = hist.events()
    check("trimmed to the last 1000", #ev == 1000 and ev[1].session == "s0201" and ev[1000].session == "s1200", { #ev, ev[1] and ev[1].session })
    check("1200 appends queued in well under a frame each", results.append_ms < 200, results.append_ms)
    check("the event loop kept running while writing (max gap < 50 ms)", gaps < 50, gaps)
    local list = hist.entries()
    check("entries: newest first", #list == 1000, #list)
    return finish()

  elseif mode == "idle-resume" then
    check("told the throwaway ended", waitfor(15000, function() return noted("this throwaway session has ended on the server", 1, true) ~= nil end),
      vim.tbl_map(function(n) return n.msg end, notes))
    hist.flush(2000)
    check("active cleared", #hist.active() == 0, hist.active())
    return finish()

  elseif mode == "crash-resume" then
    check("resumed after a crash", waitfor(15000, function() return noted("(resumed)", 1, true) ~= nil end), vim.tbl_map(function(n) return n.msg end, notes))
    check("synced", settled(), state())
    vim.api.nvim_win_set_cursor(0, { 2, 0 })
    vim.cmd("doautocmd CursorMoved")
    vim.wait(1500)
    local lj = curl_json(SERVER .. "/live/" .. vim.env.CS_SESSION .. "/live.json")
    check("viewers: editor back, new cursor line 2", lj and lj.editor == nil and lj.cursor and lj.cursor.line == 2, lj)
    vim.cmd("Codeshow stop")
    check("stopped", waitfor(15000, function() return state() == "ended" end), state())
    return finish()
  end
  check("known mode", false, mode)
  finish()
end

vim.api.nvim_create_autocmd("VimEnter", {
  once = true,
  callback = function()
    vim.schedule(function()
      local ok, err = pcall(main)
      if not ok then
        fails[#fails + 1] = mode .. ": error: " .. tostring(err)
        finish()
      end
    end)
  end,
})
