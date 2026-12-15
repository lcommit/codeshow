-- Listing and hashing the project without blocking the editor: `git ls-files` runs as a
-- separate process, and files are read and hashed in small time slices on the main loop.
local exclude = require("codeshow.exclude")
local config = require("codeshow.config")
local secrets = require("codeshow.secrets")

local M = {}

local SLICE_NS = 8 * 1e6 -- work at most ~8 ms per tick, then yield to the editor

---Find the project root for a path: the enclosing git work tree, else the folder itself.
function M.find_root(dir)
  dir = vim.fs.normalize(vim.fn.fnamemodify(dir, ":p"))
  local git = vim.fs.root(dir, ".git")
  return git and vim.fs.normalize(git) or (dir:gsub("/$", ""))
end

---Is root inside a git work tree (a .git folder or file here or above)?
function M.in_git(root)
  return vim.fs.root(root, ".git") ~= nil
end

---Run git without ever raising (vim.system throws when the program is missing).
local function git(args, opts, on_exit)
  local okk, err = pcall(vim.system, args, opts, on_exit)
  if not okk then
    on_exit({ code = -1, stdout = "", stderr = tostring(err) })
  end
end

---List candidate paths (relative, '/'-separated). cb(paths, is_git) on the main loop, or
---cb(nil, err) when the folder is a git repository but git cannot list it: walking it instead
---would ignore .gitignore and share ignored files.
function M.list(root, cb)
  git({ "git", "-C", root, "ls-files", "-z", "--cached", "--others", "--exclude-standard" },
    { text = false }, function(r)
      vim.schedule(function()
        if r.code == 0 then
          local paths, seen = {}, {}
          for p in (r.stdout or ""):gmatch("([^%z]+)") do
            if not seen[p] then
              seen[p] = true
              paths[#paths + 1] = p
            end
          end
          cb(paths, true)
        elseif M.in_git(root) then
          local why = vim.trim(tostring(r.stderr or "")):gsub("\n.*", "")
          cb(nil, "this is a git repository but `git ls-files` failed, so .gitignore cannot be honoured"
            .. (why ~= "" and (": " .. why) or ""))
        else
          M.walk(root, function(paths)
            cb(paths, false)
          end)
        end
      end)
    end)
end

---Walk a non-git folder (no .gitignore to ask), skipping excluded and build folders.
function M.walk(root, cb)
  local skip = {}
  for _, d in ipairs(exclude.dirs) do
    skip[d] = true
  end
  for _, d in ipairs(exclude.walk_skip) do
    skip[d] = true
  end
  local paths = {}
  local co = coroutine.wrap(function()
    local n = 0
    for name, typ in vim.fs.dir(root, {
      depth = 64,
      skip = function(dir)
        return not skip[vim.fs.basename(dir):lower()]
      end,
    }) do
      if typ == "file" or typ == "link" then
        paths[#paths + 1] = name
      end
      n = n + 1
      if n % 500 == 0 then
        coroutine.yield(false)
      end
    end
    return true
  end)
  local function step()
    if co() then
      cb(paths)
    else
      vim.defer_fn(step, 1) -- a timer, not vim.schedule: lets input and timers in between
    end
  end
  step()
end

local cache = {} -- abs path -> { mtime_sec, mtime_nsec, size, sha, hits, fps }

local function entry_for(sha, size, hits, fps)
  local e = { sha = sha, size = size }
  if hits and #hits > 0 then
    e.hits, e.fps = hits, fps -- line + rule name, and fingerprints (memory only); never values
  end
  return e
end

---Read and classify one file. Returns entry {sha, size[, hits, fps]} or nil, reason. hits: what
---looks like a token in it (codeshow.secrets), computed from the same bytes as sha.
---@return table|nil, string|nil, string|nil data
function M.read(root, rel)
  local o = config.options
  local why = exclude.path(rel, o.exclude)
  if why then
    return nil, why
  end
  local abs = root .. "/" .. rel
  if M.is_key_file(abs) then
    return nil, "codeshow key file"
  end
  local st = vim.uv.fs_lstat(abs)
  if not st then
    return nil, "missing"
  end
  if st.type == "link" then
    return nil, "symlink"
  end
  if st.type ~= "file" then
    return nil, st.type
  end
  -- A symlinked folder on the way could lead outside the project (fs_lstat only sees the last part).
  if not M.inside(root, abs) then
    return nil, "outside the project (symlinked folder)"
  end
  if st.size > o.max_file_size then
    return nil, "larger than " .. o.max_file_size .. " bytes"
  end
  local c = cache[abs]
  if c and c[1] == st.mtime.sec and c[2] == st.mtime.nsec and c[3] == st.size then
    return entry_for(c[4], st.size, c[5], c[6])
  end
  local f = io.open(abs, "rb")
  if not f then
    return nil, "unreadable"
  end
  local data = f:read("*a") or ""
  f:close()
  if #data > o.max_file_size then
    return nil, "larger than " .. o.max_file_size .. " bytes"
  end
  local bad = exclude.content(data)
  if bad then
    return nil, bad
  end
  local sha = vim.fn.sha256(data)
  local hits, fps = secrets.scan(data, true)
  cache[abs] = { st.mtime.sec, st.mtime.nsec, st.size, sha, hits, fps }
  return entry_for(sha, #data, hits, fps), nil, data
end

local function real(p)
  local r = vim.uv.fs_realpath(p)
  return r and vim.fs.normalize(r) or nil
end

local real_roots = {}

---Does abs really live under root (symlinks resolved)?
function M.inside(root, abs)
  local rr = real_roots[root]
  if not rr then
    rr = real(root) or vim.fs.normalize(root)
    real_roots[root] = rr
  end
  local ra = real(abs)
  if not ra then
    return false
  end
  if vim.fn.has("win32") == 1 or vim.fn.has("mac") == 1 then -- case-insensitive by default
    rr, ra = rr:lower(), ra:lower()
  end
  return ra:sub(1, #rr + 1) == rr .. "/"
end

---Is abs the codeshow key file itself? (It is named "key", which no secret pattern catches.)
function M.is_key_file(abs)
  local kf = real(config.key_file())
  return kf ~= nil and real(abs) == kf
end

---Read the bytes of a shared file again for upload; returns data, sha or nil.
function M.read_for_upload(root, rel)
  local entry, why, data = M.read(root, rel)
  if not entry then
    return nil, why
  end
  if not data then
    local f = io.open(root .. "/" .. rel, "rb")
    if not f then
      return nil, "unreadable"
    end
    data = f:read("*a") or ""
    f:close()
    local sha = vim.fn.sha256(data)
    if sha ~= entry.sha or exclude.content(data) then
      cache[root .. "/" .. rel] = nil
      return M.read_for_upload(root, rel)
    end
  end
  return data, entry.sha
end

---Classify every path in time slices. cb(files, excluded) where files[rel] = {sha,size} and
---excluded = { {path, reason}, ... }.
function M.classify(root, paths, cb)
  local files, excluded = {}, {}
  local i = 1
  local function step()
    local t0 = vim.uv.hrtime()
    while i <= #paths do
      local rel = paths[i]
      i = i + 1
      local entry, why = M.read(root, rel)
      if entry then
        files[rel] = entry
      elseif why ~= "missing" and why ~= "directory" then
        excluded[#excluded + 1] = { rel, why }
      end
      if vim.uv.hrtime() - t0 > SLICE_NS then
        vim.defer_fn(step, 1) -- a timer, not vim.schedule: a chain of scheduled callbacks starves input
        return
      end
    end
    cb(files, excluded)
  end
  step()
end

---Full scan: list + classify. cb(files, excluded, is_git), or cb(nil, err).
function M.scan(root, cb)
  M.list(root, function(paths, is_git)
    if not paths then
      return cb(nil, is_git)
    end
    M.classify(root, paths, function(files, excluded)
      cb(files, excluded, is_git)
    end)
  end)
end

---Is rel ignored by git? cb(boolean). Only a definite "not ignored" (exit 1) shares a file
---inside a git repository; any git failure (inside a submodule, beyond a symlink, git missing)
---means "do not share". Outside git nothing is ignored.
function M.git_ignored(root, rel, cb)
  local repo = M.in_git(root)
  git({ "git", "-C", root, "check-ignore", "-q", "--", rel }, {}, function(r)
    vim.schedule(function()
      if not repo then
        cb(false)
      else
        cb(r.code ~= 1)
      end
    end)
  end)
end

function M.clear_cache()
  cache = {}
end

return M
