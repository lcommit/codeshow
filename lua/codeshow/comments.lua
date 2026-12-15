-- :Codeshow open <comment link> (D213): a viewer's comments, shown in the matching buffers as
-- diagnostics (a sign, virtual text with the author, the full text in the float; ]d / [d jump)
-- and in the quickfix list. The link is decoded by the codeshow program (`codeshow comments
-- --json`), which also compares each local file with the commented one (sha256) and maps lines
-- best-effort when they differ. The link goes to that program on stdin (not argv, which other
-- users can see in `ps`); nothing is sent over the network. :Codeshow comments clear removes them.
local config = require("codeshow.config")

local M = {}

M.ns = vim.api.nvim_create_namespace("codeshow_comments")
local QF_TITLE = "codeshow comments"

local function notify(msg, level)
  vim.notify("codeshow: " .. msg, level or vim.log.levels.INFO)
end

---The folder the commented paths are relative to: the live share's project, else the git root of
---the current buffer, else the current directory.
local function root()
  local ok, sync = pcall(require, "codeshow.sync")
  local S = ok and sync.state() or nil
  if S and S.root and S.state ~= "ended" and S.state ~= "stopped" then
    return S.root
  end
  local r = vim.fs.root and vim.fs.root(0, { ".git" }) or nil
  return r or vim.fn.getcwd()
end

local function first_line(s)
  return (s:gsub("\n.*", " …"))
end

---Places the decoded comments (the program's JSON) and returns a summary.
function M.place(data)
  vim.diagnostic.reset(M.ns)
  vim.diagnostic.config({
    virtual_text = { prefix = "💬", spacing = 2, source = false },
    signs = { text = { [vim.diagnostic.severity.INFO] = "💬" } },
    underline = false,
    severity_sort = true,
  }, M.ns)
  local who = (data.author and data.author ~= "") and data.author or "a viewer"
  local by = who .. ((data.author and data.author ~= "") and " (name not verified)" or "")
  local qf, placed, missing, changed = {}, 0, {}, {}
  for _, f in ipairs(data.files or {}) do
    if f.status == "missing" or not f["local"] or f["local"] == "" then
      missing[#missing + 1] = f.path
      for _, c in ipairs(f.comments or {}) do
        qf[#qf + 1] = { filename = f.path, lnum = c.line, text = ("[%s, file not found] %s"):format(by, first_line(c.text)), type = "I", valid = 0 }
      end
    else
      local buf = vim.fn.bufadd(f["local"])
      vim.fn.bufload(buf)
      local n = vim.api.nvim_buf_line_count(buf)
      local diags = {}
      local moved, guessed = 0, 0
      for _, c in ipairs(f.comments or {}) do
        local note = ""
        if f.status == "changed" then
          if c.mapped == "moved" then
            moved = moved + 1
            if c.line ~= c.orig_line then
              note = (" (was line %d; your file differs)"):format(c.orig_line)
            end
          else
            guessed = guessed + 1
            note = " (your file differs: this may be the wrong line)"
          end
        end
        local lnum = math.max(0, math.min(n - 1, c.line - 1))
        local elnum = math.max(lnum, math.min(n - 1, c["end"] - 1))
        local range = c["end"] > c.line and ("lines %d–%d"):format(c.line, c["end"]) or ("line %d"):format(c.line)
        diags[#diags + 1] = {
          lnum = lnum, end_lnum = elnum, col = 0, end_col = 0,
          severity = vim.diagnostic.severity.INFO, source = "codeshow",
          message = ("%s, %s%s:\n%s"):format(by, range, note, c.text),
          user_data = { codeshow = { orig_line = c.orig_line, mapped = c.mapped } },
        }
        qf[#qf + 1] = { bufnr = buf, lnum = lnum + 1, end_lnum = elnum + 1, text = ("[%s]%s %s"):format(by, note, first_line(c.text)), type = "I" }
        placed = placed + 1
      end
      vim.diagnostic.set(M.ns, buf, diags)
      if f.status == "changed" then
        changed[#changed + 1] = ("%s (%d found%s)"):format(f.path, moved, guessed > 0 and (", " .. guessed .. " not found") or "")
      end
    end
  end
  vim.fn.setqflist({}, " ", { title = ("%s by %s"):format(QF_TITLE, by), items = qf })
  M.last = { count = data.count, placed = placed, missing = missing, changed = changed, author = data.author or "" }
  return M.last
end

---:Codeshow open <link>
function M.open(link)
  if not link or link == "" then
    return notify("usage: :Codeshow open <comment link> (a viewer's link with #c=…)", vim.log.levels.ERROR)
  end
  if not link:find("c=", 1, true) then
    return notify("this is not a comment link (it has no #c=…)", vim.log.levels.ERROR)
  end
  local bin = config.binary()
  if not bin then
    return notify("reading comment links needs the codeshow program (see :help codeshow-install)", vim.log.levels.ERROR)
  end
  local ok, err = pcall(vim.system, { bin, "comments", "--json", "--dir", root(), "-" }, { text = true, stdin = link }, function(r)
    vim.schedule(function()
      local okj, data = pcall(vim.json.decode, r.stdout or "", { luanil = { object = true, array = true } })
      if not okj or type(data) ~= "table" then
        return notify("could not read the comment link: " .. vim.trim(r.stderr or "no answer from codeshow"), vim.log.levels.ERROR)
      end
      if data.ok == false then
        return notify("cannot open this comment link: " .. tostring(data.error), vim.log.levels.ERROR)
      end
      local s = M.place(data)
      local who = s.author ~= "" and (s.author .. " (name not verified, written by a viewer)") or "a viewer"
      notify(("%d comment%s by %s: shown as diagnostics (]d to jump, :copen for the list, :Codeshow comments clear)")
        :format(s.count, s.count == 1 and "" or "s", who))
      if #s.changed > 0 then
        notify("your file differs from the one they commented on, lines mapped best-effort: " .. table.concat(s.changed, ", "), vim.log.levels.WARN)
      end
      if #s.missing > 0 then
        notify("not found here (" .. data.dir .. "): " .. table.concat(s.missing, ", "), vim.log.levels.WARN)
      end
    end)
  end)
  if not ok then
    notify(tostring(err), vim.log.levels.ERROR)
  end
end

---:Codeshow comments clear
function M.clear()
  vim.diagnostic.reset(M.ns)
  local info = vim.fn.getqflist({ title = 0 })
  if type(info.title) == "string" and info.title:find(QF_TITLE, 1, true) == 1 then
    vim.fn.setqflist({}, "r", { title = "", items = {} })
  end
  M.last = nil
  notify("comments cleared")
end

return M
