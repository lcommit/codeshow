-- A keymap the streamer uses to post the current line to the overlay.
vim.keymap.set("n", "<leader>so", function()
  local line = vim.api.nvim_get_current_line()
  vim.system({ "curl", "-s", "--get", "--data-urlencode", "m=" .. line, "http://127.0.0.1:8090/say" })
end, { desc = "send line to stream overlay" })
