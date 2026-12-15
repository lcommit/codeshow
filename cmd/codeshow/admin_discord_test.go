package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/store"
)

// TestAdminDiscordCLI: `codeshow admin discord sessions|tokens|end|revoke`, takedown of a Discord
// session, and Discord accounts never showing up as users.
func TestAdminDiscordCLI(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st.EnsureAdmin(ctx)
	a, err := st.UpsertDiscordAccount(ctx, store.DiscordUser{ID: "700000000000000001", Name: "Streamy"})
	if err != nil {
		t.Fatal(err)
	}
	code, err := st.CreateDiscordGrant(ctx, a.ID, "challenge", "codeshow on laptop", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	tok, dt, err := st.ExchangeDiscordGrant(ctx, code, func(string) bool { return true }, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	ss, err := st.CreateDiscordSession(ctx, a.ID, "discord title", "iphash", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Bind(ctx, "inst-1", ss.ID); err != nil {
		t.Fatal(err)
	}
	other, _ := st.CreateSessionOpts(ctx, 1, "normal title", false)
	st.Close()

	run := func(args ...string) (string, error) {
		out, err := command(t, "", append(args, "--data", data)...).CombinedOutput()
		return string(out), err
	}
	out, err := run("admin", "discord", "sessions")
	if err != nil || !strings.Contains(out, ss.ID) || !strings.Contains(out, "Streamy") || !strings.Contains(out, "700000000000000001") || strings.Contains(out, other.ID) || !strings.Contains(out, "1 live") {
		t.Fatalf("sessions: %v\n%s", err, out)
	}
	out, err = run("admin", "discord", "tokens")
	if err != nil || !strings.Contains(out, dt.Prefix) || !strings.Contains(out, "active") || strings.Contains(out, tok) {
		t.Fatalf("tokens: %v\n%s", err, out)
	}
	if out, err := run("admin", "throwaway", "list"); err != nil || !strings.Contains(out, "discord") {
		t.Fatalf("throwaway list does not show the Discord session: %v\n%s", err, out)
	}
	if out, err := run("admin", "users"); err != nil || strings.Contains(out, "Streamy") {
		t.Fatalf("users lists a Discord account: %v\n%s", err, out)
	}
	if out, err := run("admin", "discord", "end", other.ID); err == nil || !strings.Contains(out, "not a Discord session") {
		t.Fatalf("end on a normal session: %v %s", err, out)
	}
	if out, err := run("admin", "discord", "end", ss.ID); err != nil || !strings.Contains(out, "deleted") {
		t.Fatalf("end: %v %s", err, out)
	}
	if out, err := run("admin", "discord", "revoke", dt.Prefix); err != nil || !strings.Contains(out, "revoked") {
		t.Fatalf("revoke: %v %s", err, out)
	}
	out, _ = run("admin", "discord", "tokens")
	if !strings.Contains(out, "revoked") {
		t.Fatalf("tokens after revoke:\n%s", out)
	}
	st, _ = store.Open(data)
	defer st.Close()
	if _, err := st.GetSession(ctx, ss.ID); err == nil {
		t.Fatal("the Discord session is still in the database")
	}
	if st.Bound(ctx, "inst-1", ss.ID) {
		t.Fatal("the binding outlived the session")
	}
	if _, err := st.AuthenticateDiscord(ctx, tok); err == nil {
		t.Fatal("the revoked token still authenticates")
	}

	// ban / unban: the user's sessions go, and the ban is kept.
	ss2, err := st.CreateDiscordSession(ctx, a.ID, "again", "iphash", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if out, err := run("admin", "discord", "ban", "700000000000000001"); err != nil || !strings.Contains(out, "banned") || !strings.Contains(out, "1 session(s) deleted") {
		t.Fatalf("ban: %v %s", err, out)
	}
	if out, err := run("admin", "discord", "ban", "nope"); err == nil {
		t.Fatalf("ban of a non-id: %s", out)
	}
	st, _ = store.Open(data)
	if _, err := st.GetSession(ctx, ss2.ID); err == nil {
		t.Fatal("the banned user's session is still there")
	}
	if a, err := st.DiscordAccount(ctx, "700000000000000001"); err != nil || !a.Suspended {
		t.Fatalf("not suspended: %v %v", a, err)
	}
	st.Close()
	if out, err := run("admin", "discord", "unban", "700000000000000001"); err != nil || !strings.Contains(out, "may sign in again") {
		t.Fatalf("unban: %v %s", err, out)
	}
	st, _ = store.Open(data)
	if a, err := st.DiscordAccount(ctx, "700000000000000001"); err != nil || a.Suspended {
		t.Fatalf("still suspended: %v %v", a, err)
	}
}
