package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/discord"
	"github.com/lcommit/codeshow/internal/exclude"
	"github.com/lcommit/codeshow/internal/server"
	"github.com/lcommit/codeshow/internal/store"
	"github.com/lcommit/codeshow/internal/web"
	"github.com/lcommit/codeshow/viewer"
	"golang.org/x/term"
)

// parseArgs parses flags that may appear before or after positional words
// ("codeshow live off --config x" and "codeshow live --config x off" mean the same) and returns
// the positional words. Go's flag package alone stops at the first positional word, which
// would silently ignore later flags such as --config.
func parseArgs(fset *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		fset.Parse(args)
		rest := fset.Args()
		if len(rest) == 0 {
			return pos
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// commonFlags registers --config and --data and returns a loader applying them.
func commonFlags(fset *flag.FlagSet) func() (*config.Config, error) {
	cfgPath := fset.String("config", "", "config file (default $CODESHOW_CONFIG or ~/.config/codeshow/server.toml)")
	data := fset.String("data", "", "data directory (default ~/.local/share/codeshow)")
	return func() (*config.Config, error) {
		c, err := config.Load(*cfgPath)
		if err != nil {
			return nil, err
		}
		if *data != "" {
			c.DataDir = *data
			c.Publish.Checkout = ""
		}
		c.Finish()
		return c, nil
	}
}

func cmdServe(args []string) error {
	fset := flag.NewFlagSet("serve", flag.ExitOnError)
	load := commonFlags(fset)
	listen := fset.String("listen", "", "ingest + viewer address (default 127.0.0.1:7773)")
	publicListen := fset.String("public-listen", "", "optional read-only listener without the ingest API (for funnel)")
	viewerDir := fset.String("viewer-dir", "", "viewer bundle directory (default: embedded, if built with -tags embedviewer)")
	publicURL := fset.String("public-url", "", "base URL used in viewer links (default: derived from requests)")
	hosted := fset.Bool("hosted", false, "multi-tenant mode: accounts, sign-in (GitHub / email), dashboard, admin, quotas")
	if pos := parseArgs(fset, args); len(pos) > 0 {
		return fmt.Errorf("serve: unexpected argument %q", pos[0])
	}
	c, err := load()
	if err != nil {
		return err
	}
	if *listen != "" {
		c.Listen = *listen
	}
	if *publicListen != "" {
		c.PublicListen = *publicListen
	}
	if *viewerDir != "" {
		c.ViewerDir = *viewerDir
	}
	if *publicURL != "" {
		c.PublicURL = *publicURL
	}
	if *hosted {
		c.Hosted = true
	}
	c.Finish()
	if c.Hosted && c.PublicURL == "" {
		return errors.New("--hosted needs --public-url (or public_url in the config): sign-in links and OAuth redirects are absolute")
	}

	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	st, err := store.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := firstRun(ctx, st, log, c.Hosted); err != nil {
		return err
	}

	var vfs fs.FS
	switch {
	case c.ViewerDir != "":
		if _, err := os.Stat(filepath.Join(c.ViewerDir, "index.html")); err != nil {
			return fmt.Errorf("viewer dir %s has no index.html (build it with viewer/build.sh)", c.ViewerDir)
		}
		vfs = os.DirFS(c.ViewerDir)
	case viewer.Embedded != nil:
		vfs = viewer.Embedded
	default:
		log.Warn("no viewer bundle: set --viewer-dir or build with -tags embedviewer; only the APIs are served")
	}

	rules := exclude.Default()
	rules.Extra = c.Exclude
	if c.MaxFileSize > 0 {
		rules.MaxFileSize = c.MaxFileSize
	}
	mode := "single-user"
	if c.Hosted {
		mode = "hosted"
	}
	var site map[string]string
	if c.HomeURL != "" && !c.Hosted {
		// The viewer sends a link with no #s= or #live= here (resolved against the viewer's own URL).
		site = map[string]string{"home": c.HomeURL}
	}
	srv := server.New(server.Options{
		Store: st, Viewer: vfs, PublicURL: c.PublicURL, Rules: rules, Site: site,
		MaxFiles: c.MaxFiles, MaxBytes: c.MaxBytes, Logger: log, Mode: mode,
		Limits: c.EffectiveLimits(), Throwaway: c.EffectiveThrowaway(), Discord: c.EffectiveDiscord(),
	})
	if c.Discord.Enabled {
		// Discord mode: the relay at /discord/ (Activity, sign-in, Discord-linked ingest). The
		// public listener then serves only that (public_only, default) — see docs/DISCORD.md.
		if err := c.CheckDiscord(); err != nil {
			return err
		}
		var act fs.FS
		if vfs != nil {
			if sub, err := fs.Sub(vfs, "discord"); err == nil {
				if _, err := fs.Stat(sub, "index.html"); err == nil {
					act = sub
				}
			}
		}
		if act == nil {
			log.Warn("Discord mode: the viewer bundle has no discord/ Activity (rebuild it with viewer/build.sh); only the APIs are served")
		}
		discord.New(discord.Options{Server: srv, Config: c.EffectiveDiscord(), PublicURL: c.PublicURL, Activity: act, Logger: log, ClientIPs: srv.ClientIPs()})
		log.Info("Discord mode", "application_id", c.Discord.ApplicationID, "public_listener", map[bool]string{true: "Discord routes only", false: "Discord routes + read-only viewer"}[c.EffectiveDiscord().DiscordPublicOnly()],
			"session_ttl", c.EffectiveDiscord().SessionTTL.String())
	}
	if c.Hosted {
		w, err := web.New(web.Options{Store: st, Server: srv, Config: c, Logger: log, ClientIPs: srv.ClientIPs()})
		if err != nil {
			return err
		}
		srv.SetWeb(w, w.Paths(), w.Site())
		log.Info("hosted mode", "github_signin", c.Auth.GitHub.Enabled(), "email_signin", c.Auth.Email.Enabled(),
			"signup_open", c.Auth.SignupOpen(), "email_capture", c.Auth.Email.CaptureDir != "")
		if !c.Auth.SignupOpen() {
			log.Info("signup is closed: create accounts with `codeshow admin users add` and keys with `codeshow admin keys new`")
		}
	} else if c.EffectiveThrowaway().Anonymous && c.PublicURL != "" {
		// Strangers can push content here: viewers get the Report link and the terms page;
		// reports are handled with `codeshow admin reports` / `codeshow admin throwaway end`.
		w, err := web.New(web.Options{Store: st, Server: srv, Config: c, Logger: log, ClientIPs: srv.ClientIPs(), ReportOnly: true})
		if err != nil {
			return err
		}
		srv.SetWeb(w, w.Paths(), w.Site())
	} else if c.EffectiveThrowaway().Anonymous {
		log.Warn("anonymous throwaway sessions without public_url: the viewer has no Report link (set public_url to enable the abuse form)")
	}
	go srv.Background(ctx, c.IdleEnd.Duration)
	if t := c.EffectiveThrowaway(); t.Anonymous {
		log.Info("anonymous throwaway sessions are enabled", "idle_timeout", t.IdleTimeout.String(), "max_duration", t.MaxDuration.String(),
			"per_ip_per_hour", t.SessionsPerIPPerHour, "concurrent_per_ip", t.ConcurrentPerIP, "max_sessions", t.MaxSessions)
	}

	errc := make(chan error, 2)
	var servers []*http.Server
	start := func(addr string, publicOnly bool) error {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		hs := &http.Server{Handler: srv.Handler(publicOnly), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
		servers = append(servers, hs)
		kind := "ingest+viewer"
		if publicOnly {
			kind = "read-only viewer"
		}
		log.Info("listening", "addr", ln.Addr().String(), "serves", kind, "data", c.DataDir, "version", server.Version)
		go func() { errc <- hs.Serve(ln) }()
		return nil
	}
	if err := start(c.Listen, false); err != nil {
		return err
	}
	if c.PublicListen != "" {
		if err := start(c.PublicListen, true); err != nil {
			return err
		}
	}
	select {
	case <-ctx.Done():
	case err := <-errc:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	}
	log.Info("shutting down")
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, hs := range servers {
		_ = hs.Shutdown(sctx)
	}
	return nil
}

// firstRun creates the admin account and its first key. The key is printed once when stderr is
// a terminal; otherwise (launchd, systemd, docker) it is written to <data>/initial-key (0600)
// so it never ends up in a log file.
func firstRun(ctx context.Context, st *store.Store, log *slog.Logger, hosted bool) error {
	created, err := st.EnsureAdmin(ctx)
	if err != nil {
		return err
	}
	if !created {
		return nil
	}
	token, k, err := st.CreateKey(ctx, 1, "initial", []string{store.ScopePushLive}, nil)
	if err != nil {
		return err
	}
	if hosted {
		log.Info("hosted mode: account 1 is the operator's admin account; sign in to the admin pages with `codeshow admin login-link admin`")
	}
	if term.IsTerminal(int(os.Stderr.Fd())) {
		fmt.Fprintf(os.Stderr, "\n  codeshow: first run — your admin key (shown once, stored only as a hash):\n\n    %s\n\n"+
			"  Put it in ~/.config/codeshow/key (chmod 600) or CODESHOW_KEY on the machine running Neovim.\n\n", token)
		return nil
	}
	p := filepath.Join(st.Dir, "initial-key")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		return err
	}
	log.Info("first run: admin key written to a 0600 file; copy it, then delete the file", "file", p, "key", k.Prefix+"…")
	return nil
}
