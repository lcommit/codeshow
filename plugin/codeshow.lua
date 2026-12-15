-- codeshow.nvim entry point: defines :Codeshow. Everything else loads on first use.
if vim.g.loaded_codeshow then
  return
end
vim.g.loaded_codeshow = true

vim.api.nvim_create_user_command("Codeshow", function(opts)
  require("codeshow").command(opts)
end, {
  nargs = "*",
  complete = function(arglead, cmdline)
    return require("codeshow").complete(arglead, cmdline)
  end,
  desc = "codeshow: start [--throwaway] [dir]|stop|status|link|history|share|unshare|setup|login|sync|discord|open <comment link>|comments [clear]",
})

-- Neovim user commands must start with a capital letter, so `:codeshow` cannot be a command of
-- its own. This abbreviation turns `codeshow` into `Codeshow` when it is the first word of an
-- Ex command line (`:codeshow start` works); anywhere else (a search, an argument) it stays as
-- typed. `vim.g.codeshow_lowercase = false` before the plugin loads turns it off.
if vim.g.codeshow_lowercase ~= false then
  vim.cmd([[cnoreabbrev <expr> codeshow (getcmdtype() ==# ':' && getcmdline() =~# '^\s*codeshow$') ? 'Codeshow' : 'codeshow']])
end

-- Projects with auto_start = true (config.toml) start sharing when screen capture starts. The
-- poller only runs if some project opted in; checking costs one `codeshow config --json`.
-- A share lasts until :Codeshow stop (it outlives Neovim): when Neovim opens in a project whose
-- share is still live, it is picked up again (same link). Checking costs one read of a small file
-- (~/.local/state/codeshow/active.json); nothing else loads unless there is one.
local function resume_arm()
  local base = vim.env.XDG_STATE_HOME
  if not (base and base:match("^/")) then
    base = (vim.env.LOCALAPPDATA and vim.fn.has("win32") == 1) and vim.env.LOCALAPPDATA
      or ((vim.uv.os_homedir() or "~") .. "/.local/state")
  end
  local st = vim.uv.fs_stat(base .. "/codeshow/active.json")
  if st and st.size > 30 then -- more than an empty list
    pcall(function()
      require("codeshow").resume_watch()
    end)
  end
end

local function arm()
  vim.defer_fn(function()
    require("codeshow.config").load_file_async(function()
      pcall(function()
        require("codeshow").autostart_refresh()
      end)
      resume_arm()
    end)
  end, 500)
end
if vim.v.vim_did_enter == 1 then
  arm() -- loaded late (a plugin manager's lazy loading): VimEnter has already happened
else
  vim.api.nvim_create_autocmd("VimEnter", { once = true, callback = arm })
end
