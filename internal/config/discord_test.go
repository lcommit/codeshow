package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestDiscordConfig(t *testing.T) {
	t.Setenv("CODESHOW_DISCORD_CLIENT_SECRET", "")
	t.Setenv("CODESHOW_DISCORD_BOT_TOKEN", "")
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	bot := filepath.Join(dir, "bot")
	os.WriteFile(secret, []byte("s3cret\n"), 0o600)
	os.WriteFile(bot, []byte("b0t\n"), 0o600)
	cfg := filepath.Join(dir, "server.toml")
	write := func(s string) {
		os.WriteFile(cfg, []byte(s), 0o600)
	}
	write(`public_url = "https://x.example/"
[discord]
enabled = true
application_id = "123456789012345678"
client_secret_file = "` + secret + `"
bot_token_file = "` + bot + `"
session_ttl = "72h"
`)
	c, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if c.Discord.ClientSecret != "s3cret" || c.Discord.BotToken != "b0t" {
		t.Fatalf("secrets: %q %q", c.Discord.ClientSecret, c.Discord.BotToken)
	}
	if err := c.CheckDiscord(); err != nil {
		t.Fatal(err)
	}
	d := c.EffectiveDiscord()
	if d.SessionTTL.Duration != 24*time.Hour || d.TokenTTL.Duration != 720*time.Hour || d.ActivityTokenTTL.Duration != time.Hour || !d.DiscordPublicOnly() ||
		d.ConcurrentPerUser != 1 || d.SessionsPerUserPerHour != 6 || d.SessionsPerIPPerHour != 20 || d.APIURL != "https://discord.com/api" {
		t.Fatalf("defaults: %+v", d)
	}

	// Secret files readable by others are refused.
	if runtime.GOOS != "windows" {
		os.Chmod(bot, 0o644)
		if _, err := Load(cfg); err == nil || !strings.Contains(err.Error(), "chmod 600") {
			t.Fatalf("0644 bot token file: %v", err)
		}
		os.Chmod(bot, 0o600)
	}
	// The environment works instead of files; missing pieces are named.
	write(`[discord]
enabled = true
application_id = "abc"
`)
	c, _ = Load(cfg)
	if err := c.CheckDiscord(); err == nil || !strings.Contains(err.Error(), "numeric") {
		t.Fatalf("non-numeric app id: %v", err)
	}
	write(`[discord]
enabled = true
application_id = "123"
`)
	c, _ = Load(cfg)
	err = c.CheckDiscord()
	for _, want := range []string{"client_secret_file", "bot_token_file", "public_url"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("missing %s not named: %v", want, err)
		}
	}
	t.Setenv("CODESHOW_DISCORD_CLIENT_SECRET", "from-env")
	t.Setenv("CODESHOW_DISCORD_BOT_TOKEN", "bot-env")
	c, _ = Load(cfg)
	if c.Discord.ClientSecret != "from-env" || c.Discord.BotToken != "bot-env" {
		t.Fatal("environment secrets not used")
	}
	// Secrets are never read from the config file itself.
	write(`[discord]
enabled = true
client_secret = "inline"
`)
	t.Setenv("CODESHOW_DISCORD_CLIENT_SECRET", "")
	if c, err := Load(cfg); err == nil && c.Discord.ClientSecret == "inline" {
		t.Fatal("an inline client_secret was accepted")
	}
	f := false
	if (Discord{PublicOnly: &f}).DiscordPublicOnly() {
		t.Fatal("public_only = false ignored")
	}
}
