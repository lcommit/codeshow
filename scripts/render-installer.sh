#!/usr/bin/env bash
# Renders packaging/install.sh.in for a codeshow server that hosts the packages itself:
#   scripts/render-installer.sh https://code.example.com/ 0.1.0 > install.sh
# The packages (scripts/package.sh --version 0.1.0) are expected under <server>dl/<version>/.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
SERVER="${1:?server URL}"; VERSION="${2:?version}"
SERVER="${SERVER%/}/"
sed -e "s|@SERVER@|$SERVER|g" -e "s|@VERSION@|$VERSION|g" -e "s|@BASE@|${SERVER}dl/$VERSION|g" packaging/install.sh.in
