package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/store"
)

// TestAdminThrowawayCLI: `codeshow admin throwaway list|end`, takedown of a throwaway session
// deletes it, and anonymous accounts never show up as users.
func TestAdminThrowawayCLI(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	st, err := store.Open(data)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st.EnsureAdmin(ctx)
	anon, _, err := st.CreateAnonSession(ctx, "anon title", "iphash")
	if err != nil {
		t.Fatal(err)
	}
	keyed, _ := st.CreateSessionOpts(ctx, 1, "keyed title", true)
	other, _ := st.CreateSessionOpts(ctx, 1, "normal title", false)
	third, _, _ := st.CreateAnonSession(ctx, "third", "iphash2")
	st.Close()

	run := func(args ...string) (string, error) {
		out, err := command(t, "", append(args, "--data", data)...).CombinedOutput()
		return string(out), err
	}
	out, err := run("admin", "throwaway", "list")
	if err != nil || !strings.Contains(out, anon.ID) || !strings.Contains(out, keyed.ID) || strings.Contains(out, other.ID) ||
		!strings.Contains(out, "anonymous") || !strings.Contains(out, "keyed") || !strings.Contains(out, "3 live") {
		t.Fatalf("list: %v\n%s", err, out)
	}
	if out, err := run("admin", "throwaway", "end", other.ID); err == nil || !strings.Contains(out, "not a throwaway session") {
		t.Fatalf("end on a normal session: %v %s", err, out)
	}
	if out, err := run("admin", "throwaway", "end", "https://x.test/#live="+anon.ID); err != nil || !strings.Contains(out, "deleted") {
		t.Fatalf("end: %v %s", err, out)
	}
	if out, err := run("admin", "takedown", keyed.ID, "--reason", "spam"); err != nil || !strings.Contains(out, "deleted") {
		t.Fatalf("takedown: %v %s", err, out)
	}
	if out, err := run("admin", "users"); err != nil || strings.Contains(out, "anonymous") {
		t.Fatalf("users lists anonymous accounts: %v\n%s", err, out)
	}
	out, _ = run("admin", "throwaway", "list")
	if strings.Contains(out, anon.ID) || strings.Contains(out, keyed.ID) || !strings.Contains(out, third.ID) {
		t.Fatalf("list after end:\n%s", out)
	}
	st, _ = store.Open(data)
	defer st.Close()
	for _, id := range []string{anon.ID, keyed.ID} {
		if _, err := st.GetSession(ctx, id); err == nil {
			t.Fatalf("%s still in the database", id)
		}
	}
	if _, err := st.GetSession(ctx, other.ID); err != nil {
		t.Fatal("the normal session was touched")
	}
}
