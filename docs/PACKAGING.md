# Packaging

codeshow is installed with Homebrew (macOS, Linux), apt (Debian, Ubuntu) or dnf (Fedora). No
Windows packages for now. Every package carries both pieces:

| | Linux (.deb, .rpm) | Homebrew |
|---|---|---|
| Program | `/usr/bin/codeshow` | `$(brew --prefix)/bin/codeshow` |
| Neovim plugin | `/usr/share/nvim/site/pack/codeshow/start/codeshow` | `$(brew --prefix)/share/nvim/site/pack/codeshow/start/codeshow` |
| Neovim finds it | by itself: `/usr/share` is in the default `$XDG_DATA_DIRS`, so `/usr/share/nvim/site` is on the default `'packpath'` | no: `codeshow setup` adds one guarded line to `init.lua` |
| After installing | the post-install message says: run `codeshow setup` | the formula's caveats say: run `codeshow setup` |

Package managers must not edit files in anyone's home directory (root scriptlets, Homebrew's
sandbox), so connecting Neovim is the first step of `codeshow setup`, not of the install
(DECISIONS D58). Plugin files are the repository's `lua/`, `plugin/` and `doc/` (with generated
`doc/tags`). The binaries are static (CGO off) and embed the viewer, so `codeshow serve` works
from any package.

## Building locally

```sh
scripts/package.sh                    # version from the tag on HEAD, else 0.1.0-dev.<commit>
scripts/package.sh --version 0.2.0    # a release
scripts/package.sh --local            # formula URLs point at dist/pkg (file://) to test it here
```

Needs Go and, for `doc/tags`, Neovim. nfpm is taken from `$NFPM`, then `PATH`, then
`go run github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2`. Output in `dist/pkg/`:

| File | What |
|---|---|
| `codeshow_<v>_{amd64,arm64}.deb` | Debian/Ubuntu packages (`~` replaces `-` in pre-release versions, so they sort first) |
| `codeshow-<v>-1.{x86_64,aarch64}.rpm` | Fedora packages (nfpm) |
| `codeshow-<v>-{darwin,linux}-{amd64,arm64}.tar.gz` | `bin/`, `share/nvim/site/pack/…`, LICENSE, NOTICE: what Homebrew and the Copr spec download |
| `homebrew/codeshow.rb` | the formula, with URLs and SHA-256 sums filled in |
| `rpm/codeshow.spec` | the spec for Copr (repackages the Linux tarballs) |
| `SHA256SUMS` | |

## Testing the packages

```sh
test/packaging/linux-install.sh [arm64|amd64]   # .deb in Debian, .rpm in Fedora containers; plugin loads with no config; clean removal
test/packaging/repos-test.sh [arm64|amd64]      # signed apt repo → apt install; Copr spec → SRPM → RPM → install
(cd test/e2e/onboarding && go run . -bin "$(command -v codeshow)" -mode single)  # install → setup → :Codeshow start, end to end
```

The Homebrew formula, on a Mac, fully undoable (Homebrew 7 only installs formulae from a tap):

```sh
scripts/package.sh --local
brew tap-new --no-git codeshow-local/test
cp dist/pkg/homebrew/codeshow.rb "$(brew --repository codeshow-local/test)/Formula/"
brew install codeshow-local/test/codeshow && brew test codeshow-local/test/codeshow
# … try it (with a scratch HOME if you already use codeshow) …
brew uninstall codeshow && brew untap codeshow-local/test
```

## Publishing (the owner's steps)

Nothing here has been done; nothing in this repository uploads or publishes anything.

### 1. A release

1. Tag and build: `git tag v0.2.0 && scripts/package.sh --version 0.2.0`.
2. Create the GitHub release with every file in `dist/pkg/` (not `homebrew/`, `rpm/`):
   `gh release create v0.2.0 dist/pkg/*.deb dist/pkg/*.rpm dist/pkg/*.tar.gz dist/pkg/SHA256SUMS`.
   The formula and the spec point at these URLs (`--url-base` changes that).

From then on, `sudo apt install ./codeshow_0.2.0_amd64.deb` and
`sudo dnf install ./codeshow-0.2.0-1.x86_64.rpm` work with the downloaded files.

### 2. Homebrew tap

1. Create the public repository `lcommit/homebrew-codeshow` (the `homebrew-` prefix is
   what makes `brew install lcommit/codeshow/codeshow` work).
2. Copy `dist/pkg/homebrew/codeshow.rb` to `Formula/codeshow.rb` in it, commit, push.
3. Check it as a user would: `brew install lcommit/codeshow/codeshow`,
   `brew test codeshow`, `brew audit --strict codeshow`.
4. Each release: run `scripts/package.sh --version …` and copy the new formula.

The formula installs the prebuilt binary (no Go toolchain needed, the viewer is embedded) for
macOS and Linux, arm64 and Intel.

### 3. apt repository

`sudo apt install ./file.deb` works without a repository, but gets no updates. For
`apt install codeshow` with updates, publish a signed static repository:

1. Create a signing key once and keep it offline:
   `gpg --quick-gen-key "codeshow apt repository <you@example.com>" ed25519 sign 3y`.
2. Create a repository for the static files, e.g. `lcommit/codeshow-apt` served by GitHub
   Pages (or any static host).
3. Each release, on Linux (needs `apt-utils` and `gpg`):
   `scripts/apt-repo.sh <clone of codeshow-apt> <key fingerprint>`, then commit and push. It adds
   the new .debs to `pool/`, rewrites the indexes and signs them (`InRelease`, `Release.gpg`),
   and exports the public key as `codeshow-archive-keyring.gpg`.
4. Users:

   ```sh
   sudo install -d /etc/apt/keyrings
   sudo curl -fsSLo /etc/apt/keyrings/codeshow.gpg https://lcommit.github.io/codeshow-apt/codeshow-archive-keyring.gpg
   echo "deb [signed-by=/etc/apt/keyrings/codeshow.gpg] https://lcommit.github.io/codeshow-apt stable main" |
     sudo tee /etc/apt/sources.list.d/codeshow.list
   sudo apt update && sudo apt install codeshow
   ```

Test 2 above (`repos-test.sh`) runs steps 3–4 in a container with a throwaway key and a
`file://` URL, and checks that a tampered index is refused. A Launchpad PPA is not an option
without building from source on Launchpad (no network for Go modules), so it is not used.

### 4. Fedora Copr

Copr builds from source RPMs. `dist/pkg/rpm/codeshow.spec` repackages the release tarballs, so
the build needs no network and no Go.

1. Sign in at <https://copr.fedorainfracloud.org> with a Fedora account, and create the project
   `codeshow` with the Fedora chroots you want (x86_64 and aarch64), or with copr-cli:
   `copr-cli create codeshow --chroot fedora-43-x86_64 --chroot fedora-43-aarch64` (plus newer
   releases as they come).
2. Each release (after step 1, so the tarball URLs exist), on Fedora or in a container:

   ```sh
   cp dist/pkg/codeshow-*-linux-*.tar.gz ~/rpmbuild/SOURCES/
   rpmbuild -bs dist/pkg/rpm/codeshow.spec
   copr-cli build codeshow ~/rpmbuild/SRPMS/codeshow-*.src.rpm
   ```

3. Users: `sudo dnf copr enable lcommit/codeshow && sudo dnf install codeshow`.

Test 2 above builds the source RPM and the binary RPM from the spec in a Fedora container and
installs the result.
