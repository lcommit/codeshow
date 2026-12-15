#!/usr/bin/env bash
# Cross-compiles static codeshow binaries (CGO off; the SQLite driver is pure Go) for
# linux/darwin/windows × amd64/arm64 into dist/. The viewer is built first when Node.js is
# available (viewer/build.sh) and embedded (-tags embedviewer), so each binary is a complete server.
#   scripts/build-release.sh [version]
set -euo pipefail
cd "$(dirname "$0")/.."
VERSION="${1:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
TAGS=""
if command -v node >/dev/null 2>&1; then viewer/build.sh; fi
[ -f viewer/dist/index.html ] && TAGS="-tags embedviewer"
mkdir -p dist
for os in linux darwin windows; do
  for arch in amd64 arm64; do
    ext=""; [ "$os" = windows ] && ext=".exe"
    out="dist/codeshow-$VERSION-$os-$arch$ext"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath $TAGS \
      -ldflags "-s -w -X github.com/lcommit/codeshow/internal/server.Version=$VERSION" \
      -o "$out" ./cmd/codeshow
    printf '%-50s %s\n' "$out" "$(du -h "$out" | cut -f1)"
  done
done
