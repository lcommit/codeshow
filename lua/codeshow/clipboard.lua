-- Copy text to the system clipboard with whatever is available, without blocking.
local M = {}

local function run(cmd, text)
  local ok = pcall(vim.system, cmd, { stdin = text })
  return ok
end

---@return string how the text was copied
function M.copy(text)
  local has = function(x)
    return vim.fn.executable(x) == 1
  end
  if vim.env.WAYLAND_DISPLAY and has("wl-copy") and run({ "wl-copy" }, text) then
    return "wl-copy"
  end
  -- Neovim's own clipboard provider ("+" register) when one is configured.
  if vim.fn.has("clipboard") == 1 then
    local ok = pcall(vim.fn.setreg, "+", text)
    if ok then
      return "+ register"
    end
  end
  if vim.fn.has("mac") == 1 and has("pbcopy") and run({ "pbcopy" }, text) then
    return "pbcopy"
  end
  if vim.fn.has("win32") == 1 and has("clip.exe") and run({ "clip.exe" }, text) then
    return "clip.exe"
  end
  if vim.env.DISPLAY then
    if has("xclip") and run({ "xclip", "-selection", "clipboard" }, text) then
      return "xclip"
    end
    if has("xsel") and run({ "xsel", "--clipboard", "--input" }, text) then
      return "xsel"
    end
  end
  -- OSC 52: the terminal (Ghostty, kitty, WezTerm, tmux with set-clipboard…) copies it.
  local ok, osc = pcall(require, "vim.ui.clipboard.osc52")
  if ok and osc and #vim.api.nvim_list_uis() > 0 then
    pcall(function()
      osc.copy("+")({ text }, "v")
    end)
    return "OSC 52"
  end
  pcall(vim.fn.setreg, '"', text)
  return 'unnamed register (")'
end

return M
