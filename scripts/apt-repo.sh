#!/usr/bin/env bash
# Adds the .deb files from dist/pkg (scripts/package.sh) to a signed, static apt repository in
# <repo-dir>, ready to be served by any static host (e.g. GitHub Pages). Keep <repo-dir> between
# releases (pool/ accumulates versions). Nothing is uploaded; docs/PACKAGING.md has the steps.
#   scripts/apt-repo.sh <repo-dir> <gpg-key-id>
# Needs apt-ftparchive (Debian/Ubuntu package apt-utils) and gpg with the signing key.
set -euo pipefail
[ $# -eq 2 ] || { sed -n '2,7p' "$0"; exit 2; }
SRC="$(cd "$(dirname "$0")/.." && pwd)/dist/pkg"
REPO=$1 KEY=$2
ls "$SRC"/*.deb >/dev/null
mkdir -p "$REPO/pool/main/c/codeshow"
cp "$SRC"/*.deb "$REPO/pool/main/c/codeshow/"
cd "$REPO"
for arch in amd64 arm64; do
  d=dists/stable/main/binary-$arch
  mkdir -p "$d"
  apt-ftparchive --arch "$arch" packages pool > "$d/Packages"
  gzip -9kf "$d/Packages"
done
apt-ftparchive \
  -o APT::FTPArchive::Release::Origin=codeshow -o APT::FTPArchive::Release::Label=codeshow \
  -o APT::FTPArchive::Release::Suite=stable -o APT::FTPArchive::Release::Codename=stable \
  -o APT::FTPArchive::Release::Architectures="amd64 arm64" -o APT::FTPArchive::Release::Components=main \
  release dists/stable > dists/stable/Release
gpg --batch --yes --local-user "$KEY" --clearsign -o dists/stable/InRelease dists/stable/Release
gpg --batch --yes --local-user "$KEY" --armor --detach-sign -o dists/stable/Release.gpg dists/stable/Release
gpg --batch --yes --export "$KEY" > codeshow-archive-keyring.gpg
echo "apt repository updated in $REPO (serve it as is)."
