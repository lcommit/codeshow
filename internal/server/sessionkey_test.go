package server

import (
	"context"
	"strings"
	"testing"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/store"
)

// TestSessionListNamesKey (D215): GET /api/v1/sessions names the key that created each session
// (name and prefix, never the key), for push and read-private keys of the account. Throwaway
// sessions, anonymous ones and sessions from before the key was recorded name none.
func TestSessionListNamesKey(t *testing.T) {
	te := newTEnv(t, throwawayDefaults(), config.Limits{})
	ctx := context.Background()
	keyA, kA, err := te.st.CreateKey(ctx, 1, "owner-laptop", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	keyB, kB, _ := te.st.CreateKey(ctx, 1, "streamer", nil, nil)
	reader, _, _ := te.st.CreateKey(ctx, 1, "parkd", []string{store.ScopeReadPrivate}, nil)

	_, out := te.do("POST", "/api/v1/sessions", keyA, map[string]any{"title": "a"})
	sidA := out["id"].(string)
	_, out = te.do("POST", "/api/v1/sessions", keyB, map[string]any{"title": "b"})
	sidB := out["id"].(string)
	_, out = te.do("POST", "/api/v1/sessions", keyA, map[string]any{"title": "t", "throwaway": true})
	sidT := out["id"].(string)
	// A session from before this change (no key recorded).
	old, err := te.st.CreateSession(ctx, 1, "old")
	if err != nil {
		t.Fatal(err)
	}
	// An anonymous throwaway session.
	code, out := te.do("POST", "/api/v1/throwaway", "", map[string]any{"title": "anon"})
	if code != 201 {
		t.Fatalf("anonymous: %d %v", code, out)
	}
	sidAnon := out["id"].(string)

	for _, k := range []string{reader, keyA} {
		code, out = te.do("GET", "/api/v1/sessions", k, nil)
		if code != 200 {
			t.Fatalf("list: %d %v", code, out)
		}
		raw := out["_raw"].(string)
		for _, secret := range []string{keyA, keyB, reader} {
			if strings.Contains(raw, secret) {
				t.Fatal("the list contains a key")
			}
		}
		got := map[string]map[string]any{}
		for _, s := range out["sessions"].([]any) {
			m := s.(map[string]any)
			got[m["id"].(string)] = m
		}
		check := func(id, name, prefix string) {
			t.Helper()
			m := got[id]
			if m == nil {
				t.Fatalf("session %s missing from %s", id, raw)
			}
			if name == "" {
				if _, ok := m["key_name"]; ok {
					t.Fatalf("session %s names a key: %v", id, m)
				}
				if _, ok := m["key_prefix"]; ok {
					t.Fatalf("session %s has a key prefix: %v", id, m)
				}
				return
			}
			if m["key_name"] != name || m["key_prefix"] != prefix {
				t.Fatalf("session %s: key_name=%v key_prefix=%v, want %s %s", id, m["key_name"], m["key_prefix"], name, prefix)
			}
		}
		check(sidA, "owner-laptop", kA.Prefix)
		check(sidB, "streamer", kB.Prefix)
		check(sidT, "", "")
		check(old.ID, "", "")
		if _, ok := got[sidAnon]; ok {
			t.Fatal("an anonymous session is listed for the owner's account")
		}
	}
	// The anonymous session names no key in its own account either.
	anon, err := te.st.GetSession(ctx, sidAnon)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := te.st.SessionKeys(ctx, anon.AccountID)
	if err != nil || len(keys) != 0 {
		t.Fatalf("anonymous session keys: %v %v", keys, err)
	}
}
