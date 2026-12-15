#!/usr/bin/env bash
# Builds the viewer into viewer/dist (or OUT_DIR): installs the pinned npm dependencies when
# needed (package-lock.json), then bundles with esbuild. Needs Node.js 20 or newer.
#   viewer/build.sh [OUT_DIR]
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"
if [ ! -f node_modules/.package-lock.json ] || [ package-lock.json -nt node_modules/.package-lock.json ]; then
	npm ci --no-audit --no-fund
fi
node build.mjs "$@"
