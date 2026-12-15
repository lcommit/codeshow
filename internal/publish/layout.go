package publish

import (
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io/fs"
	"sort"
	"strings"
)

// Layout of the Pages branch (D138):
//
//	index.html, …        the landing page ([publish] site_dir), or a small forwarding page
//	view/                the viewer bundle; view/site.json says {"data": "../"}
//	snapshots/<hash>/    frozen snapshots (kept across publishes)
//	CNAME                kept if present
//
// The root page owns "/", so a link like /#s=<hash> or /#live=<id> (the layout before D138, when the
// viewer was at the root) reaches the root page, which forwards it to view/ with the fragment.
const (
	ViewerPath = "view"
	// viewerSiteJSON replaces the bundle's site.json in view/: snapshots/ and live/ are one level up.
	viewerSiteJSON = `{"mode":"static","data":"../"}` + "\n"
)

// forwardScript sends /#s=…, /#live=… and /#c=… (a comment link) to view/ with the same fragment, on load and when such a
// link is pasted while the page is open (hashchange). Any other fragment (an anchor on the landing
// page) stays put. site/build.mjs inlines the same script in the landing page (site/test/e2e.mjs
// checks they are identical).
const forwardScript = `(function(){function f(){var h=location.hash,p=new URLSearchParams(h.slice(1));if(p.has("s")||p.has("live")||p.has("c")){location.replace("view/"+h);}}f();addEventListener("hashchange",f);})();`

// ForwarderHTML is the root index.html written when no landing page is configured.
func ForwarderHTML() []byte {
	sum := sha256.Sum256([]byte(forwardScript))
	csp := fmt.Sprintf("default-src 'none'; script-src 'sha256-%s'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'", base64.StdEncoding.EncodeToString(sum[:]))
	return []byte(`<!doctype html>
<!-- codeshow: forwards old links (/#s=<hash>, /#live=<id>) to the viewer in view/. Written by codeshow publish. -->
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer">
<meta http-equiv="Content-Security-Policy" content="` + csp + `">
<title>codeshow</title>
<script>` + forwardScript + `</script>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:40rem;margin:3rem auto;padding:0 1rem;color:#e8eefc;background:#0a1630}a{color:#7cc4ff}</style>
</head>
<body>
<h1>codeshow</h1>
<p>Code shared with <a href="https://github.com/lcommit/codeshow">codeshow</a>. Snapshot links look like <code>…/view/#s=&lt;hash&gt;</code>.</p>
</body>
</html>
`)
}

// siteFiles lists the regular files of a landing-page build, skipping view/ (publish installs its
// own viewer there), .git/ and .nojekyll (publish writes it). Other dotfiles are listed, so the
// review shows them and the exclusion rules see them.
func siteFiles(site fs.FS) ([]string, error) {
	var out []string
	err := fs.WalkDir(site, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "." {
			return nil
		}
		if d.IsDir() && path == ViewerPath {
			return fs.SkipDir
		}
		if d.IsDir() && path == ".git" {
			return fs.SkipDir
		}
		if d.Type().IsRegular() && path != ".nojekyll" {
			out = append(out, path)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// viewerFiles lists the regular files of the viewer bundle, skipping a snapshots/ folder.
func viewerFiles(viewer fs.FS) ([]string, error) {
	var out []string
	err := fs.WalkDir(viewer, ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if path == "snapshots" && d.IsDir() {
			return fs.SkipDir
		}
		if d.Type().IsRegular() {
			out = append(out, path)
		}
		return nil
	})
	sort.Strings(out)
	return out, err
}

// viewerTarget maps a bundle path to its place on the Pages branch.
func viewerTarget(path string) string { return ViewerPath + "/" + strings.TrimPrefix(path, "./") }
