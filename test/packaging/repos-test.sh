#!/usr/bin/env bash
# Checks the owner's publishing steps locally, with throwaway keys, nothing uploaded:
#   - apt: scripts/apt-repo.sh builds a signed repository from dist/pkg/*.deb; a clean Debian
#     container adds it (signed-by keyring, file:// URL) and `apt install codeshow` works;
#   - Copr: the rendered spec (dist/pkg/rpm/codeshow.spec) builds a source RPM and a binary RPM
#     in a Fedora container from the release tarballs, and that RPM installs and is loaded by
#     Neovim.
#   test/packaging/repos-test.sh [arm64|amd64]
set -euo pipefail
cd "$(dirname "$0")/../.."
ARCH=${1:-$(docker info --format '{{.Architecture}}' | sed 's/aarch64/arm64/;s/x86_64/amd64/')}

echo "=================== apt repository (debian:trixie, $ARCH)"
docker run --rm --platform "linux/$ARCH" -v "$PWD:/src:ro" debian:trixie bash -ec '
  apt-get update -qq >/dev/null && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq apt-utils gpg >/dev/null
  export GNUPGHOME=$(mktemp -d)
  gpg --batch --quiet --passphrase "" --quick-gen-key "codeshow test repo <repo@example.test>" ed25519 sign never
  KEY=$(gpg --list-keys --with-colons | awk -F: "/^fpr/{print \$10; exit}")
  mkdir -p /work && cp -r /src/scripts /work/ && mkdir -p /work/dist && cp -r /src/dist/pkg /work/dist/
  /work/scripts/apt-repo.sh /repo "$KEY"
  find /repo -type f | sort
  install -d /etc/apt/keyrings && cp /repo/codeshow-archive-keyring.gpg /etc/apt/keyrings/codeshow.gpg
  echo "deb [signed-by=/etc/apt/keyrings/codeshow.gpg] file:///repo stable main" > /etc/apt/sources.list.d/codeshow.list
  apt-get update 2>&1 | grep -E "repo|codeshow|W:|E:" || true
  apt-cache policy codeshow | head -4
  DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends codeshow 2>&1 | grep -E "codeshow setup|Setting up codeshow" || true
  codeshow version
  echo "--- tampered Release must be refused"
  sed -i "s/codeshow/c0deshow/" /repo/dists/stable/InRelease
  if apt-get update 2>&1 | grep -qE "BADSIG|NOSPLIT|not signed|invalid|is not valid|manipulated|verification failed"; then echo "tampered repository refused"; else echo "TAMPER NOT DETECTED"; exit 1; fi
'

RPMARCH=$([ "$ARCH" = arm64 ] && echo aarch64 || echo x86_64)
echo "=================== Copr spec (fedora:latest, $RPMARCH)"
docker run --rm --platform "linux/$ARCH" -v "$PWD/dist/pkg:/pkg:ro" fedora:latest bash -ec '
  dnf install -y -q rpm-build util-linux shadow-utils >/dev/null
  mkdir -p ~/rpmbuild/SOURCES && cp /pkg/codeshow-*-linux-*.tar.gz ~/rpmbuild/SOURCES/
  rpmbuild -bs /pkg/rpm/codeshow.spec 2>&1 | grep Wrote
  rpmbuild --rebuild ~/rpmbuild/SRPMS/codeshow-*.src.rpm 2>&1 | grep -E "^Wrote|error" || true
  RPM=$(ls ~/rpmbuild/RPMS/*/codeshow-*.rpm)
  rpm -qlp "$RPM" | grep -E "bin/codeshow|plugin/codeshow.lua"
  dnf install -y -q "$RPM" 2>&1 | grep -E "codeshow setup" || true
  useradd -m streamer
  su - streamer -c "nvim --headless -c \"lua io.stdout:write(\\\"Codeshow command: \\\", vim.fn.exists(\\\":Codeshow\\\"), \\\"\\n\\\")\" -c q 2>/dev/null || echo \"(neovim not installed: Recommends only)\"; codeshow version; codeshow setup --check | tail -2"
'
