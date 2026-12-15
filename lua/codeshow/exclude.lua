-- Files that must never leave this machine. The server enforces the same rules again
-- (internal/exclude/exclude.go); a Go test checks that M.patterns and M.dirs match it.
local M = {}

-- Folder names whose whole subtree is excluded.
M.dirs = {
  ".git", ".hg", ".svn", ".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker",
}

-- Matched case-insensitively against the file name. "x*" = prefix, "*x" = suffix, else exact.
M.patterns = {
  ".env*", "*.pem", "*.key", "id_*", "secrets*", "credentials*",
  "*.p12", "*.pfx", "*.jks", "*.keystore", "*.kdbx", "*.asc", "*.gpg",
  "*.tfstate", "*.tfstate.backup", "*.tfvars",
  ".netrc", "_netrc", ".npmrc", ".pypirc", ".pgpass", ".htpasswd", ".git-credentials",
  "*.ovpn", "*.mobileprovision",
  "*_history", "application_default_credentials.json",
}

-- Folders skipped when the project is not a git repository (no .gitignore to ask).
M.walk_skip = {
  "node_modules", "target", "dist", "build", "out", ".venv", "venv", "__pycache__",
  ".cache", ".next", ".idea", ".vscode-test", "vendor",
}

-- Any PEM/OpenSSH/PGP private key header ("-----BEGIN … PRIVATE KEY"), plus PuTTY key files.
-- Same rule as privateKeyRe in internal/exclude/exclude.go.
local private_key_patterns = {
  "%-%-%-%-%-BEGIN [A-Z0-9 ]*PRIVATE KEY",
  "PuTTY%-User%-Key%-File%-",
}

local function match_name(pat, name)
  if pat:sub(1, 1) == "*" then
    local suf = pat:sub(2)
    return #name >= #suf and name:sub(-#suf) == suf
  elseif pat:sub(-1) == "*" then
    local pre = pat:sub(1, -2)
    return name:sub(1, #pre) == pre
  end
  return name == pat
end

-- Lua pattern for a simple glob with '/' (used for user extra patterns that name paths).
local function glob_to_lua(glob)
  local out = { "^" }
  for i = 1, #glob do
    local c = glob:sub(i, i)
    if c == "*" then
      out[#out + 1] = "[^/]*"
    elseif c == "?" then
      out[#out + 1] = "[^/]"
    elseif c:match("[%^%$%(%)%%%.%[%]%+%-]") then
      out[#out + 1] = "%" .. c
    else
      out[#out + 1] = c
    end
  end
  out[#out + 1] = "$"
  return table.concat(out)
end

---Reason a path ('/'-separated, relative to the project root) must not be shared, or nil.
---@param path string
---@param extra string[]|nil extra patterns from config
---@return string|nil
function M.path(path, extra)
  local segs = vim.split(path, "/", { plain = true })
  for i = 1, #segs - 1 do
    local s = segs[i]:lower()
    for _, d in ipairs(M.dirs) do
      if s == d then
        return "inside " .. d .. "/"
      end
    end
    -- Name patterns apply to folders too (secrets/, credentials/, .env/ ...), like the server.
    for _, pat in ipairs(M.patterns) do
      if match_name(pat, s) then
        return "inside a folder matching " .. pat
      end
    end
  end
  local name = segs[#segs]:lower()
  for _, pat in ipairs(M.patterns) do
    if match_name(pat, name) then
      return "name matches " .. pat
    end
  end
  for _, pat in ipairs(extra or {}) do
    pat = pat:lower()
    if pat:find("/", 1, true) then
      if path:lower():match(glob_to_lua(pat)) then
        return "path matches " .. pat
      end
    elseif match_name(pat, name) then
      return "name matches " .. pat
    end
  end
  return nil
end

---Reason the content must not be shared (binary, private key), or nil. Size is checked by
---the caller before reading.
---@param data string
---@return string|nil
function M.content(data)
  if data:sub(1, 8000):find("\0", 1, true) then
    return "binary"
  end
  for _, m in ipairs(private_key_patterns) do
    if data:find(m) then
      return "contains a private key"
    end
  end
  return nil
end

return M
