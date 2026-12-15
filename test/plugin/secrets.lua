-- Secret-check checks against a REAL codeshow server, run by secrets_test.go:
--   nvim --headless --clean -l secrets.lua <repo> <out> <codeshow binary> <mode>
-- mode "main": the go-live question (exact title, path:line list, never a value), each choice,
--              a token saved while live (held back, the safe version stays), :Codeshow allow,
--              no UI → held, secret_check = "hold" / "off", :Codeshow share with a token,
--              placeholders, cancel → nothing sent.
-- mode "big":  a big project (no UI): the editor never stalls while it is scanned.
-- mode "frame": writes the question's text to docs/screens/secret-prompt.txt (for the landing page).
-- Environment: CS_SERVER (scratch server), CS_KEY. Tokens are made up here at run time and
-- reported to the Go side ("TOKEN:" must never reach the server, "ALLOWED:" was allowed), which
-- searches the server's data and log for them; they are never written to a file here.
local repo, out, bin, mode = arg[1], arg[2], arg[3], arg[4] or "main"
vim.opt.rtp:prepend(repo)
vim.cmd.runtime("plugin/codeshow.lua")

local SERVER, KEY = vim.env.CS_SERVER, vim.env.CS_KEY
vim.env.CS_KEY = nil
vim.env.CODESHOW_KEY = KEY

local fails, passes = {}, 0
-- :checkhealth's text. Neovim 0.13 fills the buffer asynchronously: wait until it stops growing.
local function checkhealth_text()
  vim.cmd("checkhealth codeshow")
  local n, since = -1, vim.uv.now()
  vim.wait(15000, function()
    local c = vim.api.nvim_buf_line_count(0)
    if c ~= n then
      n, since = c, vim.uv.now()
    end
    return c > 3 and vim.uv.now() - since > 300
  end, 20)
  return table.concat(vim.api.nvim_buf_get_lines(0, 0, -1, false), "\n")
end
local function check(name, ok, detail)
  if not ok then
    fails[#fails + 1] = name .. (detail ~= nil and (": " .. vim.inspect(detail)) or "")
  else
    passes = passes + 1
  end
  return ok
end
local function write(p, s)
  vim.fn.mkdir(vim.fs.dirname(p), "p")
  local f = assert(io.open(p, "wb")); f:write(s); f:close()
end
local function waitfor(ms, cond) return vim.wait(ms, cond, 10) end
local function emit(line)
  io.stdout:write(line .. "\n")
  io.stdout:flush()
end

-- Fake tokens, made at run time (the repository holds no real-looking token).
math.randomseed(vim.uv.hrtime() % 2 ^ 31)
local AN = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
local function chars(set, n)
  local t = {}
  for i = 1, n do
    local k = math.random(#set)
    t[i] = set:sub(k, k)
  end
  return table.concat(t)
end
local all_tokens = {}
local function token(kind, allowed)
  local t
  if kind == "openai" then t = "sk-proj-" .. chars(AN .. "_-", 64)
  elseif kind == "github" then t = "ghp_" .. chars(AN, 36)
  elseif kind == "aws" then t = "AKIA" .. chars("ABCDEFGHIJKLMNOPQRSTUVWXYZ234567", 16)
  elseif kind == "slack" then t = "xoxb-" .. chars("0123456789", 12) .. "-" .. chars("0123456789", 12) .. "-" .. chars(AN, 24)
  else t = "glpat-" .. chars(AN, 20) end
  all_tokens[#all_tokens + 1] = t
  emit((allowed and "ALLOWED:" or "TOKEN:") .. t)
  return t
end

-- Everything the plugin says: notifications (recorded) and :messages.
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
local spawned = {}
local real_spawn = vim.uv.spawn
vim.uv.spawn = function(cmd, opts, cb)
  spawned[#spawned + 1] = table.concat(vim.list_extend({ cmd }, opts and opts.args or {}), " ")
  return real_spawn(cmd, opts, cb)
end
local function session_posts()
  local n = 0
  for _, a in ipairs(spawned) do
    if a:find("/api/v1/sessions$") then n = n + 1 end
  end
  return n
end

local cs = require("codeshow")
local config = require("codeshow.config")
local sync = require("codeshow.sync")
local prompt = require("codeshow.prompt")
local ui = true
prompt.has_ui = function() return ui end -- the test plays the attached UI (headless has none)
prompt.GRACE_MS = 0 -- keys answer at once here (8d checks the real grace)

local function state() return sync.state() and sync.state().state end
local function settled(ms)
  return waitfor(ms or 15000, function()
    local s = sync.state()
    return s and not s.busy and s.state == "connected" and sync.pending() == 0
  end)
end
local function curl_json(url)
  local r = vim.system({ "curl", "-s", url }, { text = true }):wait(10000)
  local okj, j = pcall(vim.json.decode, r.stdout or "")
  return okj and j or nil
end
-- What the server shows viewers now: path -> sha256.
local function server_files()
  local S = sync.state()
  local lj = curl_json(SERVER .. "/live/" .. S.session .. "/live.json")
  local m = lj and lj.manifest and curl_json(SERVER .. "/snapshots/" .. lj.manifest .. "/manifest.json")
  local outp = {}
  for _, f in ipairs(m and m.files or {}) do outp[f.path] = f.sha256 end
  return outp
end
local function blob(sha)
  local S = sync.state()
  local lj = curl_json(SERVER .. "/live/" .. S.session .. "/live.json")
  local r = vim.system({ "curl", "-s", SERVER .. "/snapshots/" .. lj.manifest .. "/blobs/" .. sha }, { text = true }):wait(10000)
  return r.stdout or ""
end
local function stop()
  if prompt.is_open() then prompt.cancel() end
  if sync.state() and state() ~= "ended" then
    vim.cmd("Codeshow stop")
    waitfor(10000, function() return state() == "ended" or sync.state() == nil end)
  end
  sync.discard()
end
local function press(keys)
  vim.api.nvim_feedkeys(vim.keycode(keys), "mx", false)
end
local function prompt_lines()
  for _, w in ipairs(vim.api.nvim_list_wins()) do
    local b = vim.api.nvim_win_get_buf(w)
    if vim.bo[b].filetype == "codeshow-prompt" then
      return vim.api.nvim_buf_get_lines(b, 0, -1, false)
    end
  end
end

local home = vim.env.HOME
local cfgdir = vim.env.XDG_CONFIG_HOME .. "/codeshow"
local configs = {}
local function project(name, files, toml_extra)
  local p = home .. "/src/" .. name
  for rel, body in pairs(files) do write(p .. "/" .. rel, body) end
  vim.system({ "git", "init", "-q", p }):wait()
  configs[p] = ('server = "%s"\ntheme = "dark"\n%s[[project]]\npath = "%s"\nonly = []\nexclude = ["notes"]\nshare = []\nauto_start = false\n')
    :format(SERVER, toml_extra or "", p)
  write(cfgdir .. "/config.toml", configs[p])
  return p
end
local base_opts = { binary = bin, cursor_debounce = 0, rescan_interval = 0, capture_interval = 0, copy_link_on_start = false }

local function start(p, opts)
  if configs[p] then write(cfgdir .. "/config.toml", configs[p]) end
  config.setup(vim.tbl_extend("force", base_opts, opts or {}))
  vim.cmd("edit " .. p .. "/main.go")
  vim.cmd("Codeshow start")
end

------------------------------------------------------------------------------------------------
if mode == "big" then
  -- 2000 files of ~20 KB, a few 900 KB ones, 40 with tokens; no UI attached → held, never asked.
  ui = false
  local p = home .. "/src/big"
  local line = "func handle(w http.ResponseWriter, r *http.Request) { s.mu.Lock(); defer s.mu.Unlock(); x := r.URL.Query().Get(\"q\") }\n"
  local chunk = line:rep(math.floor(20000 / #line))
  for i = 1, 2000 do
    local body = chunk
    if i % 50 == 0 then body = body .. "TOKEN = \"" .. token("github") .. "\"\n" end
    write(("%s/pkg%02d/file%04d.go"):format(p, i % 40, i), body)
  end
  for i = 1, 5 do write(("%s/big/blob%d.txt"):format(p, i), line:rep(math.floor(900000 / #line))) end
  write(p .. "/main.go", "package main\n")
  vim.system({ "git", "init", "-q", p }):wait()
  write(cfgdir .. "/config.toml", ('server = "%s"\ntheme = "dark"\n'):format(SERVER))
  -- Measure the event loop: a 2 ms timer records the longest gap between its ticks.
  local last, maxgap, gaps = vim.uv.hrtime(), 0, 0
  local timer = vim.uv.new_timer()
  timer:start(2, 2, function()
    local now = vim.uv.hrtime()
    local g = (now - last) / 1e6
    if g > maxgap then maxgap = g end
    if g > 50 then gaps = gaps + 1 end
    last = now
  end)
  local t0 = vim.uv.hrtime()
  start(p)
  local ok = waitfor(120000, function() return state() == "connected" or state() == "syncing" end)
  local scan_ms = (vim.uv.hrtime() - t0) / 1e6
  settled(120000)
  timer:stop()
  local S = sync.state()
  check("big: scanned and live", ok and S and S.scanned, state())
  check("big: 40 files held", #sync.held_list() == 40, #sync.held_list())
  check("big: never asked without a UI", not prompt.is_open())
  check("big: event loop never stalled (max gap < 100 ms)", maxgap < 100, maxgap)
  emit(("BIG: files=%d held=%d scan_ms=%.0f max_gap_ms=%.1f gaps_over_50ms=%d"):format(
    sync.count_keys(S.files), #sync.held_list(), scan_ms, maxgap, gaps))
  stop()
  vim.fn.writefile({ vim.json.encode(fails) }, out)
  vim.cmd("qa!")
  return
end

------------------------------------------------------------------------------------------------
-- The fixed scene for the landing page frame: no real run needed for the token values, only for
-- the text, which is the plugin's own (prompt.lines).
local oa, gh = token("openai"), token("github")
local p1 = project("demo", {
  ["main.go"] = "package main\n\nfunc main() {}\n",
  ["config.py"] = "import os\n\nOPENAI_API_KEY = \"" .. oa .. "\"\nDEBUG = False\n",
  ["deploy/release.sh"] = "#!/bin/sh\nset -e\nexport GITHUB_TOKEN=" .. gh .. "\n",
  ["README.md"] = "Set OPENAI_API_KEY=sk-... or <your key>. Example: ghp_xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx, AKIAIOSFODNN7EXAMPLE\n",
  [".env"] = "OPENAI_API_KEY=" .. token("openai") .. "\n",
  ["notes/todo.md"] = "slack " .. token("slack") .. "\n",
})

if mode == "frame" then
  start(p1)
  waitfor(10000, function() return prompt.is_open() end)
  local lines = prompt_lines() or {}
  vim.fn.writefile(lines, out .. ".frame")
  stop()
  vim.fn.writefile({ vim.json.encode(fails) }, out)
  vim.cmd("qa!")
  return
end

-- 1. The question: exact title, the list, nothing sent while it is open; Enter = the default =
--    "Go live without these files".
do
  local posts = session_posts()
  start(p1)
  check("ask: the question opens", waitfor(10000, function() return prompt.is_open() end))
  local lines = prompt_lines() or {}
  check("ask: exact title", lines[1] == "ARE YOU SURE YOU WANT TO GO LIVE?", lines[1])
  check("ask: heading", lines[3] == "These shared files look like they contain secrets:", lines[3])
  check("ask: config.py:3", vim.tbl_contains(lines, "  config.py:3  OpenAI API key"), lines)
  check("ask: deploy/release.sh:3", vim.tbl_contains(lines, "  deploy/release.sh:3  GitHub token"), lines)
  check("ask: only those two", #vim.tbl_filter(function(l) return l:match("^  [%w/._-]+:%d+  ") end, lines) == 2, lines)
  check("ask: choices in order", lines[#lines - 2]:find("1  Go live without these files", 1, true) and lines[#lines - 1]:find("2  Go live anyway", 1, true)
    and lines[#lines]:find("3  Cancel", 1, true), lines)
  check("ask: cursor on the safe default", vim.api.nvim_win_get_cursor(0)[1] == #lines - 2, vim.api.nvim_win_get_cursor(0))
  vim.wait(500)
  check("ask: nothing sent while asking (no session)", session_posts() == posts and sync.state().session == nil, session_posts() - posts)
  check("ask: statusline", cs.statusline() == "◌ asking", cs.statusline())
  local n0 = #notes
  press("<CR>")
  check("without: connected", settled(), { state(), sync.state() and sync.state().last_error })
  local S = sync.state()
  local sf = server_files()
  check("without: config.py and release.sh not on the server", sf["config.py"] == nil and sf["deploy/release.sh"] == nil and sf["main.go"] ~= nil, vim.tbl_keys(sf))
  check("without: README (placeholders) shared", sf["README.md"] ~= nil, vim.tbl_keys(sf))
  check("without: held list", #sync.held_list() == 2 and S.held["config.py"].sticky, sync.held_list())
  cs.print_status()
  local msgs = vim.fn.execute("messages")
  check("without: :Codeshow status says held back", msgs:find("held back: config.py (line 3: OpenAI API key)", 1, true)
    and msgs:find("deploy/release.sh (line 3: GitHub token)", 1, true), msgs)
  check("without: statusline", cs.statusline() == "● live ⚠ held 2", cs.statusline())
  -- held for the session: a rescan or a save does not bring them back
  sync.rescan()
  vim.wait(300)
  write(p1 .. "/config.py", "import os\n\nOPENAI_API_KEY = \"" .. oa .. "\"\nDEBUG = True\n")
  sync.file_written(p1 .. "/config.py")
  settled()
  check("without: still held after a save and a rescan", server_files()["config.py"] == nil and sync.state().held["config.py"], vim.tbl_keys(server_files()))
  check("without: no repeated notice", not noted("held back config.py", n0, true), vim.list_slice(notes, n0 + 1))
  -- :checkhealth lists it (no value)
  local text = checkhealth_text()
  check("health: held back listed", text:find("held back: config.py (line 3: OpenAI API key)", 1, true), text)
  check("health: secret check mode", text:find('secret_check = "ask"', 1, true), text)
  vim.cmd("bwipeout!")
  vim.cmd("edit " .. p1 .. "/main.go")

  -- 2. While live: a save gives main.go a NEW token → held back; viewers keep the version they
  --    had; the notice names file, line and kind, never the value. Then :Codeshow allow.
  local before = server_files()["main.go"]
  local aws = token("aws", true) -- allowed below, so it does reach the server
  local n1 = #notes
  write(p1 .. "/main.go", "package main\n\n// left in by mistake\nvar k = \"" .. aws .. "\"\n\nfunc main() {}\n")
  sync.file_written(p1 .. "/main.go")
  settled()
  check("live: notice", noted("codeshow: held back main.go: line 4 looks like an AWS access key ID. Viewers keep the version they had. :Codeshow allow main.go to share it anyway.", n1, true),
    vim.list_slice(notes, n1 + 1))
  check("live: viewers keep the safe version", server_files()["main.go"] == before, { server_files()["main.go"], before })
  check("live: statusline", cs.statusline() == "● live ⚠ held 3", cs.statusline())
  -- a new file with a token: held, never on the server at all
  write(p1 .. "/lib/keys.py", "SLACK = '" .. token("slack") .. "'\n")
  sync.file_written(p1 .. "/lib/keys.py")
  settled()
  vim.wait(300)
  check("live: new file with a token not on the server", server_files()["lib/keys.py"] == nil and sync.state().held["lib/keys.py"], vim.tbl_keys(server_files()))
  -- a rescan (files changed outside Neovim) does the same
  write(p1 .. "/lib/other.go", "package lib\nconst t = \"" .. token("gitlab") .. "\"\n")
  local n2 = #notes
  local done = false
  sync.rescan(function() done = true end)
  waitfor(5000, function() return done end)
  settled()
  check("rescan: held + notice", server_files()["lib/other.go"] == nil and noted("held back lib/other.go: line 2 looks like a GitLab token", n2, true), vim.list_slice(notes, n2 + 1))
  -- :Codeshow allow main.go → uploaded with the token, this session only
  local n3 = #notes
  vim.cmd("Codeshow allow main.go")
  settled()
  local sha = server_files()["main.go"]
  check("allow: uploaded", sha and sha ~= before and blob(sha):find("left in by mistake", 1, true), sha)
  check("allow: said so", noted("sharing main.go anyway, for this session: line 4 looks like an AWS access key ID", n3, true), vim.list_slice(notes, n3 + 1))
  -- moving the allowed line does not ask again; a second token does
  write(p1 .. "/main.go", "package main\n\n\n\n// left in by mistake\nvar k = \"" .. aws .. "\"\n\nfunc main() {}\n")
  sync.file_written(p1 .. "/main.go")
  settled()
  check("allow: moved line still allowed", server_files()["main.go"] ~= sha and not sync.state().held["main.go"], sync.held_list())
  write(p1 .. "/main.go", "package main\nvar k = \"" .. aws .. "\"\nvar g = \"" .. token("github") .. "\"\n")
  sync.file_written(p1 .. "/main.go")
  settled()
  check("allow: a new token is held again", sync.state().held["main.go"] ~= nil, sync.held_list())
  check("allow: the notice names only the new token", noted("held back main.go: line 3 looks like a GitHub token.", n3, true), vim.list_slice(notes, n3 + 1))
  -- the token removed → shared again (not a sticky hold)
  write(p1 .. "/main.go", "package main\n\nfunc main() {}\n")
  local n4 = #notes
  sync.file_written(p1 .. "/main.go")
  settled()
  check("released: shared again", sync.state().held["main.go"] == nil and noted("sharing main.go again", n4, true), sync.held_list())
  -- :Codeshow allow refuses files that are not held (an ignored or never-shared file stays home)
  local n5 = #notes
  pcall(vim.cmd, "Codeshow allow .env")
  check("allow: .env refused", noted("cannot allow .env", n5, true), vim.list_slice(notes, n5 + 1))
  pcall(vim.cmd, "Codeshow allow notes/todo.md")
  check("allow: unchosen file refused", noted("cannot allow notes/todo.md", n5, true), vim.list_slice(notes, n5 + 1))

  -- 3. :Codeshow share on a file with a token, while live → the same question (share wording).
  local tok_note = token("github")
  write(p1 .. "/notes/plan.md", "# plan\nci token " .. tok_note .. "\n")
  vim.cmd("Codeshow share " .. p1 .. "/notes/plan.md")
  check("share: asked", waitfor(10000, function() return prompt.is_open() end))
  local sl = prompt_lines() or {}
  check("share: same title and the file", sl[1] == "ARE YOU SURE YOU WANT TO GO LIVE?" and vim.tbl_contains(sl, "  notes/plan.md:2  GitHub token"), sl)
  check("share: share wording", sl[#sl - 2]:find("1  Share without these files", 1, true) ~= nil, sl)
  press("1")
  settled()
  vim.wait(300)
  check("share: held, not on the server", server_files()["notes/plan.md"] == nil and sync.state().held["notes/plan.md"], vim.tbl_keys(server_files()))
  -- Cancel undoes the share (config.toml back to not sharing it)
  local tok2 = token("aws")
  write(p1 .. "/notes/other.md", "key " .. tok2 .. "\n")
  local n6 = #notes
  vim.cmd("Codeshow share " .. p1 .. "/notes/other.md")
  check("share cancel: asked", waitfor(10000, function() return prompt.is_open() end))
  press("3")
  waitfor(5000, function() return noted("cancelled: not sharing", n6, true) ~= nil end)
  settled()
  vim.wait(300)
  check("share cancel: said so", noted("cancelled: not sharing", n6, true), vim.list_slice(notes, n6 + 1))
  check("share cancel: not shared, not held", server_files()["notes/other.md"] == nil and not sync.state().held["notes/other.md"]
    and not config.allowed(sync.state().rules, "notes/other.md"), sync.held_list())
  -- Merge of setup-ux: :Codeshow share on a new, unsaved file waits for its first :w, and then
  -- the same go-live question runs (a token in it is still caught).
  local tok3 = token("github")
  local prev_buf = vim.api.nvim_get_current_buf()
  vim.cmd("edit " .. p1 .. "/notes/fresh.md")
  vim.api.nvim_buf_set_lines(0, 0, -1, false, { "# fresh", "token " .. tok3 })
  local n7 = #notes
  vim.cmd("Codeshow share")
  check("new file: waits for :w", noted("fresh.md is new: it will be shared when you save it (:w)", n7, true), vim.list_slice(notes, n7 + 1))
  vim.cmd("silent write")
  check("new file: asked after :w", waitfor(10000, function() return prompt.is_open() end))
  local fl = prompt_lines() or {}
  check("new file: lists it", vim.tbl_contains(fl, "  notes/fresh.md:2  GitHub token"), fl)
  press("1")
  settled()
  vim.wait(300)
  check("new file: held, not on the server", server_files()["notes/fresh.md"] == nil and sync.state().held["notes/fresh.md"], vim.tbl_keys(server_files()))
  vim.cmd("Codeshow unshare " .. p1 .. "/notes/fresh.md")
  settled()
  vim.cmd("buffer " .. prev_buf)
  vim.cmd("bwipeout! " .. vim.fn.bufnr(p1 .. "/notes/fresh.md"))
  -- a new file without a token is simply shared on its first :w
  vim.cmd("edit " .. p1 .. "/notes/clean.md")
  vim.api.nvim_buf_set_lines(0, 0, -1, false, { "# clean" })
  vim.cmd("Codeshow share")
  vim.cmd("silent write")
  check("new clean file: shared on :w", waitfor(10000, function() return server_files()["notes/clean.md"] ~= nil end), vim.tbl_keys(server_files()))
  vim.cmd("Codeshow unshare " .. p1 .. "/notes/clean.md")
  settled()
  vim.cmd("buffer " .. prev_buf)
  vim.cmd("Codeshow unshare " .. p1 .. "/notes/plan.md")
  settled()
  os.remove(p1 .. "/lib/keys.py")
  os.remove(p1 .. "/lib/other.go")
  stop()
end

-- 4. "Go live anyway": uploaded; the choice is for this session only (the next start asks again).
do
  local p2 = project("anyway", {
    ["main.go"] = "package main\n",
    ["settings.py"] = "STRIPE = 'sk_live_" .. (function() local t = chars(AN, 30); all_tokens[#all_tokens + 1] = "sk_live_" .. t; emit("ALLOWED:sk_live_" .. t); return t end)() .. "'\n",
  })
  start(p2)
  check("anyway: asked", waitfor(10000, function() return prompt.is_open() end))
  press("2")
  check("anyway: connected", settled(), state())
  check("anyway: on the server", server_files()["settings.py"] ~= nil, vim.tbl_keys(server_files()))
  stop()
  start(p2)
  check("anyway: asked again next session", waitfor(10000, function() return prompt.is_open() end))
  press("<Esc>")
  stop()
end

-- 5. Cancel (3, Esc, :Codeshow stop while asking): nothing is sent, no session.
for _, how in ipairs({ "3", "<Esc>", "stop" }) do
  local posts, n0 = session_posts(), #notes
  start(p1)
  waitfor(10000, function() return prompt.is_open() end)
  if how == "stop" then vim.cmd("Codeshow stop") else press(how) end
  waitfor(3000, function() return sync.state() == nil end)
  vim.wait(300)
  check("cancel (" .. how .. "): not live", sync.state() == nil and not prompt.is_open(), state())
  check("cancel (" .. how .. "): no session created", session_posts() == posts, session_posts() - posts)
  check("cancel (" .. how .. "): said so", noted("not live: cancelled, nothing was sent", n0, true), vim.list_slice(notes, n0 + 1))
end

-- 5b. :Codeshow start --throwaway goes through the same question; "without" holds the files.
do
  local posts = session_posts()
  if configs[p1] then write(cfgdir .. "/config.toml", configs[p1]) end
  config.setup(base_opts)
  vim.cmd("edit " .. p1 .. "/main.go")
  vim.cmd("Codeshow start --throwaway")
  check("throwaway: asked", waitfor(10000, function() return prompt.is_open() end))
  check("throwaway: exact title", prompt_lines()[1] == "ARE YOU SURE YOU WANT TO GO LIVE?", prompt_lines()[1])
  check("throwaway: nothing sent while asking", session_posts() == posts, session_posts() - posts)
  press("<CR>")
  check("throwaway: connected", settled(), state())
  check("throwaway: is a throwaway session", sync.state() and sync.state().throwaway == true, sync.state() and sync.state().throwaway)
  check("throwaway: held, not on the server", server_files()["config.py"] == nil and #sync.held_list() == 2, sync.held_list())
  stop()
end

-- 6. No UI attached (headless, --embed without a UI): never asked, held back, and said so.
do
  ui = false
  local n0 = #notes
  start(p1)
  check("no UI: connected without asking", settled() and not prompt.is_open(), state())
  check("no UI: held", server_files()["config.py"] == nil and #sync.held_list() == 2, sync.held_list())
  check("no UI: notice", noted("held back 2 files that look like they contain secrets (not uploaded): config.py:3 OpenAI API key, deploy/release.sh:3 GitHub token. :Codeshow allow <file> shares one anyway.", n0, true),
    vim.list_slice(notes, n0 + 1))
  stop()
  ui = true
end

-- 7. secret_check = "hold" (with a UI): never asked, held. config.toml secret_check = "hold" too.
do
  start(p1, { secret_check = "hold" })
  check("hold: no question", settled() and not prompt.is_open(), state())
  check("hold: held", server_files()["config.py"] == nil and #sync.held_list() == 2, sync.held_list())
  stop()
  local p3 = project("holdtoml", { ["main.go"] = "package main\n", ["k.txt"] = token("aws") .. "\n" }, 'secret_check = "hold"\n')
  start(p3)
  check("hold (config.toml): no question, held", settled() and not prompt.is_open() and #sync.held_list() == 1, sync.held_list())
  stop()
end

-- 8. secret_check = "off" (explicit): no check, as before.
do
  local p4 = project("off", { ["main.go"] = "package main\n", ["ci.yml"] = "token: glpat-" .. (function() local t = chars(AN, 20); all_tokens[#all_tokens + 1] = "glpat-" .. t; emit("ALLOWED:glpat-" .. t); return t end)() .. "\n" })
  start(p4, { secret_check = "off" })
  check("off: no question", settled() and not prompt.is_open(), state())
  check("off: uploaded", server_files()["ci.yml"] ~= nil and #sync.held_list() == 0, vim.tbl_keys(server_files()))
  cs.print_status()
  check("off: status says so", vim.fn.execute("messages"):find('secret_check = "off"', 1, true), "")
  stop()
end

-- 8b. Symlinked project path (D155): config.toml names the project through a symlink, Neovim
--     opens the real path. The `only` limits hold, and :Codeshow share adds no second [[project]].
do
  local real = home .. "/src/linked"
  for rel, body in pairs({ ["main.go"] = "package main\n", ["src/a.go"] = "package src\n", ["docs/d.md"] = "# d\n", ["notes.md"] = "n\n" }) do
    write(real .. "/" .. rel, body)
  end
  vim.system({ "git", "init", "-q", real }):wait()
  vim.uv.fs_symlink(home .. "/src", home .. "/srclink", { dir = true })
  local via = home .. "/srclink/linked"
  configs[real] = ('server = "%s"\ntheme = "dark"\n[[project]]\npath = "%s"\nonly = ["src", "main.go"]\nexclude = []\nshare = []\nauto_start = false\n'):format(SERVER, via)
  start(real)
  check("symlink: connected", settled(), state())
  local sf = server_files()
  check("symlink: only limits kept", sf["src/a.go"] ~= nil and sf["main.go"] ~= nil and sf["notes.md"] == nil and sf["docs/d.md"] == nil, vim.tbl_keys(sf))
  vim.cmd("Codeshow share " .. real .. "/docs/d.md")
  waitfor(5000, function() return server_files()["docs/d.md"] ~= nil end)
  check("symlink: share works", server_files()["docs/d.md"] ~= nil, vim.tbl_keys(server_files()))
  local toml = table.concat(vim.fn.readfile(cfgdir .. "/config.toml"), "\n")
  local _, nproj = toml:gsub("%[%[project%]%]", "")
  check("symlink: no duplicate [[project]]", nproj == 1, toml)
  check("symlink: only limits still in config.toml", toml:find('"src"', 1, true) ~= nil, toml)
  stop()
end

-- 8c. Review: a file that leaves the share group while a request is in flight is never
--     uploaded. Here the /blobs/missing answer is slow; meanwhile the streamer writes a token
--     into a.py and unshares it. Its bytes must not be sent (not even as an unnamed blob).
do
  local p5 = project("race", { ["main.go"] = "package main\n", ["a.py"] = "print('hi')\n" })
  local http = require("codeshow.http")
  local real_request = http.request
  local raced = false
  http.request = function(req, cb)
    if not raced and req.url:find("/api/v1/blobs/missing$") then
      raced = true
      return real_request(req, function(res)
        write(p5 .. "/a.py", "KEY = '" .. token("github") .. "'\n")
        vim.cmd("Codeshow unshare " .. p5 .. "/a.py")
        local t = vim.uv.new_timer()
        t:start(10, 10, vim.schedule_wrap(function()
          if not sync.state().files["a.py"] then
            t:stop(); t:close()
            cb(res)
          end
        end))
      end)
    end
    return real_request(req, cb)
  end
  start(p5)
  check("race: connected", settled(), state())
  http.request = real_request
  check("race: the slow answer was raced", raced)
  check("race: a.py not shown", server_files()["a.py"] == nil, vim.tbl_keys(server_files()))
  stop()
end

-- 8d. Review: keys typed just before the question appears (a streamer mid-command) do not
--     answer it; Enter after that is still the safe default.
do
  prompt.GRACE_MS = 400
  start(p1)
  check("grace: asked", waitfor(10000, function() return prompt.is_open() end))
  press("2")
  vim.wait(50)
  check("grace: an early 2 is ignored", prompt.is_open())
  vim.wait(450)
  press("<CR>")
  check("grace: Enter = without", settled() and server_files()["config.py"] == nil and #sync.held_list() == 2, sync.held_list())
  stop()
  prompt.GRACE_MS = 0
end

-- 8e. Review: :Codeshow stop while the :Codeshow share question is open (live) stops the
--     stream; it does not only close the question.
do
  local p6 = project("stopshare", { ["main.go"] = "package main\n" })
  start(p6)
  check("stop-share: live", settled(), state())
  write(p6 .. "/notes/k.md", "k " .. token("gitlab") .. "\n")
  vim.cmd("Codeshow share " .. p6 .. "/notes/k.md")
  check("stop-share: asked", waitfor(10000, function() return prompt.is_open() end))
  vim.cmd("Codeshow stop")
  check("stop-share: ended", waitfor(10000, function() return state() == "ended" end), state())
  check("stop-share: question closed", not prompt.is_open())
  sync.discard()
end

-- 9. Never a value: notifications, :messages, argv, status.
local msgs = vim.fn.execute("messages")
for _, t in ipairs(all_tokens) do
  local mid = t:sub(-12)
  if msgs:find(mid, 1, true) then check(":messages carries no token", false, "a token in :messages") break end
  for _, n in ipairs(notes) do
    if n.msg:find(mid, 1, true) then check("notifications carry no token", false, "a token in a notification") break end
  end
  for _, a in ipairs(spawned) do
    if a:find(mid, 1, true) then check("argv carries no token", false, "a token in argv") break end
  end
end
emit("MESSAGES-BEGIN")
emit(msgs)
emit("MESSAGES-END")
emit("PASSES:" .. passes)
vim.fn.writefile({ vim.json.encode(fails) }, out)
vim.cmd("qa!")
