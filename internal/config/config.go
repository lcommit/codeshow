// Package config loads codeshow server/CLI configuration: built-in defaults, then a TOML file,
// then CODESHOW_* environment variables, then command-line flags (applied by the caller).
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

// Config is the whole configuration file.
type Config struct {
	Listen       string   `toml:"listen"`        // ingest + viewer, e.g. 127.0.0.1:7773
	PublicListen string   `toml:"public_listen"` // optional read-only listener (no ingest API), for funnel
	DataDir      string   `toml:"data_dir"`
	ViewerDir    string   `toml:"viewer_dir"` // "" = embedded bundle if built with -tags embedviewer
	PublicURL    string   `toml:"public_url"` // base of viewer links; "" = derived from each request
	HomeURL      string   `toml:"home_url"`   // where a viewer link with no session goes (e.g. a landing page); "" = a short note
	IdleEnd      Duration `toml:"idle_end"`   // end live sessions idle this long (0 = never)
	MaxFiles     int      `toml:"max_files"`
	MaxBytes     int64    `toml:"max_bytes"`
	MaxFileSize  int64    `toml:"max_file_size"`
	Exclude      []string `toml:"exclude"` // extra exclusion patterns (on top of the built-in rules)
	Hosted       bool     `toml:"hosted"`

	Limits    Limits    `toml:"limits"`
	Throwaway Throwaway `toml:"throwaway"`
	Discord   Discord   `toml:"discord"`
	Auth      Auth      `toml:"auth"`
	Publish   Publish   `toml:"publish"`
	Funnel    Funnel    `toml:"funnel"`

	// Path is the file this was loaded from ("" if none).
	Path string `toml:"-"`
}

// Limits are quotas and rate limits. Zero means "the default for the mode"; -1 means unlimited.
// Per-account overrides: `codeshow admin quota`.
type Limits struct {
	StoragePerAccount int64    `toml:"storage_per_account"` // bytes of uploaded files per account
	LiveSessions      int      `toml:"live_sessions"`       // concurrent live sessions per account
	KeysPerAccount    int      `toml:"keys_per_account"`    // active keys per account
	ViewersPerSession int      `toml:"viewers_per_session"` // concurrent waiting viewers per live session
	KeyRate           float64  `toml:"key_rate"`            // ingest requests per second per key (burst 10×)
	IPRate            float64  `toml:"ip_rate"`             // API/live/snapshot requests per second per client IP (burst 20×)
	AuthPerHour       int      `toml:"auth_per_hour"`       // sign-in/sign-up/report attempts per client IP per hour
	SignupsPerHour    int      `toml:"signups_per_hour"`    // new accounts per hour, whole server
	TrustedProxies    []string `toml:"trusted_proxies"`     // CIDRs whose X-Forwarded-For is believed
}

// Throwaway configures throwaway sessions (deleted when they end, never frozen). Every server
// accepts them from key holders; Anonymous also lets people without a key or an account
// create them (POST /api/v1/throwaway), within the limits below. Zero means the default;
// -1 means unlimited for the counts and sizes.
type Throwaway struct {
	Anonymous            bool     `toml:"anonymous"`                // allow anonymous throwaway sessions (default false)
	IdleTimeout          Duration `toml:"idle_timeout"`             // deleted after this long with no push (default 30m)
	MaxDuration          Duration `toml:"max_duration"`             // deleted this long after it started (default 12h)
	SessionsPerIPPerHour int      `toml:"sessions_per_ip_per_hour"` // anonymous creations per client address per hour (3)
	ConcurrentPerIP      int      `toml:"concurrent_per_ip"`        // live anonymous sessions per client address (1)
	MaxFiles             int      `toml:"max_files"`                // files per anonymous project (2000)
	MaxBytes             int64    `toml:"max_bytes"`                // bytes per anonymous project (20 MiB)
	MaxFileSize          int64    `toml:"max_file_size"`            // bytes per file, anonymous (256 KiB)
	PushRate             float64  `toml:"push_rate"`                // requests per second per anonymous token, burst 10x (5)
	MaxViewers           int      `toml:"max_viewers"`              // waiting viewers per anonymous session (100)
	MaxSessions          int      `toml:"max_sessions"`             // live anonymous sessions, whole server (20)
	MaxTotalBytes        int64    `toml:"max_total_bytes"`          // bytes held by anonymous sessions, whole server (500 MiB)
}

// EffectiveThrowaway fills unset throwaway settings with their defaults (-1 becomes 0 =
// unlimited for the counts and sizes).
func (c *Config) EffectiveThrowaway() Throwaway {
	t := c.Throwaway
	if t.IdleTimeout.Duration == 0 {
		t.IdleTimeout.Duration = 30 * time.Minute
	}
	if t.MaxDuration.Duration == 0 {
		t.MaxDuration.Duration = 12 * time.Hour
	}
	if t.IdleTimeout.Duration < 0 {
		t.IdleTimeout.Duration = 0
	}
	if t.MaxDuration.Duration < 0 {
		t.MaxDuration.Duration = 0
	}
	di := func(v *int, d int) {
		if *v == 0 {
			*v = d
		}
		if *v < 0 {
			*v = 0
		}
	}
	d64 := func(v *int64, d int64) {
		if *v == 0 {
			*v = d
		}
		if *v < 0 {
			*v = 0
		}
	}
	di(&t.SessionsPerIPPerHour, 3)
	di(&t.ConcurrentPerIP, 1)
	di(&t.MaxFiles, 2000)
	d64(&t.MaxBytes, 20<<20)
	d64(&t.MaxFileSize, 256<<10)
	if t.PushRate == 0 {
		t.PushRate = 5
	}
	if t.PushRate < 0 {
		t.PushRate = 0
	}
	di(&t.MaxViewers, 100)
	di(&t.MaxSessions, 20)
	d64(&t.MaxTotalBytes, 500<<20)
	return t
}

// Discord configures Discord mode (docs/DISCORD.md): the codeshow Activity, Discord-linked push
// tokens for streamers (`:Codeshow discord`) and the relay API on the public listener.
type Discord struct {
	Enabled          bool     `toml:"enabled"`
	ApplicationID    string   `toml:"application_id"`     // the Developer Portal's Application ID (= OAuth2 client id)
	ClientSecret     string   `toml:"-"`                  // read from client_secret_file / $CODESHOW_DISCORD_CLIENT_SECRET only
	ClientSecretFile string   `toml:"client_secret_file"` // 0600 file with the OAuth2 client secret
	BotToken         string   `toml:"-"`                  // read from bot_token_file / $CODESHOW_DISCORD_BOT_TOKEN only
	BotTokenFile     string   `toml:"bot_token_file"`     // 0600 file with the app's bot token (verifies Activity instance membership)
	SessionTTL       Duration `toml:"session_ttl"`        // a Discord session is deleted this long after it started (default and max 24h)
	TokenTTL         Duration `toml:"token_ttl"`          // lifetime of a Discord-linked push token (default 720h)
	ActivityTokenTTL Duration `toml:"activity_token_ttl"` // lifetime of an Activity bearer token (default 1h; the Activity refreshes it)
	// PublicOnly: the public listener serves only the Discord routes (default true). false keeps
	// the general read-only viewer there too (every live session reachable by its link).
	PublicOnly *bool `toml:"public_only"`
	// Limits per Discord user and per client address (defaults in EffectiveDiscord). Sizes and
	// server-wide caps come from [throwaway]; Discord and anonymous sessions share those caps.
	ConcurrentPerUser      int     `toml:"concurrent_per_user"`        // live sessions per Discord user (1)
	SessionsPerUserPerHour int     `toml:"sessions_per_user_per_hour"` // new sessions per Discord user per hour (6)
	SessionsPerIPPerHour   int     `toml:"sessions_per_ip_per_hour"`   // new Discord sessions per client address per hour (20)
	SignInsPerIPPerHour    int     `toml:"signins_per_ip_per_hour"`    // CLI sign-ins per client address per hour (60)
	ActivityRate           float64 `toml:"activity_rate"`              // Activity API requests per second per Discord user (20, burst 10x)
	// Discord endpoints (tests point these at a fake Discord).
	AuthorizeURL string `toml:"authorize_url"` // default https://discord.com/oauth2/authorize
	APIURL       string `toml:"api_url"`       // default https://discord.com/api (token: <api>/oauth2/token)
}

// DiscordPublicOnly reports whether the public listener serves only the Discord routes.
func (d Discord) DiscordPublicOnly() bool { return d.PublicOnly == nil || *d.PublicOnly }

// EffectiveDiscord fills unset Discord settings with their defaults.
func (c *Config) EffectiveDiscord() Discord {
	d := c.Discord
	if d.SessionTTL.Duration <= 0 || d.SessionTTL.Duration > 24*time.Hour {
		d.SessionTTL.Duration = 24 * time.Hour
	}
	if d.TokenTTL.Duration <= 0 {
		d.TokenTTL.Duration = 30 * 24 * time.Hour
	}
	if d.ActivityTokenTTL.Duration <= 0 {
		d.ActivityTokenTTL.Duration = time.Hour
	}
	def := func(v *int, x int) {
		if *v == 0 {
			*v = x
		}
		if *v < 0 {
			*v = 0
		}
	}
	def(&d.ConcurrentPerUser, 1)
	def(&d.SessionsPerUserPerHour, 6)
	def(&d.SessionsPerIPPerHour, 20)
	def(&d.SignInsPerIPPerHour, 60)
	if d.ActivityRate == 0 {
		d.ActivityRate = 20
	}
	if d.ActivityRate < 0 {
		d.ActivityRate = 0
	}
	if d.AuthorizeURL == "" {
		d.AuthorizeURL = "https://discord.com/oauth2/authorize"
	}
	if d.APIURL == "" {
		d.APIURL = "https://discord.com/api"
	}
	d.APIURL = strings.TrimSuffix(d.APIURL, "/")
	return d
}

// CheckDiscord reports what is missing or unsafe in an enabled Discord configuration.
func (c *Config) CheckDiscord() error {
	d := c.Discord
	if !d.Enabled {
		return nil
	}
	var missing []string
	if d.ApplicationID == "" {
		missing = append(missing, "application_id")
	} else if !isDigits(d.ApplicationID) {
		return fmt.Errorf("[discord] application_id %q: expected the numeric Application ID from the Developer Portal", d.ApplicationID)
	}
	if d.ClientSecret == "" {
		missing = append(missing, "client_secret_file")
	}
	if d.BotToken == "" {
		missing = append(missing, "bot_token_file")
	}
	if c.PublicURL == "" {
		missing = append(missing, "public_url (the sign-in redirect is absolute)")
	}
	if len(missing) > 0 {
		return fmt.Errorf("[discord] enabled = true needs: %s (see docs/DISCORD.md)", strings.Join(missing, ", "))
	}
	return nil
}

func isDigits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != "" && len(s) <= 20
}

// Auth configures sign-in for hosted mode.
type Auth struct {
	Signup     *bool      `toml:"signup"`      // allow new accounts (default true when a provider is configured)
	SessionTTL Duration   `toml:"session_ttl"` // browser sign-in lifetime (default 720h)
	Admins     []string   `toml:"admins"`      // identities made admin at sign-in: "github-id:NUMERIC_ID" or "email:ADDR" (not logins: they can change hands)
	GitHub     GitHubAuth `toml:"github"`
	Email      EmailAuth  `toml:"email"`
}

// GitHubAuth is a GitHub OAuth app. The URLs default to github.com and exist so tests (and
// GitHub Enterprise) can point elsewhere.
type GitHubAuth struct {
	ClientID         string `toml:"client_id"`
	ClientSecret     string `toml:"client_secret"` // or client_secret_file / $CODESHOW_GITHUB_CLIENT_SECRET
	ClientSecretFile string `toml:"client_secret_file"`
	AuthorizeURL     string `toml:"authorize_url"`
	TokenURL         string `toml:"token_url"`
	APIURL           string `toml:"api_url"`
}

// Enabled reports whether GitHub sign-in is configured.
func (g GitHubAuth) Enabled() bool { return g.ClientID != "" && g.ClientSecret != "" }

// EmailAuth is email magic-link sign-in. With capture_dir set, mails are written there as
// files instead of being sent (tests, or an operator who relays them some other way).
type EmailAuth struct {
	From             string   `toml:"from"`
	SMTPHost         string   `toml:"smtp_host"`
	SMTPPort         int      `toml:"smtp_port"`
	SMTPUser         string   `toml:"smtp_user"`
	SMTPPassword     string   `toml:"smtp_password"` // or smtp_password_file / $CODESHOW_SMTP_PASSWORD
	SMTPPasswordFile string   `toml:"smtp_password_file"`
	CaptureDir       string   `toml:"capture_dir"`
	LinkTTL          Duration `toml:"link_ttl"` // default 15m
}

// Enabled reports whether email sign-in is configured.
func (e EmailAuth) Enabled() bool { return e.From != "" && (e.SMTPHost != "" || e.CaptureDir != "") }

// SignupOpen reports whether new accounts may be created from the web.
func (a Auth) SignupOpen() bool {
	if !a.GitHub.Enabled() && !a.Email.Enabled() {
		return false
	}
	return a.Signup == nil || *a.Signup
}

// Publish configures `codeshow publish` (GitHub Pages export).
type Publish struct {
	Remote    string `toml:"remote"`     // git remote URL of the Pages repo
	Branch    string `toml:"branch"`     // default gh-pages
	Checkout  string `toml:"checkout"`   // local working copy; default <data_dir>/pages
	SiteURL   string `toml:"site_url"`   // e.g. https://OWNER.github.io/REPO/
	ViewerDir string `toml:"viewer_dir"` // bundle to publish; default: viewer_dir / embedded
	SiteDir   string `toml:"site_dir"`   // optional landing page for the site root (scripts/build-site.sh → site/dist)
}

// Funnel configures `codeshow live` (tailscale funnel for the read-only listener).
type Funnel struct {
	Tailscale string `toml:"tailscale"`  // tailscale CLI; default "tailscale"
	HTTPSPort int    `toml:"https_port"` // funnel port: 443, 8443 or 10000
	Target    string `toml:"target"`     // default http://<public_listen>
}

// Duration is a time.Duration that reads "12h" from TOML.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	d.Duration = v
	return err
}

func (d Duration) MarshalText() ([]byte, error) { return []byte(d.String()), nil }

// Home returns the user's home directory ("" if unknown).
func Home() string {
	h, _ := os.UserHomeDir()
	return h
}

// ConfigDir is ~/.config/codeshow ($XDG_CONFIG_HOME honoured; %APPDATA%\codeshow on Windows).
func ConfigDir() string {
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

// DefaultDataDir is ~/.local/share/codeshow ($XDG_DATA_HOME honoured; %LOCALAPPDATA% on Windows).
func DefaultDataDir() string {
	if x := os.Getenv("XDG_DATA_HOME"); x != "" {
		return filepath.Join(x, "codeshow")
	}
	if runtime.GOOS == "windows" {
		if a := os.Getenv("LOCALAPPDATA"); a != "" {
			return filepath.Join(a, "codeshow")
		}
	}
	return filepath.Join(Home(), ".local", "share", "codeshow")
}

// Defaults returns the built-in configuration.
func Defaults() *Config {
	return &Config{
		Listen:      "127.0.0.1:7773",
		DataDir:     DefaultDataDir(),
		IdleEnd:     Duration{12 * time.Hour},
		MaxFiles:    20000,
		MaxBytes:    200 << 20,
		MaxFileSize: 1 << 20,
		Publish:     Publish{Branch: "gh-pages"},
		Funnel:      Funnel{Tailscale: "tailscale", HTTPSPort: 443},
	}
}

// ExpandHome turns a leading ~/ into the home directory.
func ExpandHome(p string) string {
	if p == "~" {
		return Home()
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(Home(), p[2:])
	}
	return p
}

// Load reads defaults, then the file (explicit path, else $CODESHOW_CONFIG, else
// ConfigDir()/server.toml if it exists), then the environment.
func Load(path string) (*Config, error) {
	c := Defaults()
	if path == "" {
		path = os.Getenv("CODESHOW_CONFIG")
	}
	explicit := path != ""
	if path == "" {
		path = filepath.Join(ConfigDir(), "server.toml")
	}
	path = ExpandHome(path)
	if _, err := os.Stat(path); err == nil {
		md, err := toml.DecodeFile(path, c)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if und := md.Undecoded(); len(und) > 0 {
			return nil, fmt.Errorf("%s: unknown setting %q", path, und[0].String())
		}
		c.Path = path
	} else if explicit {
		return nil, fmt.Errorf("config file %s: %w", path, err)
	}
	env := func(k string, dst *string) {
		if v := os.Getenv(k); v != "" {
			*dst = v
		}
	}
	env("CODESHOW_LISTEN", &c.Listen)
	env("CODESHOW_PUBLIC_LISTEN", &c.PublicListen)
	env("CODESHOW_DATA", &c.DataDir)
	env("CODESHOW_VIEWER_DIR", &c.ViewerDir)
	env("CODESHOW_PUBLIC_URL", &c.PublicURL)
	env("CODESHOW_HOME_URL", &c.HomeURL)
	env("CODESHOW_GITHUB_CLIENT_SECRET", &c.Auth.GitHub.ClientSecret)
	env("CODESHOW_SMTP_PASSWORD", &c.Auth.Email.SMTPPassword)
	env("CODESHOW_DISCORD_CLIENT_SECRET", &c.Discord.ClientSecret)
	env("CODESHOW_DISCORD_BOT_TOKEN", &c.Discord.BotToken)
	if v := os.Getenv("CODESHOW_HOSTED"); v == "1" || v == "true" {
		c.Hosted = true
	}
	for _, sf := range []struct{ file, dst *string }{
		{&c.Auth.GitHub.ClientSecretFile, &c.Auth.GitHub.ClientSecret},
		{&c.Auth.Email.SMTPPasswordFile, &c.Auth.Email.SMTPPassword},
	} {
		if *sf.file != "" && *sf.dst == "" {
			b, err := os.ReadFile(ExpandHome(*sf.file))
			if err != nil {
				return nil, fmt.Errorf("secret file: %w", err)
			}
			*sf.dst = strings.TrimSpace(string(b))
		}
	}
	// Discord secrets: only from 0600 files (or the environment), never from the config itself.
	for _, sf := range []struct {
		name      string
		file, dst *string
	}{
		{"client_secret_file", &c.Discord.ClientSecretFile, &c.Discord.ClientSecret},
		{"bot_token_file", &c.Discord.BotTokenFile, &c.Discord.BotToken},
	} {
		if *sf.file == "" || *sf.dst != "" {
			continue
		}
		p := ExpandHome(*sf.file)
		fi, err := os.Stat(p)
		if err != nil {
			return nil, fmt.Errorf("[discord] %s: %w", sf.name, err)
		}
		if runtime.GOOS != "windows" && fi.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("[discord] %s %s is readable by other users; run: chmod 600 %s", sf.name, p, p)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, fmt.Errorf("[discord] %s: %w", sf.name, err)
		}
		*sf.dst = strings.TrimSpace(string(b))
	}
	for _, a := range c.Auth.Admins {
		a = strings.TrimSpace(a)
		if !strings.HasPrefix(a, "github-id:") && !strings.HasPrefix(a, "email:") {
			return nil, fmt.Errorf("%s: auth.admins entry %q: use \"github-id:<numeric id>\" (from https://api.github.com/users/LOGIN) or \"email:<address>\"; GitHub logins can be renamed and re-registered by someone else", path, a)
		}
	}
	c.Finish()
	return c, nil
}

// Finish fills derived defaults and expands ~ in paths. Call again after applying flags.
func (c *Config) Finish() {
	c.DataDir = ExpandHome(c.DataDir)
	c.ViewerDir = ExpandHome(c.ViewerDir)
	c.Publish.Checkout = ExpandHome(c.Publish.Checkout)
	c.Publish.ViewerDir = ExpandHome(c.Publish.ViewerDir)
	c.Publish.SiteDir = ExpandHome(c.Publish.SiteDir)
	if c.Publish.Branch == "" {
		c.Publish.Branch = "gh-pages"
	}
	if c.Publish.Checkout == "" {
		c.Publish.Checkout = filepath.Join(c.DataDir, "pages")
	}
	if c.Publish.ViewerDir == "" {
		c.Publish.ViewerDir = c.ViewerDir
	}
	if c.Funnel.Tailscale == "" {
		c.Funnel.Tailscale = "tailscale"
	}
	if c.Funnel.Target == "" && c.PublicListen != "" {
		c.Funnel.Target = "http://" + c.PublicListen
	}
	if c.PublicURL != "" && !strings.HasSuffix(c.PublicURL, "/") {
		c.PublicURL += "/"
	}
	c.Auth.Email.CaptureDir = ExpandHome(c.Auth.Email.CaptureDir)
	g := &c.Auth.GitHub
	if g.AuthorizeURL == "" {
		g.AuthorizeURL = "https://github.com/login/oauth/authorize"
	}
	if g.TokenURL == "" {
		g.TokenURL = "https://github.com/login/oauth/access_token"
	}
	if g.APIURL == "" {
		g.APIURL = "https://api.github.com"
	}
	if c.Auth.Email.SMTPPort == 0 {
		c.Auth.Email.SMTPPort = 587
	}
	if c.Auth.Email.LinkTTL.Duration == 0 {
		c.Auth.Email.LinkTTL.Duration = 15 * time.Minute
	}
	if c.Auth.SessionTTL.Duration == 0 {
		c.Auth.SessionTTL.Duration = 30 * 24 * time.Hour
	}
}

// EffectiveLimits fills unset limits with the defaults for the mode: generous for single-user
// (it is your own server), conservative for hosted. -1 (unlimited) becomes 0 in the result.
func (c *Config) EffectiveLimits() Limits {
	l := c.Limits
	def := func(v *int64, single, hosted int64) {
		if *v == 0 {
			*v = single
			if c.Hosted {
				*v = hosted
			}
		}
		if *v < 0 {
			*v = 0
		}
	}
	defi := func(v *int, single, hosted int) {
		x := int64(*v)
		def(&x, int64(single), int64(hosted))
		*v = int(x)
	}
	deff := func(v *float64, single, hosted float64) {
		if *v == 0 {
			*v = single
			if c.Hosted {
				*v = hosted
			}
		}
		if *v < 0 {
			*v = 0
		}
	}
	def(&l.StoragePerAccount, -1, 500<<20)
	defi(&l.LiveSessions, -1, 3)
	defi(&l.KeysPerAccount, -1, 20)
	defi(&l.ViewersPerSession, 1000, 300)
	deff(&l.KeyRate, 50, 20)
	deff(&l.IPRate, 200, 50)
	defi(&l.AuthPerHour, 60, 20)
	defi(&l.SignupsPerHour, 0, 30)
	if l.TrustedProxies == nil {
		l.TrustedProxies = []string{"127.0.0.1/32", "::1/128"}
	}
	return l
}
