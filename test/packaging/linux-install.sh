#!/usr/bin/env bash
# Installs the locally built .deb / .rpm (scripts/package.sh) in throwaway Debian and Fedora
# containers and checks, as a normal user with no Neovim config at all:
#   - the package's files, the post-install message, `codeshow version`;
#   - Neovim loads the plugin from /usr/share/nvim/site with the default packpath (:Codeshow
#     exists, :checkhealth codeshow runs, :help codeshow resolves through doc/tags);
#   - `codeshow setup`'s Neovim probe agrees (no line needs adding);
#   - removing the package leaves nothing behind.
#   test/packaging/linux-install.sh [arm64|amd64]   (default: the Docker host's arch)
set -euo pipefail
cd "$(dirname "$0")/../.."
ARCH=${1:-$(docker info --format '{{.Architecture}}' | sed 's/aarch64/arm64/;s/x86_64/amd64/')}
RPMARCH=$([ "$ARCH" = arm64 ] && echo aarch64 || echo x86_64)
DEB=$(ls dist/pkg/codeshow_*_"$ARCH".deb)
RPM=$(ls dist/pkg/codeshow-*."$RPMARCH".rpm)

probe='
set -e
echo "--- as user $(id -un), HOME=$HOME, XDG_DATA_DIRS=${XDG_DATA_DIRS:-<unset>}"
ls ~/.config/nvim 2>/dev/null && { echo "unexpected nvim config"; exit 1; } || true
codeshow version
nvim --version | head -1
nvim --headless -c "lua io.stdout:write(\"packpath has /usr/share/nvim/site: \", tostring(vim.tbl_contains(vim.opt.packpath:get(), \"/usr/share/nvim/site\")), \"\n\")" -c q
nvim --headless -c "lua io.stdout:write(\"Codeshow command: \", vim.fn.exists(\":Codeshow\"), \"\n\")" -c q
nvim --headless -c "help codeshow" -c "lua io.stdout:write(\"help buffer: \", vim.fn.expand(\"%:t\"), \"\n\")" -c qa
nvim --headless -c "checkhealth codeshow" -c "lua vim.wait(10000, function() return vim.fn.search([[codeshow program]], [[nw]]) > 0 end)" -c "lua io.stdout:write(table.concat(vim.api.nvim_buf_get_lines(0,0,-1,false), \"\n\"), \"\n\")" -c qa 2>&1 | grep -E "OK|WARN|ERROR" | head -8
echo "--- codeshow setup probe"
codeshow setup --check
'

run() { # image, install cmd, file, remove cmd, list cmd
  local image=$1 install=$2 file=$3 remove=$4 list=$5
  echo "=================== $image ($ARCH): $(basename "$file")"
  docker run --rm --platform "linux/$ARCH" -v "$PWD/dist/pkg:/pkg:ro" "$image" bash -ec "
    $install /pkg/$(basename "$file")
    echo '--- files'; $list | grep -E 'codeshow' | sort | head -30
    useradd -m streamer
    su - streamer -c '$(printf '%s' "$probe" | sed "s/'/'\\\\''/g")'
    echo '--- remove'; $remove
    test ! -e /usr/bin/codeshow && test ! -e /usr/share/nvim/site/pack/codeshow && echo 'removed cleanly'
  "
}
run debian:trixie "apt-get update -qq >/dev/null && DEBIAN_FRONTEND=noninteractive apt-get install -y -q" "$DEB" \
  "apt-get remove -y -q codeshow >/dev/null" "dpkg -L codeshow"
run fedora:latest "dnf install -y -q util-linux shadow-utils >/dev/null && dnf install -y -q" "$RPM" "dnf remove -y -q codeshow" "rpm -ql codeshow"
