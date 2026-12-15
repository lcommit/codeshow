package plugin

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/secrets"
)

// TestSecretFingerprintParity: the agent (Go, secrets.ScanFP) and the plugin (Lua, secrets.scan
// with want_fp) must compute the same hits and fingerprints. :Codeshow allow hands the plugin's
// fingerprints to the agent, so any difference would hold back typing the streamer allowed, or
// let through a token they did not (D193).
func TestSecretFingerprintParity(t *testing.T) {
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		t.Skip("nvim not installed")
	}
	repo, _ := filepath.Abs("../..")
	tmp := t.TempDir()
	alnum := func(n int) string {
		const abc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
		b := make([]byte, n)
		rand.Read(b)
		for i := range b {
			b[i] = abc[int(b[i])%len(abc)]
		}
		return string(b)
	}
	one := strings.Join([]string{
		"package x",
		`gh := "ghp_` + alnum(36) + `"`,
		`aws := "AKIA` + strings.ToUpper(alnum(16)) + `" // and again: ghp_` + alnum(36),
		`sk := "sk-ant-api03-` + alnum(90) + `"`,
		"",
		`hf := "hf_` + alnum(34) + `"; glpat := "glpat-` + alnum(20) + `"`,
		"",
	}, "\n")
	var many strings.Builder // more matches than are fingerprinted one by one
	for i := 0; i < secrets.MaxFPs+20; i++ {
		many.WriteString("t = \"ghp_" + alnum(36) + "\"\n")
	}
	cases := map[string]string{"one": one, "many": many.String(), "none": "nothing here\n"}
	type result struct {
		Hits []secrets.Hit `json:"hits"`
		FPs  []string      `json:"fps"`
	}
	script := filepath.Join(tmp, "fp.lua")
	os.WriteFile(script, []byte(`
vim.opt.rtp:prepend(arg[1])
local s = require("codeshow.secrets")
local f = io.open(arg[2], "rb"); local data = f:read("*a"); f:close()
local hits, fps = s.scan(data, true)
local out = { hits = {}, fps = {} }
for _, h in ipairs(hits) do out.hits[#out.hits + 1] = { line = h.line, rule = h.rule, name = h.name } end
for k in pairs(fps) do out.fps[#out.fps + 1] = k end
table.sort(out.fps)
local o = io.open(arg[3], "w"); o:write(vim.json.encode(out)); o:close()
`), 0o600)
	for name, text := range cases {
		in, out := filepath.Join(tmp, name+".txt"), filepath.Join(tmp, name+".json")
		os.WriteFile(in, []byte(text), 0o600)
		if b, err := exec.Command(nvim, "--headless", "--clean", "-l", script, repo, in, out).CombinedOutput(); err != nil {
			t.Fatalf("%s: nvim: %v (%d bytes of output)", name, err, len(b))
		}
		var lua result
		b, _ := os.ReadFile(out)
		if err := json.Unmarshal(b, &lua); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		hits, fps := secrets.ScanFP([]byte(text))
		var gofps []string
		for k := range fps {
			gofps = append(gofps, k)
		}
		sort.Strings(gofps)
		gh, _ := json.Marshal(hits)
		lh, _ := json.Marshal(lua.Hits)
		if len(hits) == 0 {
			gh = []byte("null")
		}
		if len(lua.Hits) == 0 {
			lh = []byte("null")
		}
		if string(gh) != string(lh) {
			t.Errorf("%s: hits differ:\n go  %s\n lua %s", name, gh, lh)
		}
		if strings.Join(gofps, ",") != strings.Join(lua.FPs, ",") {
			t.Errorf("%s: fingerprints differ: go %d, lua %d", name, len(gofps), len(lua.FPs))
		}
		if name == "one" && len(gofps) < 4 {
			t.Errorf("one: %d fingerprints, want at least 4", len(gofps))
		}
		if name == "many" && (len(gofps) != secrets.MaxFPs+1 || !strings.HasPrefix(gofps[len(gofps)-1], "many:")) {
			t.Errorf("many: %d fingerprints", len(gofps))
		}
	}
}
