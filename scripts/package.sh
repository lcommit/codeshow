#!/usr/bin/env bash
# Builds the codeshow packages locally into dist/pkg/ (nothing is uploaded or published):
#   - codeshow_<version>_<arch>.deb and codeshow-<version>.<arch>.rpm for Linux amd64 + arm64
#     (binary in /usr/bin, plugin in /usr/share/nvim/site/pack/codeshow/start/codeshow);
#   - codeshow-<version>-<os>-<arch>.tar.gz for macOS/Linux × amd64/arm64 (what the Homebrew
#     formula downloads: bin/, share/nvim/site/pack/…, LICENSE, NOTICE);
#   - homebrew/codeshow.rb, the formula rendered from packaging/homebrew/codeshow.rb.in;
#   - rpm/codeshow.spec, for Fedora Copr (packaging/rpm/codeshow.spec.in);
#   - SHA256SUMS.
#
#   scripts/package.sh [--version X.Y.Z] [--local] [--url-base URL]
#
# --local       the formula's URLs point at the tarballs in dist/pkg (file://), to test the
#               formula on this machine: brew install --formula dist/pkg/homebrew/codeshow.rb
# --url-base    where the tarballs will be downloadable (default: the GitHub release for the tag)
#
# Needs Go. nfpm is taken from $NFPM, then PATH, then `go run` of a pinned version. Neovim, if
# present, generates the plugin's doc/tags.
set -euo pipefail
cd "$(dirname "$0")/.."
ROOT=$PWD

NFPM_VERSION=v2.49.2
VERSION=""
LOCAL=0
URL_BASE=""
while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="$2"; shift 2 ;;
    --local) LOCAL=1; shift ;;
    --url-base) URL_BASE="$2"; shift 2 ;;
    -h|--help) sed -n '2,19p' "$0"; exit 0 ;;
    *) echo "unknown argument: $1" >&2; exit 2 ;;
  esac
done
if [ -z "$VERSION" ]; then
  if tag=$(git describe --tags --exact-match 2>/dev/null); then
    VERSION=${tag#v}
  else
    VERSION="0.1.0-dev.$(git rev-parse --short HEAD)"
    [ -z "$(git status --porcelain --untracked-files=no)" ] || VERSION="$VERSION.dirty"
  fi
fi
VERSION=${VERSION#v}
case "$VERSION" in
  [0-9]*.[0-9]*.[0-9]*) ;;
  *) echo "version must be semver (X.Y.Z[-pre]): $VERSION" >&2; exit 2 ;;
esac
[ -n "$URL_BASE" ] || URL_BASE="https://github.com/lcommit/codeshow/releases/download/v$VERSION"

OUT=dist/pkg
STAGE=$OUT/stage
rm -rf "$OUT"
mkdir -p "$STAGE" "$OUT/homebrew"

nfpm() {
  if [ -n "${NFPM:-}" ]; then "$NFPM" "$@"
  elif type -P nfpm >/dev/null 2>&1; then command nfpm "$@"
  else go run "github.com/goreleaser/nfpm/v2/cmd/nfpm@$NFPM_VERSION" "$@"
  fi
}

# --- the plugin, laid out as a Neovim package ------------------------------------------------
PLUG=$STAGE/plugin-site/pack/codeshow/start/codeshow
mkdir -p "$PLUG"
git ls-files -z lua plugin doc/codeshow.txt | while IFS= read -r -d '' f; do
  mkdir -p "$PLUG/$(dirname "$f")"
  cp "$f" "$PLUG/$f"
done
if command -v nvim >/dev/null 2>&1; then
  nvim --headless --clean -c "helptags $PLUG/doc" -c q >/dev/null 2>&1 || true
fi
[ -f "$PLUG/doc/tags" ] || echo "warning: Neovim not found; packages ship without doc/tags" >&2
find "$PLUG" -type d -exec chmod 0755 {} +
find "$PLUG" -type f -exec chmod 0644 {} +

# --- binaries (static, CGO off; the viewer is embedded when viewer/dist exists) --------------
# Always rebuild the viewer from this checkout: a leftover viewer/dist from an older build would
# otherwise be embedded silently (0.1.1 first shipped a viewer without live typing this way).
if command -v npm >/dev/null 2>&1; then
  (cd viewer && npm ci --silent && npm run --silent build) >&2 || { echo "viewer build failed" >&2; exit 1; }
else
  echo "warning: npm not found; embedding the existing viewer/dist as is" >&2
fi
TAGS=()
[ -f viewer/dist/index.html ] && TAGS=(-tags embedviewer) || echo "warning: viewer/dist missing; binaries serve without the viewer" >&2
LDFLAGS="-s -w -X github.com/lcommit/codeshow/internal/server.Version=$VERSION"
for os in linux darwin; do
  for arch in amd64 arm64; do
    d=$STAGE/$os-$arch
    mkdir -p "$d"
    CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath ${TAGS[@]+"${TAGS[@]}"} -ldflags "$LDFLAGS" \
      -o "$d/codeshow" ./cmd/codeshow
  done
done

# --- tarballs (Homebrew) ---------------------------------------------------------------------
for os in linux darwin; do
  for arch in amd64 arm64; do
    name=codeshow-$VERSION-$os-$arch
    t=$STAGE/tar/$name
    mkdir -p "$t/bin" "$t/share/nvim/site/pack/codeshow/start"
    cp "$STAGE/$os-$arch/codeshow" "$t/bin/"
    cp -R "$PLUG" "$t/share/nvim/site/pack/codeshow/start/"
    cp LICENSE NOTICE "$t/"
    # Reproducible-ish: fixed owner and sorted names.
    (cd "$STAGE/tar" && COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata --uid 0 --gid 0 -czf "$ROOT/$OUT/$name.tar.gz" "$name" 2>/dev/null ||
      COPYFILE_DISABLE=1 tar --owner=0 --group=0 -czf "$ROOT/$OUT/$name.tar.gz" "$name")
  done
done

# --- .deb / .rpm -----------------------------------------------------------------------------
cp LICENSE NOTICE packaging/linux/postinstall.sh "$STAGE/"
for arch in amd64 arm64; do
  s=$STAGE/linux-$arch-nfpm
  mkdir -p "$s/site"
  cp "$STAGE/linux-$arch/codeshow" "$s/codeshow"
  cp -R "$STAGE/plugin-site/pack" "$s/site/"
  cp "$STAGE/LICENSE" "$STAGE/NOTICE" "$STAGE/postinstall.sh" "$s/"
  cfg=$(cat packaging/linux/nfpm.yaml)
  cfg=${cfg//'${PKG_ARCH}'/$arch}
  cfg=${cfg//'${PKG_VERSION}'/$VERSION}
  cfg=${cfg//'${STAGE}'/$ROOT/$s}
  printf '%s\n' "$cfg" > "$s/nfpm.yaml"
  for fmt in deb rpm; do
    nfpm package --config "$s/nfpm.yaml" --packager "$fmt" --target "$OUT/" >/dev/null
  done
done

# --- Homebrew formula --------------------------------------------------------------------------
sha() {
  if command -v shasum >/dev/null 2>&1; then shasum -a 256 "$1" | cut -d' ' -f1
  else sha256sum "$1" | cut -d' ' -f1; fi
}
formula=$(cat packaging/homebrew/codeshow.rb.in)
formula=${formula//@VERSION@/$VERSION}
for os in linux darwin; do
  for arch in amd64 arm64; do
    f=codeshow-$VERSION-$os-$arch.tar.gz
    if [ "$LOCAL" = 1 ]; then url="file://$ROOT/$OUT/$f"; else url="$URL_BASE/$f"; fi
    formula=${formula//@URL_${os}_${arch}@/$url}
    formula=${formula//@SHA_${os}_${arch}@/$(sha "$OUT/$f")}
  done
done
printf '%s\n' "$formula" > "$OUT/homebrew/codeshow.rb"

# --- RPM spec for Copr (repackages the Linux tarballs) ------------------------------------------
mkdir -p "$OUT/rpm"
spec=$(cat packaging/rpm/codeshow.spec.in)
spec=${spec//@VERSION@/$VERSION}
RPMVERSION=$(printf %s "$VERSION" | tr - "~")   # RPM sorts 1.0~rc before 1.0
spec=${spec//@RPMVERSION@/$RPMVERSION}
spec=${spec//@URLBASE@/$URL_BASE}
spec=${spec//@DATE@/$(LC_ALL=C date -u '+%a %b %d %Y')}
printf '%s\n' "$spec" > "$OUT/rpm/codeshow.spec"

rm -rf "$STAGE"
(cd "$OUT" && for f in *.deb *.rpm *.tar.gz; do printf '%s  %s\n' "$(sha "$f")" "$f"; done > SHA256SUMS)
echo "codeshow $VERSION packages in $OUT/:"
ls -l "$OUT" "$OUT/homebrew" | sed 's/^/  /'
