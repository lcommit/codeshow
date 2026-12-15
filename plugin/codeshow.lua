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
  desc = "codeshow: start [--throwaway] [dir]|stop|status|link|share|unshare|setup|login|sync|discord",
})

-- Projects with auto_start = true (config.toml) start sharing when screen capture starts. The
-- poller only runs if some project opted in; checking costs one `codeshow config --json`.
local function arm()
  vim.defer_fn(function()
    require("codeshow.config").load_file_async(function()
      pcall(function()
        require("codeshow").autostart_refresh()
      end)
    end)
  end, 500)
end
if vim.v.vim_did_enter == 1 then
  arm() -- loaded late (a plugin manager's lazy loading): VimEnter has already happened
else
  vim.api.nvim_create_autocmd("VimEnter", { once = true, callback = arm })
end
