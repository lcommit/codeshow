package secrets

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Fake generates n characters of a class from a fixed PRNG (tests only; never a real token).
type Fake struct{ s uint64 }

var classes = map[string]string{
	"A": "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789",
	"U": "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789",
	"L": "abcdefghijklmnopqrstuvwxyz",
	"Z": "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz",
	"H": "0123456789abcdef",
	"B": "abcdefghijklmnopqrstuvwxyz234567",
	"D": "0123456789",
	"S": "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789/+",
	"W": "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789_-",
}

func (f *Fake) Chars(class string, n int) string {
	set := classes[class]
	var b strings.Builder
	for i := 0; i < n; i++ {
		f.s = f.s*6364136223846793005 + 1442695040888963407
		b.WriteByte(set[(f.s>>33)%uint64(len(set))])
	}
	return b.String()
}

var tmpl = regexp.MustCompile(`\{\{([^|}]*)\|([A-Z])\|(\d+)\}\}`)

// expandFixture returns the fixture text and, per line, the rule ids expected ("#=> …").
func expandFixture(t *testing.T) (string, map[int][]string) {
	b, err := os.ReadFile("testdata/fixture.txt")
	if err != nil {
		t.Fatal(err)
	}
	f := &Fake{s: 20261215}
	text := tmpl.ReplaceAllStringFunc(string(b), func(m string) string {
		p := tmpl.FindStringSubmatch(m)
		n, _ := strconv.Atoi(p[3])
		return p[1] + f.Chars(p[2], n)
	})
	text = strings.ReplaceAll(text, `é`, "é")
	want := map[int][]string{}
	for i, line := range strings.Split(text, "\n") {
		if j := strings.Index(line, "#=> "); j >= 0 && !strings.HasPrefix(line, "#") {
			ids := strings.Fields(line[j+4:])
			if len(ids) == 1 && ids[0] == "-" {
				ids = nil
			}
			want[i+1] = ids
		}
	}
	return text, want
}

func byLine(hits []Hit) map[int][]string {
	out := map[int][]string{}
	for _, h := range hits {
		out[h.Line] = append(out[h.Line], h.Rule)
	}
	return out
}

func TestFixture(t *testing.T) {
	text, want := expandFixture(t)
	got := byLine(Scan([]byte(text)))
	for line, ids := range want {
		if strings.Join(got[line], " ") != strings.Join(ids, " ") {
			t.Errorf("line %d: got %v, want %v", line, got[line], ids)
		}
	}
	for line, ids := range got {
		if _, ok := want[line]; !ok {
			t.Errorf("line %d: unexpected hits %v", line, ids)
		}
	}
	// Every rule is exercised by at least one line.
	seen := map[string]bool{}
	for _, ids := range want {
		for _, id := range ids {
			seen[id] = true
		}
	}
	for _, r := range Rules {
		if !seen[r.ID] {
			t.Errorf("rule %s has no fixture line", r.ID)
		}
	}
}

// A hit carries a line and a rule, never the value.
func TestHitHasNoValue(t *testing.T) {
	f := &Fake{s: 7}
	tok := "ghp_" + f.Chars("A", 36)
	hits := Scan([]byte("a\nb = \"" + tok + "\"\n"))
	if len(hits) != 1 || hits[0].Line != 2 || hits[0].Name != "GitHub token" {
		t.Fatalf("hits = %+v", hits)
	}
	j, _ := json.Marshal(hits)
	if strings.Contains(string(j), tok[4:]) || strings.Contains(fmt.Sprintf("%+v", hits), tok[4:]) {
		t.Fatal("the value is in a hit")
	}
}

func TestPlaceholder(t *testing.T) {
	for _, s := range []string{"xxxxxxxxxxxxxxxx", "0000000000000000", "IOSFODNN7EXAMPLE", "abcdefghij123", "a1234567890b", "ababababcdcdcd"} {
		if !Placeholder(s) {
			t.Errorf("%q should be a placeholder", s)
		}
	}
	f := &Fake{s: 9}
	for i := 0; i < 1000; i++ {
		if s := f.Chars("U", 16); Placeholder(s) {
			t.Errorf("random %d looks like a placeholder", i) // never print the string itself
		}
	}
}

// A big file is scanned quickly (bounded by max_file_size, 1 MiB).
func TestScanSpeed(t *testing.T) {
	var b strings.Builder
	for b.Len() < 1<<20 {
		b.WriteString("func (s *Server) handle(w http.ResponseWriter, r *http.Request) { s.mu.Lock(); defer s.mu.Unlock() }\n")
	}
	t0 := time.Now()
	if h := Scan([]byte(b.String())); len(h) != 0 {
		t.Fatalf("hits in plain code: %+v", h)
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("1 MiB took %v", d)
	}
}

// The Lua rules carry the same ids, names, anchors and number of patterns, in the same order.
func TestRulesMatchLua(t *testing.T) {
	b, err := os.ReadFile("../../lua/codeshow/secrets.lua")
	if err != nil {
		t.Skip("plugin not present:", err)
	}
	src := string(b)
	start := strings.Index(src, "M.rules = {")
	end := strings.Index(src[start:], "\n}\n")
	if start < 0 || end < 0 {
		t.Fatal("M.rules not found in secrets.lua")
	}
	block := src[start : start+end]
	entries := regexp.MustCompile(`(?s)\{ id = "([^"]+)", name = "([^"]+)", anchors = \{([^}]*)\}.*?patterns = \{(.*?)\}`).FindAllStringSubmatch(block, -1)
	if len(entries) != len(Rules) {
		t.Fatalf("Lua has %d rules, Go has %d", len(entries), len(Rules))
	}
	for i, e := range entries {
		r := Rules[i]
		if e[1] != r.ID || e[2] != r.Name {
			t.Errorf("rule %d: lua %s %q, go %s %q", i, e[1], e[2], r.ID, r.Name)
		}
		var anchors []string
		for _, q := range regexp.MustCompile(`"([^"]*)"`).FindAllStringSubmatch(e[3], -1) {
			anchors = append(anchors, q[1])
		}
		if strings.Join(anchors, ",") != strings.Join(r.Anchors, ",") {
			t.Errorf("rule %s anchors: lua %v, go %v", r.ID, anchors, r.Anchors)
		}
		if n := strings.Count(e[4], "()") / 2; n != len(r.Res) {
			t.Errorf("rule %s: lua has %d patterns, go %d", r.ID, n, len(r.Res))
		}
	}
}

// The fixture gives exactly the same hits in Lua (real headless Neovim) and Go.
func TestLuaAgrees(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	root, _ := filepath.Abs("../..")
	text, _ := expandFixture(t)
	dir := t.TempDir()
	in := filepath.Join(dir, "fixture.txt")
	os.WriteFile(in, []byte(text), 0o600)
	// Extra inputs: every fixture line alone, CRLF line ends, no final newline, a file that is
	// only a token, and tokens next to every ASCII punctuation character.
	extra := []string{strings.ReplaceAll(text, "\n", "\r\n"), strings.TrimRight(text, "\n")}
	f := &Fake{s: 42}
	tok := "ghp_" + f.Chars("A", 36)
	extra = append(extra, tok)
	for c := 33; c < 127; c++ {
		extra = append(extra, string(rune(c))+tok+string(rune(c))+"\n"+string(rune(c))+"AKIA"+f.Chars("U", 16)+string(rune(c)))
	}
	// Random text built from token fragments, separators and fake characters: Lua and Go must
	// agree on every one (whether or not anything is found).
	frags := []string{"ghp_", "gho_", "github_pat_", "sk-", "sk-proj-", "sk-ant-api03-", "AKIA", "ASIA", "AIza", "xoxb-", "xoxp-",
		"hooks.slack.com/services/", "sk_live_", "rk_live_", "SG.", "SK", "npm_", "pypi-AgEIcHlwaS5vcmc", "hf_", "glpat-",
		"cs_live_", "cs_tmp_", "M", "N", "O", ".", ".", "-", "_", "/", "+", "=", " ", "\n", "\t", "\"", "'", ":", "aws_secret_access_key = ",
		"AWS_SECRET_KEY: ", "-----BEGIN RSA PRIVATE KEY", "EXAMPLE", "\u00e9"}
	for i := 0; i < 400; i++ {
		var b strings.Builder
		for j := 0; j < 12; j++ {
			f.s = f.s*6364136223846793005 + 1442695040888963407
			switch (f.s >> 40) % 4 {
			case 0:
				b.WriteString(frags[(f.s>>20)%uint64(len(frags))])
			case 1:
				b.WriteString(f.Chars("W", int((f.s>>12)%60)))
			case 2:
				b.WriteString(f.Chars("B", int((f.s>>12)%40)))
			default:
				b.WriteString(f.Chars("D", int((f.s>>12)%14)) + f.Chars("U", int((f.s>>30)%20)))
			}
		}
		extra = append(extra, b.String())
	}
	cases := append([]string{text}, extra...)
	cj, _ := json.Marshal(cases)
	os.WriteFile(filepath.Join(dir, "cases.json"), cj, 0o600)
	out := filepath.Join(dir, "out.json")
	script := `vim.opt.rtp:prepend(` + strconv.Quote(root) + `)
local s = require("codeshow.secrets")
local cases = vim.json.decode(table.concat(vim.fn.readfile(` + strconv.Quote(filepath.Join(dir, "cases.json")) + `, "b"), "\n"))
local res = {}
for i, c in ipairs(cases) do
  local hits = s.scan(c)
  local o = {}
  for _, h in ipairs(hits) do o[#o + 1] = h.line .. ":" .. h.rule .. ":" .. h.name end
  res[i] = table.concat(o, ",")
end
vim.fn.writefile({ vim.json.encode(res) }, ` + strconv.Quote(out) + `)
vim.cmd("qa!")`
	os.WriteFile(filepath.Join(dir, "t.lua"), []byte(script), 0o600)
	cmd := exec.Command(nvim, "--headless", "--clean", "-l", filepath.Join(dir, "t.lua"))
	cmd.Env = append(os.Environ(), "LC_ALL=en_US.UTF-8")
	if o, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("nvim: %v %s", err, o)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	var lua []string
	if err := json.Unmarshal(b, &lua); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	if len(lua) != len(cases) {
		t.Fatalf("lua returned %d results for %d cases", len(lua), len(cases))
	}
	total := 0
	for i, c := range cases {
		var o []string
		for _, h := range Scan([]byte(c)) {
			o = append(o, fmt.Sprintf("%d:%s:%s", h.Line, h.Rule, h.Name))
		}
		total += len(o)
		if g := strings.Join(o, ","); g != lua[i] {
			t.Errorf("case %d: go %q, lua %q", i, g, lua[i])
		}
	}
	ids := map[string]bool{}
	for _, h := range Scan([]byte(text)) {
		ids[h.Rule] = true
	}
	keys := make([]string, 0, len(ids))
	for k := range ids {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("%d cases, %d hits agree; fixture rules hit: %s", len(cases), total, strings.Join(keys, " "))
}

// The Lua scan never takes long on a 1 MiB file (the plugin's max_file_size), even one full of
// one anchor: each file is scanned in one go on the editor's main loop. (Review: a file full of
// "-----BEGIN " took 1.6 s, the absent second anchor searched again at every step; one long line
// full of tokens took 0.9 s, the next newline searched again for every match.)
func TestLuaSpeed(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	root, _ := filepath.Abs("../..")
	dir := t.TempDir()
	out := filepath.Join(dir, "out.txt")
	script := `vim.opt.rtp:prepend(` + strconv.Quote(root) + `)
local s = require("codeshow.secrets")
local units = { ".", "a.bcdefg.", "gh", "ghp_", "sk-", "SK", "aws", "cs_", "xox", "-----BEGIN ", "AKIA", "sk_live_", "rk_live_",
  "PuTTY-User-Key-File-", "hooks.slack.com/", "Mabcdefghijklmnopqrstuvwx.abcdef.x ", "AKIAQWERTYUIOPASDFGH ",
  "ghp_0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ " }
local worst, which = 0, ""
for _, u in ipairs(units) do
  local text = string.rep(u, math.floor(1048576 / #u))
  local t0 = vim.uv.hrtime()
  s.scan(text, true)
  local ms = (vim.uv.hrtime() - t0) / 1e6
  if ms > worst then worst, which = ms, u end
end
vim.fn.writefile({ ("%.1f %s"):format(worst, which) }, ` + strconv.Quote(out) + `)
vim.cmd("qa!")`
	os.WriteFile(filepath.Join(dir, "t.lua"), []byte(script), 0o600)
	if o, err := exec.Command(nvim, "--headless", "--clean", "-l", filepath.Join(dir, "t.lua")).CombinedOutput(); err != nil {
		t.Fatalf("nvim: %v %s", err, o)
	}
	b, _ := os.ReadFile(out)
	var ms float64
	var which string
	fmt.Sscanf(strings.TrimSpace(string(b)), "%f %s", &ms, &which)
	t.Logf("slowest 1 MiB input: %.1f ms (%q…)", ms, which)
	if ms <= 0 || ms > 500 {
		t.Fatalf("a 1 MiB file took %.1f ms to scan in Lua (%q…)", ms, which)
	}
}
