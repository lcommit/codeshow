package setup

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scratchNvim gives Neovim a private HOME/XDG world and a fake packaged plugin.
func scratchNvim(t *testing.T) (site string) {
	t.Helper()
	d, _ := filepath.EvalSymlinks(t.TempDir())
	t.Setenv("HOME", filepath.Join(d, "home"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(d, "home", ".config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(d, "home", ".local", "share"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(d, "home", ".local", "state"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(d, "home", ".cache"))
	t.Setenv("NVIM_APPNAME", "")
	site = filepath.Join(d, "prefix", "share", "nvim", "site")
	repo, _ := filepath.Abs("../..")
	plug := filepath.Join(site, "pack", "codeshow", "start", "codeshow")
	os.MkdirAll(filepath.Dir(plug), 0o755)
	if err := os.Symlink(repo, plug); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODESHOW_PLUGIN_SITE", site)
	return site
}

func TestHookIdempotentWithBackup(t *testing.T) {
	site := scratchNvim(t)
	cfg := NvimConfigDir()
	os.MkdirAll(cfg, 0o755)
	orig := "-- my config\nvim.o.number = true\n"
	os.WriteFile(filepath.Join(cfg, "init.lua"), []byte(orig), 0o640)
	st := ProbeNvim(context.Background())
	if st.InitFile != filepath.Join(cfg, "init.lua") || !st.InitExists || st.SiteDir != site || st.Manager != "" {
		t.Fatalf("state: %+v", st)
	}
	if !strings.Contains(Diff(&st), "+"+HookLine(st.InitFile, site)) {
		t.Fatalf("diff: %s", Diff(&st))
	}
	backup, err := AddHook(&st)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(backup); string(b) != orig {
		t.Fatalf("backup content: %q", b)
	}
	b, _ := os.ReadFile(st.InitFile)
	if !strings.HasPrefix(string(b), HookLine(st.InitFile, site)+"\n") || !strings.HasSuffix(string(b), orig) {
		t.Fatalf("init.lua:\n%s", b)
	}
	if info, _ := os.Stat(st.InitFile); info.Mode().Perm() != 0o640 {
		t.Errorf("mode changed: %v", info.Mode().Perm())
	}
	// Twice: nothing changes.
	st2 := ProbeNvim(context.Background())
	if !st2.Added {
		t.Fatal("marker not seen")
	}
	if _, err := AddHook(&st2); err != nil {
		t.Fatal(err)
	}
	b2, _ := os.ReadFile(st.InitFile)
	if string(b2) != string(b) || strings.Count(string(b2), Marker) != 1 {
		t.Fatalf("added twice:\n%s", b2)
	}
}

func TestHookRealNeovimLoadsPlugin(t *testing.T) {
	if _, err := exec.LookPath("nvim"); err != nil {
		t.Skip("nvim not installed")
	}
	scratchNvim(t)
	t.Setenv("NVIM_APPNAME", "cs-scratch-nvim")
	cfg := NvimConfigDir()
	if !strings.HasSuffix(cfg, "cs-scratch-nvim") {
		t.Fatalf("NVIM_APPNAME ignored: %s", cfg)
	}
	st := ProbeNvim(context.Background())
	if st.Nvim == "" || st.Loaded {
		t.Fatalf("before: %+v", st)
	}
	if st.InitExists || filepath.Base(st.InitFile) != "init.lua" {
		t.Fatalf("no config yet: %+v", st)
	}
	if _, err := AddHook(&st); err != nil {
		t.Fatal(err)
	}
	after := ProbeNvim(context.Background())
	if !after.Loaded || !strings.Contains(after.LoadedFrom, "codeshow") {
		t.Fatalf("Neovim does not load the plugin after the line was added: %+v", after)
	}
	// The default config folder was not touched.
	if _, err := os.Stat(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "nvim")); err == nil {
		t.Fatal("wrote to the default nvim config instead of $NVIM_APPNAME")
	}
}

func TestHookInitVim(t *testing.T) {
	if _, err := exec.LookPath("nvim"); err != nil {
		t.Skip("nvim not installed")
	}
	site := scratchNvim(t)
	cfg := NvimConfigDir()
	os.MkdirAll(cfg, 0o755)
	os.WriteFile(filepath.Join(cfg, "init.vim"), []byte("set number\n"), 0o644)
	st := ProbeNvim(context.Background())
	if filepath.Base(st.InitFile) != "init.vim" {
		t.Fatalf("%+v", st)
	}
	if _, err := AddHook(&st); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(st.InitFile)
	if !strings.HasPrefix(string(b), "if isdirectory('"+site+"')") {
		t.Fatalf("init.vim:\n%s", b)
	}
	if after := ProbeNvim(context.Background()); !after.Loaded {
		t.Fatalf("init.vim line does not load the plugin: %+v", after)
	}
	// After an uninstall the line is harmless: no error, nothing loaded.
	os.RemoveAll(site)
	out, err := exec.Command("nvim", "--headless", "-i", "NONE", "-c", "qa!").CombinedOutput()
	if err != nil || strings.Contains(string(out), "E") && strings.Contains(string(out), "rror") {
		t.Fatalf("config errors after uninstall: %v %s", err, out)
	}
}

func TestHookLeavesPluginManagersAlone(t *testing.T) {
	scratchNvim(t)
	cfg := NvimConfigDir()
	os.MkdirAll(filepath.Join(cfg, "lua", "config"), 0o755)
	os.WriteFile(filepath.Join(cfg, "init.lua"), []byte(`require("config.lazy")`+"\n"), 0o644)
	os.WriteFile(filepath.Join(cfg, "lua", "config", "lazy.lua"), []byte(`local lazypath = vim.fn.stdpath("data") .. "/lazy/lazy.nvim"
require("lazy").setup({ spec = { { import = "plugins" } } })
`), 0o644)
	st := ProbeNvim(context.Background())
	if st.Manager != "lazy.nvim" {
		t.Fatalf("lazy not detected: %+v", st)
	}
	before, _ := os.ReadFile(st.InitFile)
	if _, err := AddHook(&st); !errors.Is(err, ErrManaged) {
		t.Fatalf("want ErrManaged, got %v", err)
	}
	after, _ := os.ReadFile(st.InitFile)
	if string(before) != string(after) {
		t.Fatal("a plugin-manager config was edited")
	}
	for name, src := range map[string]string{"vim-plug": "call plug#begin()\n", "packer": "require('packer').startup(function() end)\n"} {
		os.WriteFile(filepath.Join(cfg, "lua", "config", "lazy.lua"), []byte(""), 0o644)
		os.WriteFile(filepath.Join(cfg, "init.lua"), []byte(src), 0o644)
		if m := detectManager(cfg); m != name {
			t.Errorf("want %s, got %q", name, m)
		}
	}
}

func TestHookFollowsSymlinkedInit(t *testing.T) {
	site := scratchNvim(t)
	cfg := NvimConfigDir()
	os.MkdirAll(cfg, 0o755)
	dot := filepath.Join(os.Getenv("HOME"), "dotfiles", "init.lua")
	os.MkdirAll(filepath.Dir(dot), 0o755)
	os.WriteFile(dot, []byte("vim.o.list = true\n"), 0o644)
	os.Symlink(dot, filepath.Join(cfg, "init.lua"))
	st := NvimState{InitFile: filepath.Join(cfg, "init.lua"), InitExists: true, SiteDir: site}
	if _, err := AddHook(&st); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Lstat(filepath.Join(cfg, "init.lua")); fi.Mode()&os.ModeSymlink == 0 {
		t.Fatal("symlink replaced by a file")
	}
	if b, _ := os.ReadFile(dot); !strings.Contains(string(b), Marker) {
		t.Fatal("dotfile not updated")
	}
}

func TestHookKeepsByteOrderMarkFirst(t *testing.T) {
	site := scratchNvim(t)
	cfg := NvimConfigDir()
	os.MkdirAll(cfg, 0o755)
	init := filepath.Join(cfg, "init.lua")
	os.WriteFile(init, []byte("\xEF\xBB\xBFvim.o.list = true\n"), 0o644)
	st := NvimState{InitFile: init, InitExists: true, SiteDir: site}
	if _, err := AddHook(&st); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(init)
	if !strings.HasPrefix(string(b), "\xEF\xBB\xBFif ") || strings.Count(string(b), "\xEF\xBB\xBF") != 1 {
		t.Fatalf("BOM not kept first: %q", b[:20])
	}
	if !strings.Contains(string(b), "\nvim.o.list = true\n") {
		t.Fatalf("original content lost: %q", b)
	}
}
