# site: the codeshow landing page

A hand-written static page for GitHub Pages (no framework): what codeshow is, the four everyday
Neovim commands, a step-by-step guide (install → setup → add files → share the link → 4½ find it
again → stop and archive → remove a file; one step at a time, with only the instructions that fit
the reader's system and setup; every step shown without JavaScript), what is never shared,
servers, docs and licence, with the real viewer embedded on a sample snapshot.

```sh
scripts/build-site.sh                                   # → site/dist (builds the viewer first)
node viewer/test/serve.mjs site/dist 8470 codeshow      # preview at http://127.0.0.1:8470/codeshow/ (Ctrl-C to stop)
node site/test/e2e.mjs                                  # the browser test (needs Playwright; see the file)
```

```
site.config.json   "repo": the GitHub URL every link is built from (change it here only);
                   "branch" for doc links; "siteUrl" ("" = https://OWNER.github.io/REPO/, used
                   for og:image and the canonical link); "sampleTime" for the sample snapshot;
                   optional "hostedServer" (https://…) adds a hosted choice to the setup step
src/index.html     the page ({{…}} placeholders filled by build.mjs)
src/coming-soon.html  the "Coming soon" block (throwaway sessions): edit or empty it here
src/style.css, src/main.js, src/fonts/ (Manrope, JetBrains Mono; OFL), src/img/
sample/            the project frozen into the sample snapshot the embedded viewer shows
build.mjs          → dist/: index.html, assets/, view/ (the viewer), snapshots/<sample>/
tools/screens.mjs  viewer screenshots (scratch server + Playwright) → src/img/viewer-*.webp
tools/og.mjs       social card and touch icon (tools/og.html) → src/img/og.png, apple-touch-icon.png
test/e2e.mjs       Chromium, Firefox, WebKit, iPhone SE/13, Pixel 7; writes docs/screens/landing-*
```

`site/dist` has the same layout `codeshow publish` writes (docs/DECISIONS.md D138): the page at
the root forwards `#s=…` / `#live=…` links to `view/`. To publish it with snapshots, set
`[publish] site_dir` to the built `site/dist`; or push `site/dist` to a Pages branch yourself.
The page makes no requests to any other origin (its CSP says so too).
