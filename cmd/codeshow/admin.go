package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/lcommit/codeshow/internal/store"
)

const adminUsage = `codeshow admin — operate a codeshow server (works on the data directory; the running
server picks up changes within seconds). <user> is an id, email, GitHub login or name.

  codeshow admin users                          list accounts with usage
  codeshow admin users add --name N [--email E] [--admin]
  codeshow admin keys [<user>]                  list keys (all, or one account's)
  codeshow admin keys new <user> [--name N] [--expires 720h] [--scopes push-live,read-private]
  codeshow admin revoke <key-id|prefix>         revoke any key
  codeshow admin suspend <user>                 keys stop working, browser sessions end
  codeshow admin unsuspend <user>
  codeshow admin role <user> admin|user
  codeshow admin quota <user> [--storage 1GB] [--live-sessions N] [--max-files N] [--max-bytes 200MB]
                                                (0 = server default, -1 = unlimited; no flags = show)
  codeshow admin takedown <link|session|snapshot> [--reason TEXT]
  codeshow admin restore <link|session|snapshot>
  codeshow admin reports [--all]                abuse reports
  codeshow admin resolve <report-id>
  codeshow admin delete-session <session>       delete a session and its snapshots
  codeshow admin throwaway list                 live throwaway sessions (keyed and anonymous)
  codeshow admin throwaway end <session|link>   delete a throwaway session now
  codeshow admin discord sessions               live Discord sessions, their streamer and Activity instances
  codeshow admin discord tokens                 Discord sign-in tokens (prefixes only)
  codeshow admin discord end <session>          delete a Discord session now
  codeshow admin discord revoke <token-id|prefix>   revoke a streamer's Discord sign-in
  codeshow admin discord ban <discord-user-id>  block a Discord user: tokens revoked, sessions deleted, no new sign-in
  codeshow admin discord unban <discord-user-id>
  codeshow admin delete-user <user> --confirm <name>
  codeshow admin login-link <user>              one-time sign-in link for the web pages (15 min)
  codeshow admin gc                             reclaim storage now

Common flags: --config FILE, --data DIR.
`

func cmdAdmin(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(adminUsage)
		return nil
	}
	sub, args := args[0], args[1:]
	fset := flag.NewFlagSet("admin "+sub, flag.ExitOnError)
	load := commonFlags(fset)
	name := fset.String("name", "", "name (users add, keys new)")
	email := fset.String("email", "", "email identity (users add)")
	isAdmin := fset.Bool("admin", false, "make the new account an admin (users add)")
	expires := fset.Duration("expires", 0, "key lifetime, e.g. 720h (keys new); 0 = never")
	scopes := fset.String("scopes", store.ScopePushLive, "comma-separated key scopes (keys new)")
	storage := fset.String("storage", "", "storage quota, e.g. 500MB, 2GB, 0, -1 (quota)")
	liveSessions := fset.String("live-sessions", "", "concurrent live sessions (quota)")
	maxFiles := fset.String("max-files", "", "files per project (quota)")
	maxBytes := fset.String("max-bytes", "", "bytes per project, e.g. 200MB (quota)")
	reason := fset.String("reason", "", "takedown reason (shown to the account owner)")
	all := fset.Bool("all", false, "include resolved reports (reports)")
	confirm := fset.String("confirm", "", "the account name, to confirm delete-user")
	pos := parseArgs(fset, args)
	c, err := load()
	if err != nil {
		return err
	}
	st, err := store.Open(c.DataDir)
	if err != nil {
		return err
	}
	defer st.Close()
	ctx := context.Background()
	if _, err := st.EnsureAdmin(ctx); err != nil {
		return err
	}
	arg := func(i int, what string) (string, error) {
		if len(pos) <= i {
			return "", fmt.Errorf("admin %s: missing %s (see codeshow admin --help)", sub, what)
		}
		return pos[i], nil
	}
	user := func(i int) (*store.AccountInfo, error) {
		ref, err := arg(i, "<user>")
		if err != nil {
			return nil, err
		}
		return st.FindAccount(ctx, ref)
	}
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	defer tw.Flush()

	switch sub {
	case "users", "user":
		if len(pos) > 0 && pos[0] == "add" {
			if *name == "" {
				return errors.New("admin users add: --name is required")
			}
			role := "user"
			if *isAdmin {
				role = "admin"
			}
			a, err := st.CreateAccount(ctx, store.NewAccount{Name: *name, Email: *email, Role: role})
			if err != nil {
				return err
			}
			fmt.Printf("created account %d (%s, %s). Next: codeshow admin keys new %d   or   codeshow admin login-link %d\n", a.ID, a.Name, a.Role, a.ID, a.ID)
			return nil
		}
		list, err := st.ListAccounts(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tNAME\tIDENTITY\tROLE\tSTATUS\tCREATED\tKEYS\tSESSIONS\tLIVE\tSTORAGE\tQUOTA")
		for _, a := range list {
			ident := strings.TrimSpace(strings.Join([]string{ghIdent(a), a.Email}, " "))
			status := "active"
			if a.Suspended {
				status = "suspended"
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%d\t%d\t%d\t%s\t%s\n", a.ID, a.Name, dash(ident), a.Role, status,
				a.Created.Local().Format("2006-01-02"), a.Keys, a.Sessions, a.LiveSessions, fmtBytes(a.Storage), fmtQuota(a.Quota))
		}
		return nil

	case "keys", "key":
		if len(pos) > 0 && (pos[0] == "new" || pos[0] == "create") {
			a, err := user(1)
			if err != nil {
				return err
			}
			var exp *time.Time
			if *expires > 0 {
				t := time.Now().Add(*expires)
				exp = &t
			}
			n := *name
			if n == "" {
				n = "admin-issued"
			}
			token, k, err := st.CreateKey(ctx, a.ID, n, strings.Split(*scopes, ","), exp)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "new key %q (id %d) for account %d (%s), shown once:\n", k.Name, k.ID, a.ID, a.Name)
			fmt.Println(token)
			return nil
		}
		var acct int64
		if len(pos) > 0 {
			a, err := user(0)
			if err != nil {
				return err
			}
			acct = a.ID
		}
		keys, err := st.ListKeys(ctx, acct)
		if err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tACCOUNT\tPREFIX\tNAME\tSCOPES\tCREATED\tLAST USED\tEXPIRES\tSTATUS")
		for _, k := range keys {
			fmt.Fprintf(tw, "%d\t%d\t%s…\t%s\t%s\t%s\t%s\t%s\t%s\n", k.ID, k.AccountID, k.Prefix, k.Name, strings.Join(k.Scopes, ","),
				k.Created.Local().Format("2006-01-02 15:04"), fmtTime(k.LastUsed), fmtTime(k.Expires), keyStatus(k))
		}
		return nil

	case "revoke":
		ref, err := arg(0, "<key-id|prefix>")
		if err != nil {
			return err
		}
		if err := st.RevokeKey(ctx, 0, strings.TrimSuffix(ref, "…")); err != nil {
			return fmt.Errorf("revoke %s: %w", ref, err)
		}
		fmt.Println("revoked")
		return nil

	case "suspend", "unsuspend":
		a, err := user(0)
		if err != nil {
			return err
		}
		if err := st.SetSuspended(ctx, a.ID, sub == "suspend"); err != nil {
			return err
		}
		fmt.Printf("account %d (%s) %sed\n", a.ID, a.Name, sub)
		return nil

	case "role":
		a, err := user(0)
		if err != nil {
			return err
		}
		role, err := arg(1, "admin|user")
		if err != nil {
			return err
		}
		if err := st.SetRole(ctx, a.ID, role); err != nil {
			return err
		}
		fmt.Printf("account %d (%s) is now %s\n", a.ID, a.Name, role)
		return nil

	case "quota":
		a, err := user(0)
		if err != nil {
			return err
		}
		q := a.Quota
		changed := false
		if *storage != "" {
			if q.Storage, err = parseSize(*storage); err != nil {
				return err
			}
			changed = true
		}
		if *maxBytes != "" {
			if q.MaxBytes, err = parseSize(*maxBytes); err != nil {
				return err
			}
			changed = true
		}
		for _, f := range []struct {
			v   string
			dst *int
		}{{*liveSessions, &q.LiveSessions}, {*maxFiles, &q.MaxFiles}} {
			if f.v != "" {
				if *f.dst, err = strconv.Atoi(f.v); err != nil {
					return fmt.Errorf("not a number: %q", f.v)
				}
				changed = true
			}
		}
		if changed {
			if err := st.SetQuota(ctx, a.ID, q); err != nil {
				return err
			}
		}
		l := c.EffectiveLimits()
		fmt.Printf("account %d (%s): storage %s used; overrides %s; server defaults: storage %s, live sessions %s, files %d, bytes %s\n",
			a.ID, a.Name, fmtBytes(a.Storage), fmtQuota(q), limitStr(l.StoragePerAccount, true), limitStr(int64(l.LiveSessions), false), c.MaxFiles, fmtBytes(c.MaxBytes))
		return nil

	case "takedown", "restore":
		target, err := arg(0, "<link|session|snapshot>")
		if err != nil {
			return err
		}
		var ss *store.Session
		if sub == "takedown" {
			ss, err = st.TakeDown(ctx, target, *reason)
		} else {
			ss, err = st.Restore(ctx, target)
		}
		if err != nil {
			return err
		}
		if ss.Deleted {
			fmt.Printf("throwaway session %s deleted (nothing of it is kept)\n", ss.ID)
			return nil
		}
		fmt.Printf("session %s (account %d, %q): %s\n", ss.ID, ss.AccountID, ss.Title, map[bool]string{true: "taken down: " + ss.TakenDown, false: "restored"}[ss.TakenDown != ""])
		return nil

	case "throwaway":
		what, err := arg(0, "list|end")
		if err != nil {
			return err
		}
		switch what {
		case "list":
			list, err := st.ListThrowaway(ctx)
			if err != nil {
				return err
			}
			t := c.EffectiveThrowaway()
			fmt.Fprintln(tw, "SESSION\tKIND\tOWNER\tSTARTED\tLAST PUSH\tFILES\tBYTES\tTITLE")
			for _, x := range list {
				kind, owner := "keyed", fmt.Sprintf("%s (account %d)", x.Account, x.AccountID)
				if x.Anonymous {
					kind, owner = "anonymous", "-"
				} else if x.Discord {
					kind = "discord"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%d\t%s\t%s\n", x.ID, kind, owner, x.Started.Local().Format("2006-01-02 15:04"),
					x.Updated.Local().Format("15:04:05"), x.Files, fmtBytes(x.Bytes), x.Title)
			}
			tw.Flush()
			fmt.Printf("\n%d live; idle timeout %s, max duration %s; anonymous sessions %s\n", len(list), t.IdleTimeout.Duration, t.MaxDuration.Duration,
				map[bool]string{true: "enabled", false: "disabled"}[t.Anonymous])
			return nil
		case "end":
			target, err := arg(1, "<session|link>")
			if err != nil {
				return err
			}
			ss, err := st.ResolveTarget(ctx, target)
			if err != nil {
				return err
			}
			if !ss.Throwaway {
				return fmt.Errorf("session %s is not a throwaway session (use takedown or delete-session)", ss.ID)
			}
			if err := st.DeleteThrowaway(ctx, ss.ID); err != nil {
				return err
			}
			fmt.Printf("throwaway session %s deleted; its viewers see that it has ended\n", ss.ID)
			return nil
		}
		return fmt.Errorf("unknown: codeshow admin throwaway %s (list|end)", what)

	case "discord":
		what, err := arg(0, "sessions|tokens|end|revoke|ban|unban")
		if err != nil {
			return err
		}
		switch what {
		case "sessions":
			list, err := st.ListDiscordSessions(ctx)
			if err != nil {
				return err
			}
			fmt.Fprintln(tw, "SESSION\tSTREAMER\tDISCORD ID\tSTARTED\tLAST PUSH\tEXPIRES\tINSTANCES\tTITLE")
			for _, b := range list {
				exp := "-"
				if b.Session.Expires != nil {
					exp = b.Session.Expires.Local().Format("01-02 15:04")
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", b.Session.ID, b.User, b.DiscordID, b.Session.Started.Local().Format("2006-01-02 15:04"),
					b.Session.Updated.Local().Format("15:04:05"), exp, len(st.SessionInstances(ctx, b.Session.ID)), b.Session.Title)
			}
			tw.Flush()
			d := c.EffectiveDiscord()
			fmt.Printf("\n%d live; Discord mode %s, session ttl %s\n", len(list), map[bool]string{true: "on", false: "off"}[c.Discord.Enabled], d.SessionTTL.Duration)
			return nil
		case "tokens":
			list, err := st.ListDiscordTokens(ctx)
			if err != nil {
				return err
			}
			fmt.Fprintln(tw, "ID\tPREFIX\tSTREAMER\tDISCORD ID\tCREATED\tEXPIRES\tLAST USED\tSTATE")
			for _, t := range list {
				state, used := "active", "never"
				if t.Revoked != nil {
					state = "revoked"
				} else if time.Now().After(t.Expires) {
					state = "expired"
				}
				if t.LastUsed != nil {
					used = t.LastUsed.Local().Format("2006-01-02 15:04")
				}
				fmt.Fprintf(tw, "%d\t%s…\t%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Prefix, t.User, t.DiscordID, t.Created.Local().Format("2006-01-02"),
					t.Expires.Local().Format("2006-01-02"), used, state)
			}
			tw.Flush()
			return nil
		case "end":
			target, err := arg(1, "<session>")
			if err != nil {
				return err
			}
			ss, err := st.ResolveTarget(ctx, target)
			if err != nil {
				return err
			}
			if !ss.Discord {
				return fmt.Errorf("session %s is not a Discord session", ss.ID)
			}
			if err := st.DeleteThrowaway(ctx, ss.ID); err != nil {
				return err
			}
			fmt.Printf("Discord session %s deleted; the Activity shows that it has ended\n", ss.ID)
			return nil
		case "revoke":
			ref, err := arg(1, "<token-id|prefix>")
			if err != nil {
				return err
			}
			if err := st.RevokeDiscordTokenByRef(ctx, ref); err != nil {
				return err
			}
			fmt.Println("revoked; the streamer's next push is refused (their live session ends when it idles out, or: codeshow admin discord end)")
			return nil
		case "ban":
			id, err := arg(1, "<discord-user-id>")
			if err != nil {
				return err
			}
			ids, err := st.BanDiscordUser(ctx, id)
			if err != nil {
				return err
			}
			for _, sid := range ids {
				if err := st.DeleteThrowaway(ctx, sid); err != nil && !errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("delete session %s: %w", sid, err)
				}
			}
			fmt.Printf("Discord user %s banned: sign-ins revoked, %d session(s) deleted; they cannot sign in again until codeshow admin discord unban\n", id, len(ids))
			return nil
		case "unban":
			id, err := arg(1, "<discord-user-id>")
			if err != nil {
				return err
			}
			if err := st.UnbanDiscordUser(ctx, id); err != nil {
				return err
			}
			fmt.Printf("Discord user %s may sign in again\n", id)
			return nil
		}
		return fmt.Errorf("unknown: codeshow admin discord %s (sessions|tokens|end|revoke|ban|unban)", what)

	case "reports":
		list, err := st.ListReports(ctx, *all)
		if err != nil {
			return err
		}
		fmt.Fprintln(tw, "ID\tCREATED\tSTATUS\tREASON\tTARGET\tCONTACT\tDETAILS")
		for _, r := range list {
			status := "open"
			if r.Resolved != nil {
				status = "resolved"
			}
			d := strings.ReplaceAll(r.Details, "\n", " ")
			if len(d) > 60 {
				d = d[:60] + "…"
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Created.Local().Format("2006-01-02 15:04"), status, r.Reason, r.Target, dash(r.Contact), dash(d))
		}
		return nil

	case "resolve":
		ref, err := arg(0, "<report-id>")
		if err != nil {
			return err
		}
		id, err := strconv.ParseInt(ref, 10, 64)
		if err != nil {
			return fmt.Errorf("not a report id: %q", ref)
		}
		if err := st.ResolveReport(ctx, id); err != nil {
			return err
		}
		fmt.Println("resolved")
		return nil

	case "delete-session":
		target, err := arg(0, "<session>")
		if err != nil {
			return err
		}
		ss, err := st.ResolveTarget(ctx, target)
		if err != nil {
			return err
		}
		if err := st.DeleteSession(ctx, 0, ss.ID); err != nil {
			return err
		}
		if ss.Throwaway {
			fmt.Printf("deleted throwaway session %s (files removed now)\n", ss.ID)
			return nil
		}
		fmt.Printf("deleted session %s (account %d) and its snapshots; storage is reclaimed by the server's next GC (or: codeshow admin gc)\n", ss.ID, ss.AccountID)
		return nil

	case "delete-user":
		a, err := user(0)
		if err != nil {
			return err
		}
		if *confirm != a.Name {
			return fmt.Errorf("this deletes account %d (%s) with %d sessions and all its keys and snapshots; repeat with --confirm %s", a.ID, a.Name, a.Sessions, a.Name)
		}
		if err := st.DeleteAccount(ctx, a.ID); err != nil {
			return err
		}
		fmt.Printf("deleted account %d (%s)\n", a.ID, a.Name)
		return nil

	case "login-link":
		a, err := user(0)
		if err != nil {
			return err
		}
		if c.PublicURL == "" {
			return errors.New("login-link needs public_url in the config (the link points at the web pages)")
		}
		token, err := st.CreateLoginToken(ctx, "account-"+strconv.FormatInt(a.ID, 10)+"@login-link.invalid", a.ID, 15*time.Minute)
		if err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "one-time sign-in link for account %d (%s), valid 15 minutes:\n", a.ID, a.Name)
		fmt.Println(c.PublicURL + "auth/email/verify?token=" + token)
		return nil

	case "gc":
		gs, err := st.GC(ctx, time.Hour)
		if err != nil {
			return err
		}
		fmt.Printf("removed %d unused ownerships, %d blob files (%s), %d expired sign-in records\n", gs.Ownerships, gs.Files, fmtBytes(gs.Bytes), gs.Expired)
		return nil
	}
	return fmt.Errorf("unknown admin command %q\n\n%s", sub, adminUsage)
}

func ghIdent(a *store.AccountInfo) string {
	if a.GitHubLogin == "" {
		return ""
	}
	return "github:" + a.GitHubLogin
}

func dash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func keyStatus(k *store.Key) string {
	switch {
	case k.Revoked != nil:
		return "revoked"
	case k.Expires != nil && time.Now().After(*k.Expires):
		return "expired"
	}
	return "active"
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1fGB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1fMB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1fKB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%dB", n)
}

func limitStr(n int64, bytes bool) string {
	if n == 0 {
		return "unlimited"
	}
	if bytes {
		return fmtBytes(n)
	}
	return strconv.FormatInt(n, 10)
}

func fmtQuota(q store.Quota) string {
	var p []string
	if q.Storage != 0 {
		p = append(p, "storage="+map[bool]string{true: "unlimited", false: fmtBytes(q.Storage)}[q.Storage < 0])
	}
	if q.LiveSessions != 0 {
		p = append(p, fmt.Sprintf("live=%d", q.LiveSessions))
	}
	if q.MaxFiles != 0 {
		p = append(p, fmt.Sprintf("files=%d", q.MaxFiles))
	}
	if q.MaxBytes != 0 {
		p = append(p, "bytes="+fmtBytes(q.MaxBytes))
	}
	if len(p) == 0 {
		return "default"
	}
	return strings.Join(p, ",")
}

// parseSize reads "500MB", "2GB", "1048576", "0" or "-1".
func parseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mult := int64(1)
	for _, u := range []struct {
		suf string
		m   int64
	}{{"GB", 1 << 30}, {"G", 1 << 30}, {"MB", 1 << 20}, {"M", 1 << 20}, {"KB", 1 << 10}, {"K", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(t, u.suf) {
			t, mult = strings.TrimSuffix(t, u.suf), u.m
			break
		}
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
	if err != nil {
		return 0, fmt.Errorf("not a size: %q (e.g. 500MB, 2GB, -1)", s)
	}
	if f < 0 {
		return -1, nil
	}
	return int64(f * float64(mult)), nil
}
