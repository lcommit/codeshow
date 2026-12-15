package web

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/config"
	"github.com/lcommit/codeshow/internal/store"
)

// Admin identities are numeric GitHub ids: a login that changes hands must not inherit admin.
func TestAdminByGitHubIDNotLogin(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.Auth.Admins = []string{"github-id:100"} })
	impostor := h.browser()
	impostor.githubSignIn("alice", 999) // took over the login "alice"
	if res, _ := impostor.get("/admin"); res.StatusCode != 404 {
		t.Fatalf("impostor with a recycled login reached /admin: %d", res.StatusCode)
	}
	real := h.browser()
	real.githubSignIn("alice-renamed", 100)
	if res, _ := real.get("/admin"); res.StatusCode != 200 {
		t.Fatalf("configured admin id: %d", res.StatusCode)
	}
}

func TestConfigRejectsLoginAdmins(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.toml")
	os.WriteFile(p, []byte("[auth]\nadmins = [\"github:alice\"]\n"), 0o600)
	if _, err := config.Load(p); err == nil || !strings.Contains(err.Error(), "github-id:") {
		t.Fatalf("login-based admin accepted: %v", err)
	}
	os.WriteFile(p, []byte("[auth]\nadmins = [\"github-id:1\", \"email:a@b.test\"]\n"), 0o600)
	if _, err := config.Load(p); err != nil {
		t.Fatal(err)
	}
}

// Rotating an expired key would mint an active key past the per-account limit.
func TestRotateExpiredKeyRefused(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	a, err := h.st.CreateAccount(ctx, store.NewAccount{Name: "u", Email: "u@example.test"})
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(time.Hour)
	_, k, err := h.st.CreateKey(ctx, a.ID, "k", nil, &exp)
	if err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Hour)
	*h.clock = later
	if _, _, err := h.st.RotateKey(ctx, a.ID, k.ID); err == nil {
		t.Fatal("expired key was rotated")
	}
}

// A stranger requesting links for someone's address must not use up that person's allowance.
func TestMagicLinkLimitIsPerClient(t *testing.T) {
	h := newHarness(t, nil)
	attacker := h.browser()
	_, page := attacker.get("/signin")
	csrf := csrfOf(t, page)
	for i := 0; i < 6; i++ {
		attacker.post("/auth/email", url.Values{"csrf": {csrf}, "email": {"victim@example.test"}}, "X-Forwarded-For", "203.0.113.9")
	}
	waitFor(t, "attacker mails", func() bool { return len(h.mails()) == 5 })
	victim := h.browser()
	_, page = victim.get("/signin")
	victim.post("/auth/email", url.Values{"csrf": {csrfOf(t, page)}, "email": {"victim@example.test"}}, "X-Forwarded-For", "198.51.100.7")
	waitFor(t, "victim's own link", func() bool { return len(h.mails()) == 6 })
}

func TestOriginNullRefused(t *testing.T) {
	h := newHarness(t, nil)
	b := h.browser()
	_, page := b.get("/signin")
	res, _ := b.post("/auth/email", url.Values{"csrf": {csrfOf(t, page)}, "email": {"x@example.test"}}, "Origin", "null")
	if res.StatusCode != 403 {
		t.Fatalf("Origin: null accepted: %d", res.StatusCode)
	}
	// A real browser posting from a no-referrer page sends null plus Sec-Fetch-Site: same-origin.
	_, page = b.get("/signin")
	res, _ = b.post("/auth/email", url.Values{"csrf": {csrfOf(t, page)}, "email": {"x@example.test"}}, "Origin", "null", "Sec-Fetch-Site", "same-origin")
	if res.StatusCode != 303 {
		t.Fatalf("same-origin post with Origin: null refused: %d", res.StatusCode)
	}
}

// Over https the OAuth binding cookie is __Host- (Path=/), even under a sub-path.
func TestOAuthCookieIsHostPrefixed(t *testing.T) {
	h := newHarness(t, func(c *config.Config) { c.PublicURL = "https://codeshow.example.test/codeshow/" })
	b := h.browser()
	res, _ := b.get("/auth/github")
	found := false
	for _, ck := range res.Cookies() {
		if strings.HasSuffix(ck.Name, "-oauth") {
			found = true
			if ck.Name != "__Host-codeshow-oauth" || ck.Path != "/" || !ck.Secure || ck.Domain != "" {
				t.Errorf("oauth cookie %s path=%q secure=%v domain=%q", ck.Name, ck.Path, ck.Secure, ck.Domain)
			}
		}
	}
	if !found {
		t.Fatal("no oauth cookie")
	}
}

// Without STARTTLS, sign-in links go only to a relay on this machine.
func TestPlaintextSMTPOnlyToLoopback(t *testing.T) {
	for h, want := range map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true, "smtp.example.test": false, "10.0.0.5": false} {
		if isLoopbackHost(h) != want {
			t.Errorf("isLoopbackHost(%q) != %v", h, want)
		}
	}
}
