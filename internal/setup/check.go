package setup

import (
	"os"
	"path/filepath"

	"github.com/lcommit/codeshow/internal/exclude"
	"github.com/lcommit/codeshow/internal/secrets"
	"github.com/lcommit/codeshow/internal/userconfig"
)

// Finding is a shared file that looks like it contains secrets: its hits (line + rule name),
// never the values.
type Finding struct {
	Rel  string        `json:"path"`
	Hits []secrets.Hit `json:"hits"`
}

// CheckResult is what `codeshow check` and the setup share step report.
type CheckResult struct {
	Root     string    `json:"root"`
	Files    int       `json:"files"`    // files that would be shared (all checked)
	Findings []Finding `json:"findings"` // those that look like they contain secrets
}

// CheckShareGroup scans the files `:Codeshow start` in root would share, with the same rules as
// the plugin: .gitignore (git ls-files) or the walk outside git, the never-shared names, symlinks,
// size, the key file, the projects' own choices (chosen; nil = everything), then content
// (binary, private keys). What is left is searched for tokens (internal/secrets).
func CheckShareGroup(root string, chosen func(rel string) bool) (*CheckResult, error) {
	entries, err := ListProject(root)
	if err != nil {
		return nil, err
	}
	res := &CheckResult{Root: root, Findings: []Finding{}}
	rules := exclude.Default()
	for _, e := range entries {
		if e.Reason != "" || (chosen != nil && !chosen(e.Rel)) {
			continue
		}
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(e.Rel)))
		if err != nil || rules.Content(b) != "" {
			continue
		}
		res.Files++
		if hits := secrets.Scan(b); len(hits) > 0 {
			res.Findings = append(res.Findings, Finding{Rel: e.Rel, Hits: hits})
		}
	}
	return res, nil
}

// CheckProject is CheckShareGroup for a folder with the choices saved in config.toml.
func CheckProject(cfg *userconfig.Config, root string) (*CheckResult, error) {
	return CheckShareGroup(root, cfg.ChosenIn(root))
}
