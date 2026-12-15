-- Plugin regression checks from the review, run by plugin_test.go in a headless Neovim
-- (`nvim --headless --clean -l review.lua <repo> <scratch> <out>`). The HTTP layer is stubbed:
-- every request is recorded and answered like a minimal server, so nothing leaves the process.
local repo, tmp, out = arg[1], arg[2], arg[3]
vim.opt.rtp:prepend(repo)
local fails = {}
local function check(name, ok, detail)
  if not ok then fails[#fails + 1] = name .. (detail and (": " .. vim.inspect(detail)) or "") end
end
local function write(p, s)
  vim.fn.mkdir(vim.fs.dirname(p), "p")
  local f = assert(io.open(p, "wb")); f:write(s); f:close()
end
local function sh(cmd) return vim.system(cmd, { text = true }):wait() end
local function waitfor(ms, cond) return vim.wait(ms, cond, 10) end

local cs = require("codeshow")
local config = require("codeshow.config")
local scan = require("codeshow.scan")
local http = require("codeshow.http")

-- 1. Never share the home folder, a folder above it, or a filesystem root.
check("home refused", cs.unsafe_root(vim.uv.os_homedir()) ~= nil)
check("root refused", cs.unsafe_root("/") ~= nil)
check("above home refused", cs.unsafe_root(vim.fs.dirname(vim.uv.os_homedir())) ~= nil)
check("project allowed", cs.unsafe_root(tmp) == nil, cs.unsafe_root(tmp))

-- 2. The codeshow key file is never shared, even inside a walked (non-git) project.
local plain = tmp .. "/plain"
write(plain .. "/main.go", "package main\n")
write(plain .. "/cfg/codeshow/key", "cs_live_secretsecret\n")
write(plain .. "/.zsh_history", "export TOKEN=x\n")
config.setup({ key_file = plain .. "/cfg/codeshow/key" })
local files, excluded
scan.scan(plain, function(f, e) files, excluded = f, e end)
waitfor(5000, function() return files ~= nil or excluded ~= nil end)
check("plain scan ran", files ~= nil, excluded)
check("key file not shared", files and files["cfg/codeshow/key"] == nil, files and vim.tbl_keys(files))
check("history not shared", files and files[".zsh_history"] == nil)
check("main.go shared", files and files["main.go"] ~= nil)

-- 3. A git repository that git cannot list is not walked (that would ignore .gitignore).
local gitp = tmp .. "/gitp"
write(gitp .. "/.gitignore", "local_settings.py\n")
write(gitp .. "/local_settings.py", "DB_PASS=hunter2\n")
write(gitp .. "/app.py", "print(1)\n")
sh({ "git", "init", "-q", gitp })
vim.env.GIT_DIR = "/nonexistent-codeshow"
local f3, e3, done3
scan.scan(gitp, function(f, e) f3, e3, done3 = f, e, true end)
waitfor(5000, function() return done3 end)
check("broken git: no walk", f3 == nil and type(e3) == "string", f3 and vim.tbl_keys(f3))
-- 4. ...and a failing check-ignore (submodule, symlink, broken git) means "do not share".
local ign
scan.git_ignored(gitp, "new_secret.json", function(i) ign = i end)
waitfor(5000, function() return ign ~= nil end)
check("check-ignore failure => not shared", ign == true, ign)
vim.env.GIT_DIR = nil
local ign2
scan.git_ignored(gitp, "app.py", function(i) ign2 = i end)
waitfor(5000, function() return ign2 ~= nil end)
check("tracked-able file is shareable", ign2 == false, ign2)

-- 5. A file reached through a symlinked folder that leads outside the project is not shared.
write(tmp .. "/outside/config", "OUTSIDE_SECRET=1\n")
vim.uv.fs_symlink(tmp .. "/outside", plain .. "/linked", { dir = true })
local entry, why = scan.read(plain, "linked/config")
check("symlinked folder escape refused", entry == nil, why)

-- 6/7. Cursor never names a just-excluded file; stop after an error still freezes.
local reqs = {}
local srv = { quota = false }
http.request = function(o, cb)
  reqs[#reqs + 1] = { method = o.method, url = o.url, json = o.json }
  local res = { status = 200, body = {} }
  if o.url:match("/api/v1/sessions$") then
    res = { status = 201, body = { id = "abcdefghijklmnopqrstuvwxyz", link = "http://x/#live=abc" } }
  elseif o.url:match("/blobs/missing$") then
    res = { status = 200, body = { missing = (o.json and o.json.hashes) or {} } }
  elseif o.url:match("/blobs$") then
    res = srv.quota and { status = 413, body = { error = "storage quota exceeded" } } or { status = 200, body = { stored = 1 } }
  elseif o.url:match("/manifest$") then
    res = { status = 200, body = { manifest = string.rep("a", 64), seq = 1 } }
  elseif o.url:match("/end$") then
    res = { status = 200, body = { final = string.rep("f", 64), link = "http://x/#s=fff" } }
  end
  vim.defer_fn(function() cb(res) end, 30)
end
local sync = require("codeshow.sync")
config.setup({ server = "http://127.0.0.1:1", key = "cs_live_x", key_file = tmp .. "/nokey", cursor_debounce = 0 })
sync.start(plain, "t", "cs_live_x")
waitfor(5000, function() local s = sync.state(); return s and s.state == "connected" end)
check("connected", sync.state() and sync.state().state == "connected", sync.state() and sync.state().state)
sync.set_cursor({ file = "main.go", line = 1 })
write(plain .. "/main.go", "-----BEGIN EC PRIVATE KEY-----\nabc\n")
sync.file_written(plain .. "/main.go")
waitfor(3000, function() local s = sync.state(); return s.state == "connected" and not s.busy end)
local last_cursor
for _, r in ipairs(reqs) do
  if r.url:match("/cursor$") then last_cursor = r.json end
end
check("last cursor does not name the excluded file", not (type(last_cursor) == "table" and last_cursor.file == "main.go"), last_cursor)

srv.quota = true
write(plain .. "/new.txt", "new\n")
sync.file_written(plain .. "/new.txt")
waitfor(3000, function() return sync.state().state == "error" end)
check("quota error", sync.state().state == "error", sync.state().state)
sync.stop()
waitfor(3000, function() return sync.state().state == "ended" end)
check("stop after error freezes", sync.state().state == "ended", { sync.state().state, sync.state().last_error })

vim.fn.writefile({ vim.json.encode(fails) }, out)
vim.cmd("qa!")
