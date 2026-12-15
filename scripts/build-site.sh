#!/usr/bin/env bash
# Builds the landing page for GitHub Pages into site/dist (or OUT_DIR): the viewer (viewer/build.sh),
# then site/build.mjs (landing page, viewer in view/, sample snapshot, setup screens). Needs Node 20+.
#   scripts/build-site.sh [OUT_DIR]
# Preview:  node viewer/test/serve.mjs site/dist 8470 codeshow   →  http://127.0.0.1:8470/codeshow/
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/.."
QUIET=1 viewer/build.sh >/dev/null
node site/build.mjs "$@"
