// Package userconfig is the streamer's own settings: ~/.config/codeshow/config.toml, written by
// `codeshow setup` and read by the Neovim plugin through `codeshow config --json`.
//
// The key is never in this file. It lives in the key file next to it (0600), the same file the
// plugin has always read.
//
// Share rules for a project (Project.Allowed):
//  1. built-in secret rules and .gitignore always win (checked elsewhere, never overridable);
//  2. otherwise the most specific matching entry of `share` / `exclude` decides
//     (:Codeshow share / unshare add entries there);
//  3. otherwise, if `only` is not empty, only paths under its entries are shared;
//  4. everything else is shared.
package userconfig

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// Config is config.toml.
type Config struct {
	Server string `toml:"server" json:"server"`
	Theme  string `toml:"theme" json:"theme"`
	// KeepSnapshot: false = every session is a throwaway session (deleted when it ends, no
	// frozen snapshot). nil = true (the default: the session is frozen into a snapshot).
	KeepSnapshot *bool `toml:"keep_snapshot" json:"keep_snapshot,omitempty"`
	// DiscordServer is the codeshow relay `:Codeshow discord` signs in to ("" = the build's
	// default, DefaultDiscordServer, else Server when it offers Discord mode).
	DiscordServer string `toml:"discord_server" json:"discord_server,omitempty"`
	// SecretCheck is what the plugin does when a file it would share looks like it contains a
	// token (D152): "ask" (the default, ""), "hold" (never upload those files, no question) or
	// "off" (no check). setup({ secret_check = … }) overrides it.
	SecretCheck string    `toml:"secret_check" json:"secret_check,omitempty"`
	Projects    []Project `toml:"project" json:"projects"`
}

// DefaultDiscordServer is the relay `:Codeshow discord` uses when config.toml names none. It is
// set at build time by whoever runs the public relay:
//
//	go build -ldflags "-X github.com/lcommit/codeshow/internal/userconfig.DefaultDiscordServer=https://relay.example/"
var DefaultDiscordServer = ""

// Discord is the effective Discord relay ("" = none configured).
func (c *Config) Discord() string {
	if c.DiscordServer != "" {
		return c.DiscordServer
	}
	return DefaultDiscordServer
}

// DiscordTokenFile is where `codeshow discord login` stores the Discord-linked push token
// (0600, next to the key file; never in config.toml).
func DiscordTokenFile() string { return filepath.Join(Dir(), "discord-token") }

// Project is one shared project.
type Project struct {
	Path      string   `toml:"path" json:"path"`
	Only      []string `toml:"only" json:"only"`
	Exclude   []string `toml:"exclude" json:"exclude"`
	Share     []string `toml:"share" json:"share"`
	AutoStart bool     `toml:"auto_start" json:"auto_start"`
	// KeepSnapshot overrides the global keep_snapshot for this project (nil = use the global).
	KeepSnapshot *bool `toml:"keep_snapshot" json:"keep_snapshot,omitempty"`
}

// Keep reports whether sessions are kept as snapshots by default (keep_snapshot, default true).
func (c *Config) Keep() bool { return c.KeepSnapshot == nil || *c.KeepSnapshot }

// KeepFor is the effective keep_snapshot for a project (its override, else the global setting).
func (c *Config) KeepFor(p *Project) bool {
	if p != nil && p.KeepSnapshot != nil {
		return *p.KeepSnapshot
	}
	return c.Keep()
}

// Bool returns a pointer to v (for KeepSnapshot).
func Bool(v bool) *bool { return &v }

// Dir is the codeshow config folder: $XDG_CONFIG_HOME/codeshow, else ~/.config/codeshow (on
// macOS too, so there is one place to look), %APPDATA%\codeshow on Windows.
func Dir() string {
	if x := os.Getenv("XDG_CONFIG_HOME"); x != "" {
		return filepath.Join(x, "codeshow")
	}
	if runtime.GOOS == "windows" {
		if a := os.Getenv("APPDATA"); a != "" {
			return filepath.Join(a, "codeshow")
		}
	}
	return filepath.Join(Home(), ".config", "codeshow")
}

// Home is the user's home folder.
func Home() string {
	if h := os.Getenv("HOME"); h != "" {
		return h
	}
	h, _ := os.UserHomeDir()
	return h
}

// Path is the config file ($CODESHOW_USER_CONFIG overrides, for tests).
func Path() string {
	if p := os.Getenv("CODESHOW_USER_CONFIG"); p != "" {
		return p
	}
	return filepath.Join(Dir(), "config.toml")
}

// KeyFile is where the key is stored (the plugin's long-standing location).
func KeyFile() string { return filepath.Join(Dir(), "key") }

// Load reads the config. A missing file is an empty config, not an error.
func Load() (*Config, bool, error) {
	return LoadFile(Path())
}

// LoadFile reads a config file. Unknown keys are an error (a typo must not silently share more).
func LoadFile(p string) (*Config, bool, error) {
	c := &Config{}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return c, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	md, err := toml.Decode(string(b), c)
	if err != nil {
		return nil, true, fmt.Errorf("%s: %w", p, err)
	}
	if und := md.Undecoded(); len(und) > 0 {
		return nil, true, fmt.Errorf("%s: unknown setting %q", p, und[0].String())
	}
	switch c.SecretCheck {
	case "", "ask", "hold", "off":
	default:
		return nil, true, fmt.Errorf("%s: secret_check must be \"ask\", \"hold\" or \"off\" (got %q)", p, c.SecretCheck)
	}
	for i := range c.Projects {
		pr := &c.Projects[i]
		pr.Path = ExpandHome(pr.Path)
		pr.Only = cleanList(pr.Only)
		pr.Exclude = cleanList(pr.Exclude)
		pr.Share = cleanList(pr.Share)
		if pr.Path == "" {
			return nil, true, fmt.Errorf("%s: a [[project]] has no path", p)
		}
	}
	return c, true, nil
}

// ExpandHome turns a leading "~/" into the home folder.
func ExpandHome(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

func cleanList(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, s := range in {
		s = strings.Trim(filepath.ToSlash(strings.TrimSpace(s)), "/")
		s = strings.TrimPrefix(s, "./")
		if s == "" || s == "." || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// Project returns the configured project containing abs (the deepest one), or nil. Paths are
// compared with symlinks resolved on both sides (D155): a project saved as /tmp/x is the same
// project as /private/tmp/x on macOS.
func (c *Config) Project(abs string) *Project {
	var best *Project
	bestLen := -1
	ra := Resolve(abs)
	for i := range c.Projects {
		p := &c.Projects[i]
		rp := Resolve(p.Path)
		if Within(rp, ra) && len(rp) > bestLen {
			best, bestLen = p, len(rp)
		}
	}
	return best
}

// AddProject adds (or returns) the project at root.
func (c *Config) AddProject(root string) *Project {
	for i := range c.Projects {
		if SamePath(c.Projects[i].Path, root) {
			return &c.Projects[i]
		}
	}
	c.Projects = append(c.Projects, Project{Path: root, Only: []string{}, Exclude: []string{}, Share: []string{}})
	return &c.Projects[len(c.Projects)-1]
}

// RemoveProject removes the project at root.
func (c *Config) RemoveProject(root string) {
	out := c.Projects[:0]
	for _, p := range c.Projects {
		if !SamePath(p.Path, root) {
			out = append(out, p)
		}
	}
	c.Projects = out
}

// SamePath reports whether a and b are the same folder (symlinks resolved; case-insensitive on
// macOS and Windows).
func SamePath(a, b string) bool {
	a, b = Resolve(a), Resolve(b)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// Resolve returns p absolute and cleaned with symlinks resolved; for a path that does not exist
// (yet), its deepest existing folder is resolved and the rest appended.
func Resolve(p string) string {
	if a, err := filepath.Abs(p); err == nil {
		p = a
	}
	p = filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(p); err == nil {
		return r
	}
	dir, base := filepath.Split(p)
	dir = filepath.Clean(dir)
	if dir == p || base == "" {
		return p
	}
	return filepath.Join(Resolve(dir), base)
}

// Within reports whether abs is root or inside it.
func Within(root, abs string) bool {
	root, abs = filepath.Clean(root), filepath.Clean(abs)
	if root == abs || ((runtime.GOOS == "darwin" || runtime.GOOS == "windows") && strings.EqualFold(root, abs)) {
		return true
	}
	pre := root + string(filepath.Separator)
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return len(abs) > len(pre) && strings.EqualFold(abs[:len(pre)], pre)
	}
	return strings.HasPrefix(abs, pre)
}

// under reports whether rel is entry or inside the folder entry.
func under(rel, entry string) bool {
	return rel == entry || strings.HasPrefix(rel, entry+"/")
}

func anyUnder(rel string, list []string) bool {
	for _, e := range list {
		if under(rel, e) {
			return true
		}
	}
	return false
}

// Allowed applies the project's own choices to a project-relative path ('/'-separated). The
// built-in secret rules and .gitignore are applied separately and always win.
//
// The most specific entry of `share` and `exclude` decides (so a file can be shared inside an
// excluded folder, and excluded inside a shared one); without one, `only` (if set) decides.
func (p *Project) Allowed(rel string) bool {
	s, x := longest(rel, p.Share), longest(rel, p.Exclude)
	if s >= 0 || x >= 0 {
		return s >= x
	}
	if len(p.Only) > 0 {
		return anyUnder(rel, p.Only)
	}
	return true
}

// longest is the length of the longest entry of list that rel is (inside), or -1.
func longest(rel string, list []string) int {
	best := -1
	for _, e := range list {
		if under(rel, e) && len(e) > best {
			best = len(e)
		}
	}
	return best
}

// ShareRel makes rel shared by the project's choices (built-in rules are checked by the caller).
// It reports whether anything changed.
func (p *Project) ShareRel(rel string) bool {
	if p.Allowed(rel) {
		return false
	}
	p.Exclude = removeExact(p.Exclude, rel)
	if !p.Allowed(rel) {
		p.Share = cleanList(append(p.Share, rel))
	}
	return true
}

// UnshareRel makes rel (a file or folder) not shared. It reports whether anything changed.
func (p *Project) UnshareRel(rel string) bool {
	changed := false
	keep := []string{}
	for _, s := range p.Share {
		if under(s, rel) {
			changed = true // a share entry for rel or something inside it
			continue
		}
		keep = append(keep, s)
	}
	p.Share = keep
	if p.Allowed(rel) {
		p.Exclude = cleanList(append(p.Exclude, rel))
		changed = true
	}
	return changed
}

func removeExact(list []string, s string) []string {
	out := []string{}
	for _, e := range list {
		if e != s {
			out = append(out, e)
		}
	}
	return out
}

// UnsafeRoot returns why a folder must not be shared as a whole, or "": the home folder, any
// folder above it, and filesystem roots would sweep in dotfiles, shell history and tokens. Same
// rule as the plugin's unsafe_root.
func UnsafeRoot(dir string) string {
	norm := func(p string) string {
		if p == "" {
			return ""
		}
		if r, err := filepath.EvalSymlinks(p); err == nil {
			p = r
		}
		p = filepath.Clean(p)
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			p = strings.ToLower(p)
		}
		return p
	}
	d, home := norm(dir), norm(Home())
	if d == "" || filepath.Dir(d) == d || (len(d) == 2 && d[1] == ':') {
		return "that is a filesystem root, which would share everything on this computer"
	}
	if home != "" && (d == home || strings.HasPrefix(home, d+string(filepath.Separator))) {
		return "that is your home folder (or above it), which holds dotfiles, shell history and tokens; pick a project folder inside it"
	}
	return ""
}

// Save writes the config atomically with its explanatory comments. Your own comments in the
// file are not kept (the file is generated); every value is.
func Save(c *Config) error { return SaveFile(Path(), c) }

// SaveFile writes c to p (0600, atomically).
func SaveFile(p string, c *Config) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	b := Render(c)
	tmp, err := os.CreateTemp(filepath.Dir(p), ".config-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

func q(s string) string { return strconv.Quote(s) }

func list(l []string) string {
	if len(l) == 0 {
		return "[]"
	}
	parts := make([]string, len(l))
	for i, s := range l {
		parts[i] = q(s)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// Render produces the commented TOML.
func Render(c *Config) []byte {
	var b bytes.Buffer
	b.WriteString(`# codeshow settings. Written by "codeshow setup"; run it again to change anything
# ("codeshow share" jumps to the projects, "codeshow login" to the key).
# Your key is NOT in this file. It is in the "key" file next to it, readable only by you.

# The codeshow server your code is shared to.
`)
	fmt.Fprintf(&b, "server = %s\n\n", q(c.Server))
	theme := c.Theme
	if theme == "" {
		theme = "dark"
	}
	b.WriteString("# Colours of the setup screens: \"dark\" or \"light\" (never detected from the terminal).\n")
	fmt.Fprintf(&b, "theme = %s\n", q(theme))
	b.WriteString(`
# Keep a snapshot after the stream? true: when you stop, the session is frozen into a permanent
# snapshot link. false: every session is a throwaway session, deleted from the server when you
# stop (nothing kept). A project can override this with its own keep_snapshot line.
`)
	fmt.Fprintf(&b, "keep_snapshot = %t\n", c.Keep())
	if c.DiscordServer != "" {
		b.WriteString(`
# The codeshow relay ":Codeshow discord" signs in to (Discord Activity streams).
`)
		fmt.Fprintf(&b, "discord_server = %s\n", q(c.DiscordServer))
	}
	if c.SecretCheck != "" {
		b.WriteString(`
# When a file you share looks like it contains a token (an API key, an access token):
# "ask" before it goes live (default), "hold" it back without asking, or "off" (no check).
`)
		fmt.Fprintf(&b, "secret_check = %s\n", q(c.SecretCheck))
	}
	b.WriteString(`
# Projects you share. Whatever you choose here, these never leave your computer:
# .gitignored files, .git/, .env*, *.pem, *.key, id_*, secrets*, credentials*, and the rest of
# ":help codeshow-exclusions"; files over 1 MB, binaries, symlinks, files with a private key.
#
#   only       share only these folders/files ([] = everything else in the project)
#   exclude    never share these folders/files
#   share      always share these (":Codeshow share" adds here; built-in rules still win)
#   auto_start start sharing when screen capture starts (OBS, a screen share…) while
#              Neovim is in this project; it never stops by itself mid-stream
#   keep_snapshot (optional) overrides the global keep_snapshot for this project
`)
	for _, p := range c.Projects {
		p.Only, p.Exclude, p.Share = cleanList(p.Only), cleanList(p.Exclude), cleanList(p.Share)
		fmt.Fprintf(&b, "\n[[project]]\npath = %s\nonly = %s\nexclude = %s\nshare = %s\nauto_start = %t\n",
			q(p.Path), list(p.Only), list(p.Exclude), list(p.Share), p.AutoStart)
		if p.KeepSnapshot != nil {
			fmt.Fprintf(&b, "keep_snapshot = %t\n", *p.KeepSnapshot)
		}
	}
	return b.Bytes()
}

// ---- key file --------------------------------------------------------------------------------------

// WriteKey stores the key in the key file (0600, atomically; the folder is 0700).
func WriteKey(key string) error { return WriteKeyFile(KeyFile(), key) }

// WriteKeyFile stores key at p.
func WriteKeyFile(p, key string) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(key + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

// ReadKey reads the key: $CODESHOW_KEY, then the key file. "" if there is none.
func ReadKey() string {
	if k := strings.TrimSpace(os.Getenv("CODESHOW_KEY")); k != "" {
		return k
	}
	b, err := os.ReadFile(KeyFile())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// KeyHint is the safe display form of a key: its first 10 characters ("cs_live_ab…").
func KeyHint(key string) string {
	if key == "" {
		return "(none)"
	}
	if len(key) > 10 {
		key = key[:10]
	}
	return key + "…"
}
