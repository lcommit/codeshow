#!/bin/sh
# Runs as root during apt/dnf install. It only prints: package managers must not touch files
# in anyone's home directory, so connecting Neovim, the server and the key is `codeshow setup`.
cat <<'MSG'

  codeshow is installed. Neovim loads its plugin automatically
  (with lazy.nvim, setup shows the one line to add).
  Next, as your normal user (not root), run:

      codeshow setup

  It asks where your server is, signs you in without showing your key,
  and lets you pick what to share. Then in Neovim:  :Codeshow start

MSG
exit 0
