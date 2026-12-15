-- Non-blocking HTTP via curl + vim.system.
--
-- A key (cs_live_…) is passed to curl in a 0600 header file (`-H @file`), never on the command
-- line (other local users can read argv) and never logged. Each request gets its own header
-- file, deleted as soon as curl exits, so the key is on disk only while a request is in flight
-- (even if Neovim is killed rather than quit).
--
-- An anonymous throwaway token (cs_tmp_…) never touches the disk at all: it lives in this
-- module's memory and reaches curl through curl's own environment (`--variable %VAR` +
-- `--expand-header`, curl 8.3+), or, with an older curl, through an inherited pipe
-- (`-H @/dev/fd/3`). Like the header file, a process environment is readable only by the same
-- user (and root); unlike it, nothing is ever written to a file.
local config = require("codeshow.config")

local M = {}

local current_key
local current_memory = false -- true: current_key is a throwaway token that must never touch disk

local TOKEN_ENV = "CODESHOW_PUSH_TOKEN"

---Write the Authorization header file for this Neovim instance (0600, in Neovim's private
---temp directory). Returns its path.
function M.write_header_file(key)
  local path = vim.fn.tempname() .. "-codeshow-h"
  local fd = assert(vim.uv.fs_open(path, "w", 384)) -- 0600
  vim.uv.fs_write(fd, "Authorization: Bearer " .. key .. "\n")
  vim.uv.fs_close(fd)
  return path
end

function M.set_key(key)
  current_key = key
  current_memory = false
end

---Use an anonymous throwaway token (memory only; never written to a file).
function M.set_token(token)
  current_key = token
  current_memory = true
end

function M.clear_key()
  current_key = nil
  current_memory = false
end

---The credential, for `codeshow agent` only (handed over on its stdin, never written anywhere).
function M._credential()
  return current_key
end

---Is a credential set? (Never returns the credential itself.)
function M.has_auth()
  return current_key ~= nil
end

-- How a memory-only token reaches curl: "env" (curl >= 8.3), "fd" (a pipe on fd 3, Unix) or nil
-- (impossible: anonymous sessions are refused). Tests may set M._memory_method.
M._memory_method = nil
local probed

function M.memory_method()
  if M._memory_method then
    return M._memory_method
  end
  if probed == nil then
    probed = false
    local ok, r = pcall(function()
      return vim.system({ config.options.curl, "--version" }, { text = true }):wait(3000)
    end)
    local maj, min = (ok and r and r.stdout or ""):match("^curl (%d+)%.(%d+)")
    maj, min = tonumber(maj), tonumber(min)
    if maj and (maj > 8 or (maj == 8 and min >= 3)) then
      probed = "env"
    elseif vim.fn.has("win32") == 0 and vim.uv.fs_stat("/dev/fd") then
      probed = "fd"
    end
  end
  return probed or nil
end

---@class codeshow.Response
---@field status integer HTTP status, 0 on network failure
---@field body any decoded JSON (table) or raw string
---@field err string|nil network error description

local in_flight = 0

function M.in_flight()
  return in_flight
end

-- Run curl with a pipe on fd 3 carrying one header line (old curl, memory-only token). The pipe is
-- a real OS pipe (uv.pipe), not a libuv stream: libuv's stdio streams are socketpairs, and on
-- Linux opening /dev/fd/3 (/proc/self/fd/3) of a socket fails (ENXIO), so curl could not read
-- the header there (macOS dup()s the descriptor, which works for both).
local function spawn_fd3(args, stdin, secret_line, on_exit)
  local uv = vim.uv
  local fds = uv.pipe({ nonblock = false }, { nonblock = false })
  if not fds then
    error("cannot create a pipe")
  end
  -- One short header line fits in the pipe buffer: write it all now, then close our end.
  local w = uv.fs_write(fds.write, secret_line)
  uv.fs_close(fds.write)
  if w ~= #secret_line then
    uv.fs_close(fds.read)
    error("cannot write the token to the pipe")
  end
  local pin, pout, perr = uv.new_pipe(false), uv.new_pipe(false), uv.new_pipe(false)
  local out, err = {}, {}
  local pending, code = 3, nil
  local function finish()
    pending = pending - 1
    if pending == 0 then
      on_exit({ code = code, stdout = table.concat(out), stderr = table.concat(err) })
    end
  end
  local handle, perr_msg
  handle, perr_msg = uv.spawn(args[1], { args = vim.list_slice(args, 2), stdio = { pin, pout, perr, fds.read } }, function(c)
    code = c
    if handle and not handle:is_closing() then
      handle:close()
    end
    finish()
  end)
  uv.fs_close(fds.read) -- the child has its copy
  if not handle then
    for _, p in ipairs({ pin, pout, perr }) do
      p:close()
    end
    error(perr_msg or "spawn failed")
  end
  local function reader(buf)
    return function(e, data)
      if data then
        buf[#buf + 1] = data
      else
        finish()
      end
    end
  end
  pout:read_start(reader(out))
  perr:read_start(reader(err))
  if stdin then
    pin:write(stdin)
  end
  pin:shutdown(function()
    pin:close()
  end)
end

---Build the curl invocation. Returns args, stdin, run-options {env, hfile, fd3}, or nil + error.
local function build(opts)
  local o = config.options
  local args = {
    o.curl, "-sS", "-X", opts.method,
    "--max-time", tostring(opts.timeout or o.timeout),
    "--connect-timeout", "5",
    "-H", "User-Agent: codeshow.nvim/0.2",
    "-H", "Accept: application/json",
    "-w", "\n%{http_code}",
  }
  local run = {}
  if opts.auth ~= false and current_key then
    if current_memory then
      local how = M.memory_method()
      if how == "env" then
        run.env = { [TOKEN_ENV] = current_key }
        vim.list_extend(args, { "--variable", "%" .. TOKEN_ENV, "--expand-header", "Authorization: Bearer {{" .. TOKEN_ENV .. "}}" })
      elseif how == "fd" then
        run.fd3 = "Authorization: Bearer " .. current_key .. "\n"
        vim.list_extend(args, { "-H", "@/dev/fd/3" })
      else
        return nil, nil, nil, "this curl cannot take the throwaway token without writing it to a file (needs curl 8.3 or newer)"
      end
    else
      local okw, f = pcall(M.write_header_file, current_key)
      if not okw then
        return nil, nil, nil, "cannot write the key header file: " .. tostring(f)
      end
      run.hfile = f
      vim.list_extend(args, { "-H", "@" .. f })
    end
  end
  local stdin
  if opts.json ~= nil then
    stdin = vim.json.encode(opts.json)
    vim.list_extend(args, { "-H", "Content-Type: application/json", "--data-binary", "@-" })
  elseif opts.body ~= nil then
    stdin = opts.body
    vim.list_extend(args, { "-H", "Content-Type: " .. (opts.content_type or "application/octet-stream"), "--data-binary", "@-" })
  end
  args[#args + 1] = opts.url
  return args, stdin, run
end

local function parse(r)
  local out = r.stdout or ""
  local nl = out:match(".*()\n")
  local status = nl and tonumber(out:sub(nl + 1)) or 0
  local body = nl and out:sub(1, nl - 1) or out
  if r.code ~= 0 or status == 0 then
    local msg = vim.trim(r.stderr or "")
    msg = msg:gsub("^curl: %(%d+%) ", "")
    return { status = 0, body = nil, err = (msg ~= "" and msg or ("curl exit " .. tostring(r.code))) }
  end
  local decoded = body
  if body:sub(1, 1) == "{" or body:sub(1, 1) == "[" then
    local okj, v = pcall(vim.json.decode, body, { luanil = { object = true, array = true } })
    if okj then
      decoded = v
    end
  end
  return { status = status, body = decoded }
end

-- Start curl; raw_cb(r) runs in a fast context when it exits. Returns ok, err.
local function launch(args, stdin, run, raw_cb)
  local function done(r)
    if run.hfile then
      vim.uv.fs_unlink(run.hfile) -- curl has exited: it no longer needs the key
    end
    raw_cb(r)
  end
  local ok, err
  if run.fd3 then
    ok, err = pcall(spawn_fd3, args, stdin, run.fd3, done)
  else
    ok, err = pcall(vim.system, args, { stdin = stdin, text = false, env = run.env }, done)
  end
  if not ok and run.hfile then
    pcall(vim.uv.fs_unlink, run.hfile)
  end
  return ok, err
end

---Send a request. cb(res) runs on the main loop (vim.schedule), never in a fast context.
---@param opts {method:string, url:string, json:any|nil, body:string|nil, content_type:string|nil, timeout:number|nil, auth:boolean|nil}
---@param cb fun(res: codeshow.Response)
function M.request(opts, cb)
  local args, stdin, run, berr = build(opts)
  if not args then
    vim.schedule(function()
      cb({ status = 0, err = berr })
    end)
    return
  end
  in_flight = in_flight + 1
  local ok, err = launch(args, stdin, run, function(r)
    vim.schedule(function()
      in_flight = in_flight - 1
      cb(parse(r))
    end)
  end)
  if not ok then
    in_flight = in_flight - 1
    vim.schedule(function()
      cb({ status = 0, err = "cannot run curl: " .. tostring(err) })
    end)
  end
end

---Send a request and wait for it (at most wait_ms). For VimLeavePre only.
---@return codeshow.Response
function M.request_sync(opts, wait_ms)
  local args, stdin, run, berr = build(opts)
  if not args then
    return { status = 0, err = berr }
  end
  local result
  local ok, err = launch(args, stdin, run, function(r)
    result = r
  end)
  if not ok then
    return { status = 0, err = "cannot run curl: " .. tostring(err) }
  end
  vim.wait(wait_ms or 3000, function()
    return result ~= nil
  end, 10)
  if not result then
    return { status = 0, err = "timed out" }
  end
  return parse(result)
end

---JSON arrays: vim.json encodes {} as an object, so send null for an empty list.
function M.arr(t)
  if t == nil or #t == 0 then
    return vim.NIL
  end
  return t
end

return M
