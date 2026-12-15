// Package secrets finds tokens written into ordinary files (`API_KEY = "sk-…"` in config.py):
// high-confidence formats only, so a hit almost always is a real credential. It never returns the
// matched value: a hit is a line number and a rule name, which is all anyone is ever shown.
//
// The Neovim plugin carries the same rules as Lua patterns (lua/codeshow/secrets.lua). Each Go
// expression below has exactly one Lua pattern with the same meaning, in the same order;
// TestRulesMatchLua checks the ids, names, anchors and pattern counts, and TestLuaAgrees runs one
// fixture file through both and compares every hit.
//
// How a match is found (same in both languages, so they agree):
//   - every rule has one or more patterns for the token itself (no boundaries inside them);
//   - a match counts only if the byte before the token is not in Front and the byte after it is
//     not in Back (when those are set);
//   - a match whose tail (the last Tail bytes) looks like a placeholder is ignored: fewer than 6
//     distinct characters ("xxxx…", "0000…"), or "EXAMPLE", "abcdefgh", "12345678" in it.
//
// Patterns never contain a newline or a space class that could cross one, so a whole file can be
// searched at once and a hit's line is the number of newlines before it, plus one.
package secrets

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"sort"
	"strings"
)

// Rule is one token format.
type Rule struct {
	ID      string   // stable id ("openai")
	Name    string   // what the streamer is shown ("OpenAI API key")
	Anchors []string // every match starts with one of these (after lowering, when CI), except for
	// discord-bot, whose anchor is inside it; the Lua side searches only at anchors
	Res   []*regexp.Regexp
	Group int    // submatch holding the token (0 = the whole match)
	Front string // character class (regexp syntax, no brackets) that must not precede the token
	Back  string // … that must not follow it
	Tail  int    // length of the part checked for placeholders
	CI    bool   // case-insensitive (the Lua side lowers the text first)

	front, back *[256]bool
}

const (
	word     = `A-Za-z0-9_`
	wordDash = `A-Za-z0-9_\-`
)

func re(s string) *regexp.Regexp { return regexp.MustCompile(s) }

// Rules is the list, in the order hits are reported for one line.
var Rules = []*Rule{
	{ID: "github", Name: "GitHub token", Anchors: []string{"gh"},
		Res: []*regexp.Regexp{re(`gh[pousr]_[A-Za-z0-9]{36}`)}, Front: word, Back: word, Tail: 36},
	{ID: "github-fine-grained", Name: "GitHub fine-grained token", Anchors: []string{"github_pat_"},
		Res: []*regexp.Regexp{re(`github_pat_[A-Za-z0-9_]{50,}`)}, Front: word, Back: word, Tail: 50},
	{ID: "anthropic", Name: "Anthropic API key", Anchors: []string{"sk-ant-"},
		Res: []*regexp.Regexp{re(`sk-ant-[a-z0-9]+-[A-Za-z0-9_\-]{32,}`)}, Front: word, Back: wordDash, Tail: 32},
	{ID: "openai", Name: "OpenAI API key", Anchors: []string{"sk-"},
		Res: []*regexp.Regexp{
			re(`sk-proj-[A-Za-z0-9_\-]{40,}`),
			re(`sk-svcacct-[A-Za-z0-9_\-]{40,}`),
			re(`sk-admin-[A-Za-z0-9_\-]{40,}`),
			re(`sk-[A-Za-z0-9]{48}`),
		}, Front: word, Back: wordDash, Tail: 40},
	{ID: "aws-access-key-id", Name: "AWS access key ID", Anchors: []string{"AKIA", "ASIA"},
		Res: []*regexp.Regexp{re(`AKIA[A-Z0-9]{16}`), re(`ASIA[A-Z0-9]{16}`)}, Front: word, Back: word, Tail: 16},
	{ID: "aws-secret-access-key", Name: "AWS secret access key", Anchors: []string{"aws"}, CI: true, Group: 1,
		Res: []*regexp.Regexp{
			re(`(?i)aws_?secret_?access_?key["']?[ \t]*[:=]=?>?[ \t]*["']?([A-Za-z0-9/+=]{40})`),
			re(`(?i)aws_?secret_?key["']?[ \t]*[:=]=?>?[ \t]*["']?([A-Za-z0-9/+=]{40})`),
		}, Back: `A-Za-z0-9/+=`, Tail: 40},
	{ID: "google-api-key", Name: "Google API key", Anchors: []string{"AIza"},
		Res: []*regexp.Regexp{re(`AIza[A-Za-z0-9_\-]{35}`)}, Front: word, Back: wordDash, Tail: 35},
	{ID: "slack-token", Name: "Slack token", Anchors: []string{"xox"},
		Res: []*regexp.Regexp{re(`xox[abprs]-[0-9]{6,}-[A-Za-z0-9\-]{10,}`)}, Front: word, Back: wordDash, Tail: 10},
	{ID: "slack-webhook", Name: "Slack webhook URL", Anchors: []string{"hooks.slack.com/"},
		Res: []*regexp.Regexp{
			re(`hooks\.slack\.com/services/[A-Za-z0-9_/+\-]{20,}`),
			re(`hooks\.slack\.com/workflows/[A-Za-z0-9_/+\-]{20,}`),
			re(`hooks\.slack\.com/triggers/[A-Za-z0-9_/+\-]{20,}`),
		}, Front: word, Back: `A-Za-z0-9_/+\-`, Tail: 20},
	{ID: "stripe", Name: "Stripe live key", Anchors: []string{"sk_live_", "rk_live_"},
		Res: []*regexp.Regexp{re(`sk_live_[A-Za-z0-9]{20,}`), re(`rk_live_[A-Za-z0-9]{20,}`)}, Front: word, Back: word, Tail: 20},
	{ID: "sendgrid", Name: "SendGrid API key", Anchors: []string{"SG."},
		Res: []*regexp.Regexp{re(`SG\.[A-Za-z0-9_\-]{22}\.[A-Za-z0-9_\-]{43}`)}, Front: word, Back: wordDash, Tail: 43},
	{ID: "twilio", Name: "Twilio API key", Anchors: []string{"SK"},
		Res: []*regexp.Regexp{re(`SK[0-9a-f]{32}`)}, Front: word, Back: word, Tail: 32},
	{ID: "npm", Name: "npm token", Anchors: []string{"npm_"},
		Res: []*regexp.Regexp{re(`npm_[A-Za-z0-9]{36}`)}, Front: word, Back: word, Tail: 36},
	{ID: "pypi", Name: "PyPI token", Anchors: []string{"pypi-"},
		Res: []*regexp.Regexp{re(`pypi-AgEIcHlwaS5vcmc[A-Za-z0-9_\-]{50,}`)}, Front: word, Back: wordDash, Tail: 50},
	{ID: "huggingface", Name: "Hugging Face token", Anchors: []string{"hf_"},
		Res: []*regexp.Regexp{re(`hf_[A-Za-z]{34}`)}, Front: word, Back: word, Tail: 34},
	{ID: "gitlab", Name: "GitLab token", Anchors: []string{"glpat-"},
		Res: []*regexp.Regexp{re(`glpat-[A-Za-z0-9_\-]{20,}`)}, Front: word, Back: wordDash, Tail: 20},
	{ID: "discord-bot", Name: "Discord bot token", Anchors: []string{"."},
		Res: []*regexp.Regexp{
			re(`[MNO][A-Za-z0-9_\-]{23,25}\.[A-Za-z0-9_\-]{6}\.[A-Za-z0-9_\-]{27,}`),
		}, Front: wordDash, Back: wordDash, Tail: 27},
	{ID: "codeshow", Name: "codeshow key", Anchors: []string{"cs_"},
		Res: []*regexp.Regexp{
			re(`cs_live_[a-z2-7]{20,}`), re(`cs_tmp_[a-z2-7]{20,}`), re(`cs_dsc_[a-z2-7]{20,}`), re(`cs_act_[a-z2-7]{20,}`),
		}, Front: word, Back: word, Tail: 20},
	{ID: "private-key", Name: "private key", Anchors: []string{"-----BEGIN ", "PuTTY-User-Key-File-"},
		Res: []*regexp.Regexp{re(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY`), re(`PuTTY-User-Key-File-`)}},
}

func class(c string) *[256]bool {
	if c == "" {
		return nil
	}
	r := regexp.MustCompile(`^[` + c + `]$`)
	var t [256]bool
	for i := 0; i < 256; i++ {
		t[i] = r.Match([]byte{byte(i)})
	}
	return &t
}

func init() {
	for _, r := range Rules {
		r.front, r.back = class(r.Front), class(r.Back)
	}
}

// Hit is one finding: a line (1-based) and the rule that matched. Never the value.
type Hit struct {
	Line int    `json:"line"`
	Rule string `json:"rule"` // Rule.ID
	Name string `json:"name"` // Rule.Name
}

// Placeholder reports whether a token's tail looks like a placeholder rather than a key.
func Placeholder(tail string) bool {
	seen := map[byte]bool{}
	for i := 0; i < len(tail); i++ {
		seen[tail[i]] = true
	}
	if len(seen) < 6 {
		return true
	}
	l := strings.ToLower(tail)
	return strings.Contains(tail, "EXAMPLE") || strings.Contains(l, "abcdefgh") || strings.Contains(l, "12345678")
}

// Scan returns the hits in b, sorted by line, then by rule order; one per line and rule.
func Scan(b []byte) []Hit {
	hits, _ := scan(b, false)
	return hits
}

// MaxFPs: matches fingerprinted one by one (as lua/codeshow/secrets.lua M.MAX_FPS).
const MaxFPs = 256

// ScanFP is Scan plus the matches' fingerprints, exactly as the plugin computes them: rule id +
// ":" + sha256 of the matched value, in order of position; past MaxFPs, "many:" + sha256 of b
// stands for the rest. What the streamer allowed is remembered by these (never the values).
func ScanFP(b []byte) ([]Hit, map[string]bool) {
	return scan(b, true)
}

type match struct{ s, e, rule int }

func scan(b []byte, wantFP bool) ([]Hit, map[string]bool) {
	var hits []Hit
	var found []match
	seen := map[[2]int]bool{}
	var lower []byte
	for ri, r := range Rules {
		text := b
		if r.CI {
			if lower == nil {
				lower = bytes.ToLower(b)
			}
			text = lower
		}
		ok := false
		for _, a := range r.Anchors {
			if bytes.Contains(text, []byte(a)) {
				ok = true
				break
			}
		}
		if !ok {
			continue
		}
		for _, x := range r.Res {
			for _, m := range x.FindAllSubmatchIndex(b, -1) {
				s, e := m[2*r.Group], m[2*r.Group+1]
				if r.front != nil && s > 0 && r.front[b[s-1]] {
					continue
				}
				if r.back != nil && e < len(b) && r.back[b[e]] {
					continue
				}
				if r.Tail > 0 {
					t := e - r.Tail
					if t < s {
						t = s
					}
					if Placeholder(string(b[t:e])) {
						continue
					}
				}
				found = append(found, match{s, e, ri})
				line := bytes.Count(b[:s], []byte{'\n'}) + 1
				k := [2]int{line, ri}
				if !seen[k] {
					seen[k] = true
					hits = append(hits, Hit{Line: line, Rule: r.ID, Name: r.Name})
				}
			}
		}
	}
	var fps map[string]bool
	if wantFP {
		fps = map[string]bool{}
		sort.SliceStable(found, func(i, j int) bool { return found[i].s < found[j].s })
		for i, f := range found {
			if i < MaxFPs {
				h := sha256.Sum256(b[f.s:f.e])
				fps[Rules[f.rule].ID+":"+hex.EncodeToString(h[:])] = true
			} else {
				h := sha256.Sum256(b)
				fps["many:"+hex.EncodeToString(h[:])] = true
				break
			}
		}
	}
	order := map[string]int{}
	for i, r := range Rules {
		order[r.ID] = i
	}
	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].Line != hits[j].Line {
			return hits[i].Line < hits[j].Line
		}
		return order[hits[i].Rule] < order[hits[j].Rule]
	})
	return hits, fps
}
