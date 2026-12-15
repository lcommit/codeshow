package setup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Marker is on the one line setup adds to init.lua / init.vim; it makes the edit idempotent
// and easy to find and delete.
const Marker = `codeshow: added by "codeshow setup" (delete this line to undo)`

// NvimState is what the Neovim hookup step found.
type NvimState struct {
	Nvim       string // nvim executable ("" = not found)
	Loaded     bool   // a fresh Neovim with the user's config defines :Codeshow
	LoadedFrom string // where lua/codeshow/init.lua came from (if known)
	Manager    string // "lazy.nvim", "packer", … when the config uses a plugin manager
	ConfigDir  string // $XDG_CONFIG_HOME/$NVIM_APPNAME
	InitFile   string // init.lua or init.vim (may not exist yet)
	InitExists bool
	SiteDir    string // the packpath entry holding pack/codeshow/start/codeshow ("" = not found)
	Added      bool   // the marker line is already there
	ProbeErr   string
}

// PluginDir is the plugin folder inside SiteDir.
func (s *NvimState) PluginDir() string {
	if s.SiteDir == "" {
		return ""
	}
	return filepath.Join(s.SiteDir, "pack", "codeshow", "start", "codeshow")
}

// NvimConfigDir is Neovim's config folder, honouring $XDG_CONFIG_HOME and $NVIM_APPNAME.
func NvimConfigDir() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(home(), ".config")
	}
	app := os.Getenv("NVIM_APPNAME")
	if app == "" {
		app = "nvim"
	}
	return filepath.Join(base, app)
}

func home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// FindSiteDir looks for the packaged plugin next to the binary (Homebrew, .deb/.rpm) and in
// the usual prefixes. $CODESHOW_PLUGIN_SITE overrides (tests, unusual layouts).
func FindSiteDir() string {
	has := func(site string) bool {
		st, err := os.Stat(filepath.Join(site, "pack", "codeshow", "start", "codeshow", "plugin", "codeshow.lua"))
		return err == nil && !st.IsDir()
	}
	if s := os.Getenv("CODESHOW_PLUGIN_SITE"); s != "" {
		if has(s) {
			return s
		}
		return ""
	}
	var cands []string
	if exe, err := os.Executable(); err == nil {
		// Unresolved first: /opt/homebrew/bin/codeshow → /opt/homebrew/share/nvim/site, which
		// survives upgrades (the Cellar path changes with each version).
		cands = append(cands, filepath.Join(filepath.Dir(filepath.Dir(exe)), "share", "nvim", "site"))
		if r, err := filepath.EvalSymlinks(exe); err == nil {
			cands = append(cands, filepath.Join(filepath.Dir(filepath.Dir(r)), "share", "nvim", "site"))
		}
	}
	if p := os.Getenv("HOMEBREW_PREFIX"); p != "" {
		cands = append(cands, filepath.Join(p, "share", "nvim", "site"))
	}
	cands = append(cands, "/opt/homebrew/share/nvim/site", "/usr/local/share/nvim/site",
		"/home/linuxbrew/.linuxbrew/share/nvim/site", "/usr/share/nvim/site")
	// Prefer a non-Cellar path when both exist.
	for _, c := range cands {
		if has(c) && !strings.Contains(c, "/Cellar/") {
			return c
		}
	}
	for _, c := range cands {
		if has(c) {
			return c
		}
	}
	return ""
}

// ProbeNvim checks whether a fresh Neovim, with the user's own config, loads codeshow.
func ProbeNvim(ctx context.Context) NvimState {
	st := NvimState{ConfigDir: NvimConfigDir(), SiteDir: FindSiteDir()}
	st.InitFile, st.InitExists = initFile(st.ConfigDir)
	if b, err := os.ReadFile(st.InitFile); err == nil && bytes.Contains(b, []byte(Marker)) {
		st.Added = true
	}
	st.Manager = detectManager(st.ConfigDir)
	nvim, err := exec.LookPath("nvim")
	if err != nil {
		st.ProbeErr = "Neovim (nvim) is not on your PATH"
		return st
	}
	st.Nvim = nvim
	out, err := os.CreateTemp("", "codeshow-probe-*")
	if err != nil {
		st.ProbeErr = err.Error()
		return st
	}
	out.Close()
	defer os.Remove(out.Name())
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	lua := `lua local f=io.open(vim.env.CODESHOW_PROBE_OUT,'w'); f:write(vim.fn.exists(':Codeshow'), '\n', vim.api.nvim_get_runtime_file('lua/codeshow/init.lua', false)[1] or '', '\n'); f:close()`
	cmd := exec.CommandContext(ctx, nvim, "--headless", "-i", "NONE", "-n", "-c", lua, "-c", "qa!")
	cmd.Env = append(os.Environ(), "CODESHOW_PROBE_OUT="+out.Name())
	cmd.Stdin = nil
	_ = cmd.Run() // a config error still lets the probe line run; the file tells
	b, _ := os.ReadFile(out.Name())
	lines := strings.Split(string(b), "\n")
	if len(lines) < 2 {
		st.ProbeErr = "Neovim did not finish starting (a slow or broken config?)"
		if ctx.Err() != nil {
			st.ProbeErr = "Neovim took more than 20 s to start with your config"
		}
		return st
	}
	st.Loaded = strings.TrimSpace(lines[0]) == "2"
	st.LoadedFrom = strings.TrimSpace(lines[1])
	return st
}

func initFile(dir string) (string, bool) {
	lua, vim := filepath.Join(dir, "init.lua"), filepath.Join(dir, "init.vim")
	if _, err := os.Stat(lua); err == nil {
		return lua, true
	}
	if _, err := os.Stat(vim); err == nil {
		return vim, true
	}
	return lua, false
}

var managers = []struct {
	name string
	re   *regexp.Regexp
}{
	{"lazy.nvim", regexp.MustCompile(`require\s*\(?\s*["']lazy["']|folke/lazy\.nvim|lazy\.nvim`)},
	{"packer", regexp.MustCompile(`require\s*\(?\s*["']packer["']|wbthomason/packer`)},
	{"vim-plug", regexp.MustCompile(`plug#begin`)},
	{"paq", regexp.MustCompile(`require\s*\(?\s*["']paq["']`)},
	{"mini.deps", regexp.MustCompile(`require\s*\(?\s*["']mini\.deps["']`)},
	{"rocks.nvim", regexp.MustCompile(`rocks\.nvim|require\s*\(?\s*["']rocks["']`)},
	{"pckr", regexp.MustCompile(`require\s*\(?\s*["']pckr["']`)},
	{"vim.pack", regexp.MustCompile(`vim\.pack\.add`)},
}

// detectManager scans the config's init file and lua/ for a plugin manager (bounded: at most
// 400 files, 256 KB each).
func detectManager(dir string) string {
	n := 0
	found := ""
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || found != "" {
			return filepath.SkipDir
		}
		if d.IsDir() {
			if p != dir && (d.Name() == ".git" || d.Name() == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if n++; n > 400 {
			return filepath.SkipAll
		}
		if ext := filepath.Ext(p); ext != ".lua" && ext != ".vim" {
			return nil
		}
		if info, err := d.Info(); err != nil || info.Size() > 256<<10 {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil
		}
		for _, m := range managers {
			if m.re.Match(b) {
				found = m.name
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found
}

// HookLine is the one line setup adds: it adds the packaged plugin's folder to 'packpath' when
// that folder exists (so it is harmless after an uninstall).
func HookLine(initFile, site string) string {
	if strings.HasSuffix(initFile, ".vim") {
		esc := strings.ReplaceAll(strings.ReplaceAll(site, `\`, `\\`), " ", `\ `)
		return fmt.Sprintf(`if isdirectory('%s') | set packpath+=%s | endif " %s`, strings.ReplaceAll(site, "'", "''"), esc, Marker)
	}
	return fmt.Sprintf(`if (vim.uv or vim.loop).fs_stat(%q) then vim.opt.packpath:append(%q) end -- %s`, site, site, Marker)
}

// Diff is how the change is shown before it is made.
func Diff(st *NvimState) string {
	line := HookLine(st.InitFile, st.SiteDir)
	if !st.InitExists {
		return fmt.Sprintf("--- /dev/null\n+++ %s (new file)\n@@ -0,0 +1 @@\n+%s\n", st.InitFile, line)
	}
	first := ""
	if b, err := os.ReadFile(st.InitFile); err == nil {
		first = strings.SplitN(string(b), "\n", 2)[0]
	}
	return fmt.Sprintf("--- %s\n+++ %s\n@@ -1 +1,2 @@\n+%s\n %s\n", st.InitFile, st.InitFile, line, first)
}

// ErrManaged means a plugin manager is in charge; setup does not edit such configs.
var ErrManaged = errors.New("this Neovim config uses a plugin manager; add codeshow there")

// AddHook adds the line at the top of the init file (top, so an error or an early `return`
// later in the file cannot skip it). It backs the file up first, never adds the line twice,
// and refuses configs that use a plugin manager. Returns the backup path ("" for a new file).
func AddHook(st *NvimState) (string, error) {
	if st.SiteDir == "" {
		return "", errors.New("the packaged plugin folder was not found")
	}
	if st.Manager != "" {
		return "", ErrManaged
	}
	old, err := os.ReadFile(st.InitFile)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if bytes.Contains(old, []byte(Marker)) {
		st.Added = true
		return "", nil
	}
	mode := os.FileMode(0o644)
	backup := ""
	if exists {
		if info, err := os.Stat(st.InitFile); err == nil {
			mode = info.Mode().Perm()
		}
		backup = st.InitFile + ".codeshow-backup"
		if _, err := os.Stat(backup); err == nil {
			backup = st.InitFile + ".codeshow-backup-" + time.Now().Format("20060102-150405")
		}
		if err := os.WriteFile(backup, old, mode); err != nil {
			return "", fmt.Errorf("backup: %w", err)
		}
	} else if err := os.MkdirAll(filepath.Dir(st.InitFile), 0o755); err != nil {
		return "", err
	}
	nl := "\n"
	if bytes.Contains(old, []byte("\r\n")) {
		nl = "\r\n"
	}
	// A UTF-8 byte-order mark must stay first, or Neovim would read it as code.
	bom := []byte{0xEF, 0xBB, 0xBF}
	var body []byte
	if bytes.HasPrefix(old, bom) {
		body = append(append(append([]byte{}, bom...), HookLine(st.InitFile, st.SiteDir)+nl...), old[len(bom):]...)
	} else {
		body = append([]byte(HookLine(st.InitFile, st.SiteDir)+nl), old...)
	}
	// Follow a symlinked init file (dotfile managers) instead of replacing the link. The
	// temporary file goes next to the real file: a rename cannot cross filesystems.
	target := st.InitFile
	if r, err := filepath.EvalSymlinks(target); err == nil {
		target = r
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".init-*")
	if err != nil {
		return backup, err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		return backup, err
	}
	_ = tmp.Chmod(mode)
	if err := tmp.Close(); err != nil {
		return backup, err
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return backup, err
	}
	st.Added, st.InitExists = true, true
	return backup, nil
}
