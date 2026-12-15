// Package exclude holds the rules for files that must never leave the streamer's machine. The
// Neovim plugin applies the same rules client-side (lua/codeshow/exclude.lua); the server
// enforces them again so a buggy or modified client cannot publish a secret by accident.
// Keep both lists in sync (TestRulesMatchLua checks this).
package exclude

import (
	"bytes"
	"fmt"
	"path"
	"regexp"
	"strings"
)

// MaxFileSize is the default per-file limit (1 MiB). Larger files are excluded.
const MaxFileSize = 1 << 20

// Reason explains why a path or content is excluded; empty means allowed.
type Reason string

// DirNames are folder names whose whole subtree is excluded.
var DirNames = []string{".git", ".hg", ".svn", ".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker"}

// Patterns are matched case-insensitively against the base name of every path.
// "x*" = prefix, "*x" = suffix, otherwise exact.
var Patterns = []string{
	// SPEC: .env*, *.pem, *.key, id_*, secrets*, credentials*
	".env*", "*.pem", "*.key", "id_*", "secrets*", "credentials*",
	// Same family, recorded in docs/DECISIONS.md (D13).
	"*.p12", "*.pfx", "*.jks", "*.keystore", "*.kdbx", "*.asc", "*.gpg",
	"*.tfstate", "*.tfstate.backup", "*.tfvars",
	".netrc", "_netrc", ".npmrc", ".pypirc", ".pgpass", ".htpasswd", ".git-credentials",
	"*.ovpn", "*.mobileprovision",
	// Review (D39): shell/REPL histories and cloud SDK credential files.
	"*_history", "application_default_credentials.json",
}

func matchName(pattern, name string) bool {
	switch {
	case strings.HasPrefix(pattern, "*"):
		return strings.HasSuffix(name, pattern[1:])
	case strings.HasSuffix(pattern, "*"):
		return strings.HasPrefix(name, pattern[:len(pattern)-1])
	default:
		return name == pattern
	}
}

// Rules is a rule set: the built-in rules plus extra patterns from config.
type Rules struct {
	Extra       []string // extra name patterns (same syntax as Patterns) or path globs (contain '/')
	MaxFileSize int64
}

// Default returns the built-in rules.
func Default() *Rules { return &Rules{MaxFileSize: MaxFileSize} }

// Path returns a reason if the path (manifest form, '/'-separated) must be excluded. The name
// patterns apply to folder names too: everything under secrets/, credentials/ or .env/ stays home.
func (r *Rules) Path(p string) Reason {
	segs := strings.Split(p, "/")
	for _, seg := range segs[:len(segs)-1] {
		ls := strings.ToLower(seg)
		for _, d := range DirNames {
			if ls == d {
				return Reason("inside " + d + "/")
			}
		}
		for _, pat := range Patterns {
			if matchName(pat, ls) {
				return Reason("inside a folder matching " + pat)
			}
		}
	}
	name := strings.ToLower(segs[len(segs)-1])
	for _, pat := range Patterns {
		if matchName(pat, name) {
			return Reason("name matches " + pat)
		}
	}
	if r != nil {
		for _, pat := range r.Extra {
			pat = strings.ToLower(pat)
			if strings.Contains(pat, "/") {
				if ok, _ := path.Match(pat, strings.ToLower(p)); ok {
					return Reason("path matches " + pat)
				}
			} else if matchName(pat, name) {
				return Reason("name matches " + pat)
			}
		}
	}
	return ""
}

// privateKeyRe matches any PEM/OpenSSH/PGP private key header ("-----BEGIN … PRIVATE KEY"),
// plus PuTTY key files.
var privateKeyRe = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY|PuTTY-User-Key-File-`)

// Content returns a reason if the bytes must not be shared: too large, binary (a NUL byte in
// the first 8000 bytes, as git decides), or containing a PEM/OpenSSH/PGP private key block.
func (r *Rules) Content(b []byte) Reason {
	max := int64(MaxFileSize)
	if r != nil && r.MaxFileSize > 0 {
		max = r.MaxFileSize
	}
	if int64(len(b)) > max {
		return Reason(fmt.Sprintf("larger than %d bytes", max))
	}
	head := b
	if len(head) > 8000 {
		head = head[:8000]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return "binary"
	}
	if privateKeyRe.Match(b) {
		return "contains a private key"
	}
	return ""
}

// SiteContent is Content for the files of a landing page that `codeshow publish` puts at the
// Pages root ([publish] site_dir): the same size limit and private-key check, but binary files
// are allowed, because a built site has fonts and images (D143).
func (r *Rules) SiteContent(b []byte) Reason {
	max := int64(MaxFileSize)
	if r != nil && r.MaxFileSize > 0 {
		max = r.MaxFileSize
	}
	if int64(len(b)) > max {
		return Reason(fmt.Sprintf("larger than %d bytes", max))
	}
	if privateKeyRe.Match(b) {
		return "contains a private key"
	}
	return ""
}
