package publish

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/lcommit/codeshow/internal/review"
)

// Without an approval from the interactive review, nothing runs (not even git).
func TestExecuteRefusesWithoutApproval(t *testing.T) {
	p := &Plan{Summary: &review.Summary{Title: "x"}}
	if err := Execute(context.Background(), p, review.Approval{}, io.Discard); err == nil {
		t.Fatal("published without approval")
	}
}

// The forwarder's CSP allows exactly its own inline script.
func TestForwarderCSPMatchesScript(t *testing.T) {
	html := string(ForwarderHTML())
	m := regexp.MustCompile(`<script>(.*)</script>`).FindStringSubmatch(html)
	if m == nil {
		t.Fatal("no inline script")
	}
	sum := sha256.Sum256([]byte(m[1]))
	if !strings.Contains(html, "script-src 'sha256-"+base64.StdEncoding.EncodeToString(sum[:])+"'") {
		t.Fatal("CSP hash does not match the inline script")
	}
	if !strings.Contains(m[1], `p.has("s")||p.has("live")`) || !strings.Contains(m[1], `location.replace("view/"+h)`) {
		t.Fatalf("forwarder script: %s", m[1])
	}
}

// A landing-page build's own view/ is not copied (publish installs the reviewed viewer there).
func TestSiteFilesSkipsView(t *testing.T) {
	site := fstest.MapFS{
		"index.html":                  {Data: []byte("x")},
		"assets/site.css":             {Data: []byte("x")},
		"view/index.html":             {Data: []byte("x")},
		"snapshots/abc/manifest.json": {Data: []byte("x")},
		".nojekyll":                   {Data: nil},
	}
	got, err := siteFiles(site)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "assets/site.css,index.html,snapshots/abc/manifest.json" {
		t.Fatalf("siteFiles: %v", got)
	}
}
