local M = {}

M.defaults = {
  -- Base URL of a codeshow server, e.g. "https://codeshow.example.com" (required).
  server = nil,
  -- API key: a string, or a function returning one. If nil: $CODESHOW_KEY, then key_file.
  key = nil,
  -- Default: $XDG_CONFIG_HOME/codeshow/key, ~/.config/codeshow/key (%APPDATA%\codeshow\key on Windows).
  key_file = nil,
  -- Session title shown to viewers. Default: the project folder name.
  title = nil,
  -- Extra exclusion patterns on top of the built-in ones ("*.sqlite", "private/*", ...).
  exclude = {},
  -- Files larger than this are never shared (bytes).
  max_file_size = 1024 * 1024,
  -- Re-list the project this often (ms) to pick up files changed outside Neovim; 0 = off.
  rescan_interval = 15000,
  -- Debounce for cursor/scroll updates sent over curl (ms). With the codeshow program installed,
  -- the cursor goes through `codeshow agent` instead, at up to 20 updates per second.
  cursor_debounce = 250,
  -- Live typing: viewers see your unsaved changes in shared files as you type (through
  -- `codeshow agent`, checked for secrets first). false: only saved files are shared.
  -- :Codeshow typing on|off switches it for this Neovim.
  live_typing = true,
  -- Per-request timeout (seconds). Requests never block the editor; this bounds retries.
  timeout = 20,
  -- Longest wait between retries while the server is unreachable (ms). After an outage the
  -- plugin catches up within about this long of the server coming back.
  max_backoff = 10000,
  -- curl executable.
  curl = "curl",
  -- Copy the link to the clipboard on :Codeshow start.
  copy_link_on_start = true,
  -- The codeshow program (reads ~/.config/codeshow/config.toml for the plugin, runs setup).
  -- Default: "codeshow" on $PATH, else the one installed next to this plugin (Homebrew/.deb/.rpm).
  binary = nil,
  -- Read server and projects from config.toml (written by `codeshow setup`). Options passed to
  -- setup() override it.
  use_config_file = true,
  -- How often (ms) to check for screen capture, only while Neovim is in a project with
  -- auto_start = true and not sharing yet. 0 = never.
  capture_interval = 15000,
  -- One-line hint when you open a file that is not shared while live.
  private_hint = true,
  -- Keep a snapshot after the stream? false: every session is a throwaway session, deleted
  -- from the server when you stop. nil: keep_snapshot from config.toml (the project's, else
  -- the global one; default true).
  keep_snapshot = nil,
  -- A file you share looks like it contains a token (API key, access token): "ask" before it
  -- goes live (no UI attached: held back, as "hold"), "hold" (never uploaded, no question), or
  -- "off" (no check). nil: secret_check from config.toml (default "ask").
  secret_check = nil,
}

M.options = vim.deepcopy(M.defaults)

M.user_opts = {}

function M.setup(opts)
  M.user_opts = opts or {}
  M.options = vim.tbl_deep_extend("force", vim.deepcopy(M.defaults), opts or {})
  M.file = nil
  return M.options
end

-- Settings file (config.toml via `codeshow config --json`) ------------------------------------

---Path of this plugin's root folder.
local function plugin_root()
  local src = debug.getinfo(1, "S").source:sub(2)
  return vim.fs.dirname(vim.fs.dirname(vim.fs.dirname(vim.fs.normalize(src))))
end

---The codeshow executable, or nil.
function M.binary()
  local b = M.options.binary
  if b and b ~= "" then
    return vim.fn.executable(b) == 1 and b or nil
  end
  if vim.fn.executable("codeshow") == 1 then
    return "codeshow"
  end
  -- Installed by a package: <prefix>/share/nvim/site/pack/codeshow/start/codeshow → <prefix>/bin.
  local root = plugin_root()
  local prefix = root:match("^(.*)/share/nvim/site/pack/[^/]+/start/[^/]+$")
  if prefix then
    local cand = prefix .. "/bin/codeshow"
    if vim.fn.executable(cand) == 1 then
      return cand
    end
  end
  return nil
end

M.file = nil       -- decoded `codeshow config --json`, or false when unavailable
M.file_error = nil -- why it is unavailable

---Load (or reload) config.toml through the binary. Returns the table or nil.
function M.load_file(force)
  if M.file ~= nil and not force then
    return M.file or nil
  end
  M.file, M.file_error = false, nil
  if not M.options.use_config_file then
    M.file_error = "use_config_file = false"
    return nil
  end
  local bin = M.binary()
  if not bin then
    M.file_error = "the codeshow program is not installed, so config.toml cannot be read (install it, or pass server = … to setup())"
    return nil
  end
  local ok, res = pcall(function()
    return vim.system({ bin, "config", "--json" }, { text = true }):wait(5000)
  end)
  if not ok or not res or res.code ~= 0 then
    M.file_error = "`codeshow config --json` failed: " .. vim.trim(ok and res and (res.stderr or "") or tostring(res))
    return nil
  end
  local okj, data = pcall(vim.json.decode, res.stdout or "", { luanil = { object = true, array = true } })
  if not okj or type(data) ~= "table" then
    M.file_error = "`codeshow config --json` printed something unexpected"
    return nil
  end
  data.projects = data.projects or {}
  M.file = data
  return data
end

---Load config.toml without blocking (startup): cb(data or nil) on the main loop.
function M.load_file_async(cb)
  if M.file ~= nil then
    return cb(M.file or nil)
  end
  local bin = M.options.use_config_file and M.binary()
  if not bin then
    return cb(M.load_file())
  end
  local ok = pcall(vim.system, { bin, "config", "--json" }, { text = true }, function(r)
    vim.schedule(function()
      if M.file ~= nil then
        return cb(M.file or nil)
      end
      local okj, data = pcall(vim.json.decode, r.stdout or "", { luanil = { object = true, array = true } })
      if r.code == 0 and okj and type(data) == "table" then
        data.projects = data.projects or {}
        M.file = data
      end
      cb(M.load_file())
    end)
  end)
  if not ok then
    cb(M.load_file())
  end
end

---Is there a usable setup (a server from opts, env or the file)?
function M.configured()
  return M.server() ~= nil
end

local function realdir(p)
  local r = vim.uv.fs_realpath(p)
  return vim.fs.normalize(r or p):gsub("/$", "")
end

local function within(root, abs)
  local function n(x)
    if vim.fn.has("mac") == 1 or vim.fn.has("win32") == 1 then
      return x:lower()
    end
    return x
  end
  root, abs = n(root), n(abs)
  return abs == root or abs:sub(1, #root + 1) == root .. "/"
end
M.within = within

---The configured project containing path (deepest), or nil.
function M.project_for(path)
  local f = M.load_file()
  if not f or not path or path == "" then
    return nil
  end
  local abs = realdir(path)
  local best
  for _, p in ipairs(f.projects) do
    local root = realdir(p.path)
    if within(root, abs) and (not best or #root > #best.root) then
      best = { root = root, only = p.only or {}, exclude = p.exclude or {}, share = p.share or {}, auto_start = p.auto_start == true,
        keep_snapshot = p.keep_snapshot }
    end
  end
  return best
end

---Keep a snapshot after the stream, for sessions sharing dir? setup({ keep_snapshot }) wins,
---then the project's keep_snapshot in config.toml, then the global one (default true).
function M.keep_snapshot(dir)
  if M.options.keep_snapshot ~= nil then
    return M.options.keep_snapshot ~= false
  end
  local proj = dir and M.project_for(dir)
  if proj and proj.keep_snapshot ~= nil then
    return proj.keep_snapshot ~= false
  end
  local f = M.load_file()
  if f and f.keep_snapshot ~= nil then
    return f.keep_snapshot ~= false
  end
  return true
end

---The rules for sharing the folder dir, whatever the configured projects' roots are:
--- * a project containing dir (the deepest) applies with dir's path inside it as a prefix;
--- * projects configured *inside* dir apply to their own files (the deepest one decides, as in
---   `codeshow config share`).
---Returns nil when no configured project touches dir (everything not excluded is shared).
function M.rules_for(dir)
  local f = M.load_file()
  if not f or not dir or dir == "" then
    return nil
  end
  local root = realdir(dir)
  local rules
  local base = M.project_for(root)
  if base then
    rules = base
    if base.root ~= root then
      rules.prefix = root:sub(#base.root + 2)
    end
  end
  local nested = {}
  for _, p in ipairs(f.projects) do
    local pr = realdir(p.path)
    if pr ~= root and within(root, pr) then
      nested[#nested + 1] = {
        prefix = pr:sub(#root + 2),
        rules = { root = pr, only = p.only or {}, exclude = p.exclude or {}, share = p.share or {} },
      }
    end
  end
  if #nested > 0 then
    table.sort(nested, function(a, b)
      return #a.prefix > #b.prefix
    end)
    rules = rules or { root = root, only = {}, exclude = {}, share = {} }
    rules.nested = nested
  end
  return rules
end

---Same rule as Project.Allowed in internal/userconfig: the most specific `share`/`exclude`
---entry decides; else `only` (if set); else shared. rel is relative to the shared folder;
---rules from rules_for() may carry a prefix and nested projects.
function M.allowed(rules, rel)
  if not rules then
    return true
  end
  for _, n in ipairs(rules.nested or {}) do
    if rel == n.prefix or rel:sub(1, #n.prefix + 1) == n.prefix .. "/" then
      if rel == n.prefix then
        return true -- the folder itself; its files are decided one by one
      end
      return M.allowed(n.rules, rel:sub(#n.prefix + 2))
    end
  end
  if rules.prefix and rules.prefix ~= "" then
    rel = rules.prefix .. "/" .. rel
  end
  local function under(r, e)
    return r == e or r:sub(1, #e + 1) == e .. "/"
  end
  local function list(l)
    return type(l) == "table" and l or {}
  end
  local function longest(l)
    local best = -1
    for _, e in ipairs(list(l)) do
      if under(rel, e) and #e > best then
        best = #e
      end
    end
    return best
  end
  local s, x = longest(rules.share), longest(rules.exclude)
  if s >= 0 or x >= 0 then
    return s >= x
  end
  if #list(rules.only) > 0 then
    for _, e in ipairs(rules.only) do
      if under(rel, e) then
        return true
      end
    end
    return false
  end
  return true
end

local is_win = vim.fn.has("win32") == 1

function M.default_key_file()
  local base = vim.env.XDG_CONFIG_HOME
  if (base == nil or base == "") and is_win and vim.env.APPDATA then
    base = vim.env.APPDATA
  end
  if base == nil or base == "" then
    base = vim.fs.joinpath(vim.uv.os_homedir() or "~", ".config")
  end
  return vim.fs.joinpath(base, "codeshow", "key")
end

function M.key_file()
  return vim.fs.normalize(M.options.key_file or M.default_key_file())
end

---Resolve the API key. Returns key, source ("opts"|"env"|"file"), and a warning (or nil).
---@return string|nil, string|nil, string|nil
function M.resolve_key()
  local k = M.options.key
  if type(k) == "function" then
    local ok, v = pcall(k)
    if ok and type(v) == "string" and v ~= "" then
      return vim.trim(v), "opts"
    end
    return nil, nil, "opts.key function did not return a key"
  elseif type(k) == "string" and k ~= "" then
    return vim.trim(k), "opts"
  end
  if vim.env.CODESHOW_KEY and vim.env.CODESHOW_KEY ~= "" then
    return vim.trim(vim.env.CODESHOW_KEY), "env"
  end
  local path = M.key_file()
  local stat = vim.uv.fs_stat(path)
  if not stat then
    return nil, nil, nil
  end
  local warn
  if not is_win and bit.band(stat.mode, 63) ~= 0 then -- 0o077: group/other bits
    warn = ("%s is readable by other users; run: chmod 600 %s"):format(path, path)
  end
  local f = io.open(path, "rb")
  if not f then
    return nil, nil, "cannot read " .. path
  end
  local v = vim.trim(f:read("*a") or "")
  f:close()
  if v == "" then
    return nil, nil, path .. " is empty"
  end
  return v, "file", warn
end

---Safe display form of a key: its recognisable prefix only.
function M.key_hint(key)
  if not key then
    return "(none)"
  end
  return key:sub(1, 14) .. "…"
end

---"ask" | "hold" | "off": setup({ secret_check }), else config.toml, else "ask". Anything else
---is "ask" (the safe default; "off" must be said explicitly).
function M.secret_check()
  local v = M.options.secret_check
  if v == nil then
    local f = M.load_file()
    v = f and f.secret_check or nil
  end
  if v == "hold" or v == "off" then
    return v
  end
  return "ask"
end

function M.server()
  local s = M.options.server or vim.env.CODESHOW_SERVER
  if (not s or s == "") then
    local f = M.load_file()
    s = f and f.server or nil
  end
  if not s or s == "" then
    return nil
  end
  return (s:gsub("/+$", ""))
end

return M
