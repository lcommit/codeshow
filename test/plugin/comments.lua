-- :Codeshow open <comment link> (D213), run by comments_test.go:
--   nvim --headless --clean -l comments.lua <repo> <project> <out> <link> <codeshow> <curl>
local repo, proj, out, link, bin, curl = arg[1], arg[2], arg[3], arg[4], arg[5], arg[6]
vim.opt.rtp:prepend(repo)
vim.cmd("runtime plugin/codeshow.lua")
local fails = {}
local function check(name, ok, detail)
  if not ok then fails[#fails + 1] = name .. (detail ~= nil and (": " .. vim.inspect(detail)) or "") end
end
local notes = {}
vim.notify = function(msg, level)
  notes[#notes + 1] = { msg = tostring(msg), level = level }
end
local function noted(pat, level)
  for _, n in ipairs(notes) do
    if n.msg:find(pat, 1, true) and (level == nil or n.level == level) then return n end
  end
end
require("codeshow").setup({ binary = bin, curl = curl })
vim.cmd.cd(proj)

-- Typed like a streamer would: the link has '#', which must not be expanded.
vim.cmd("Codeshow open " .. link)
local ns = require("codeshow.comments").ns
local ok = vim.wait(10000, function() return noted("comments by alice") ~= nil end, 20)
check("the summary is shown", ok, notes)
check("the summary says the name is not verified", noted("alice (name not verified, written by a viewer)"), notes)

local function diags(name)
  local b = vim.fn.bufnr(proj .. "/" .. name)
  if b < 0 then return {} end
  local d = vim.diagnostic.get(b, { namespace = ns })
  table.sort(d, function(x, y) return x.lnum < y.lnum end)
  return d
end
local m = diags("main.go")
check("main.go: two comments", #m == 2, m)
if #m == 2 then
  check("main.go: line 1", m[1].lnum == 0 and m[1].end_lnum == 0, m[1])
  check("main.go: lines 7-9", m[2].lnum == 6 and m[2].end_lnum == 8, m[2])
  check("the author and the text are in the message", m[2].message:find("alice (name not verified), lines 7–9:\nThis loop prints 0..2.\nIntended?", 1, true), m[2].message)
  check("the line under the comment is the commented one", vim.api.nvim_buf_get_lines(vim.fn.bufnr(proj .. "/main.go"), 6, 7, false)[1] == "\tfor i := 0; i < 3; i++ {")
  check("no warning for an unchanged file", not m[2].message:find("differs"), m[2].message)
end
local u = diags("util.go")
check("util.go: the comment moved with the code (3 → 5)", #u == 1 and u[1].lnum == 4 and u[1].end_lnum == 6, u)
check("util.go: says it was line 3 and the file differs", #u == 1 and u[1].message:find("(was line 3; your file differs)", 1, true), u[1] and u[1].message)
check("a warning names the changed file", noted("util.go (1 found)", vim.log.levels.WARN), notes)
check("a warning names the missing file", noted("not found here", vim.log.levels.WARN) and noted("gone.go", vim.log.levels.WARN), notes)
local qf = vim.fn.getqflist({ title = 0, items = 0 })
check("the quickfix list has all four", #qf.items == 4 and qf.title:find("codeshow comments by alice", 1, true) == 1, qf)

-- ]d works like any diagnostic.
vim.cmd.edit(proj .. "/main.go")
vim.api.nvim_win_set_cursor(0, { 2, 0 })
vim.diagnostic.jump({ count = 1, namespace = ns })
check("]d jumps to the next comment", vim.api.nvim_win_get_cursor(0)[1] == 7, vim.api.nvim_win_get_cursor(0))

vim.cmd("Codeshow comments clear")
check("clear removes them", #diags("main.go") == 0 and #diags("util.go") == 0)
check("clear empties our quickfix list", #vim.fn.getqflist() == 0)

-- A damaged link: refused, says why.
vim.cmd("Codeshow open https://x.test/#c=AQ$$")
check("a damaged link is refused", vim.wait(5000, function() return noted("cannot open this comment link: the comment link is damaged", vim.log.levels.ERROR) ~= nil end, 20), notes)
vim.cmd("Codeshow open https://x.test/#s=" .. string.rep("a", 64))
check("a snapshot link is not a comment link", noted("this is not a comment link", vim.log.levels.ERROR), notes)

-- Completion.
local c = require("codeshow").complete("", "Codeshow comments ")
check("completion offers clear", vim.tbl_contains(c, "clear"), c)
check("completion offers open", vim.tbl_contains(require("codeshow").complete("op", "Codeshow op"), "open"))

local f = assert(io.open(out, "w"))
f:write(vim.json.encode(fails))
f:close()
vim.cmd("qa!")
