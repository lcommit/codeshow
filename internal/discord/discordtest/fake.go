// Package discordtest is a fake Discord for tests: the OAuth2 authorize page (auto-approves as a
// chosen user), the token endpoint (client secret, redirect_uri and PKCE checked like Discord),
// /users/@me, and the activity-instances endpoint (bot token). Go tests use it directly; the
// end-to-end tests run it with `go run ./test/fakediscord`, and drive it through /_fake/*.
package discordtest

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

// User is a Discord user of the fake.
type User struct {
	ID       string `json:"id"`
	Username string `json:"username"`
	Global   string `json:"global_name,omitempty"`
}

type grant struct {
	user        string
	redirectURI string // "" for an Activity's authorize
	challenge   string
	scope       string
}

// Fake is the fake Discord. All fields are guarded by mu.
type Fake struct {
	AppID, ClientSecret, BotToken string

	mu        sync.Mutex
	users     map[string]User
	codes     map[string]grant
	access    map[string]string          // access token → user id
	instances map[string]map[string]bool // instance → user ids
	signInAs  string                     // the user the authorize page approves as
	deny      bool                       // the authorize page denies

	// Calls counts requests per endpoint ("token", "me", "instance", "authorize").
	Calls sync.Map
	// Scope overrides the scope the token endpoint reports ("" = the granted one).
	Scope atomic.Value
}

// New makes a fake with an application id, client secret and bot token.
func New(app, secret, bot string) *Fake {
	return &Fake{AppID: app, ClientSecret: secret, BotToken: bot, users: map[string]User{}, codes: map[string]grant{},
		access: map[string]string{}, instances: map[string]map[string]bool{}}
}

func rnd() string {
	b := make([]byte, 18)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (f *Fake) count(k string) {
	v, _ := f.Calls.LoadOrStore(k, new(atomic.Int64))
	v.(*atomic.Int64).Add(1)
}

// CallCount is how often an endpoint was called.
func (f *Fake) CallCount(k string) int64 {
	v, ok := f.Calls.Load(k)
	if !ok {
		return 0
	}
	return v.(*atomic.Int64).Load()
}

// AddUser adds (or replaces) a user.
func (f *Fake) AddUser(u User) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[u.ID] = u
}

// SignInAs makes the authorize page approve as this user (deny: refuse).
func (f *Fake) SignInAs(id string, deny bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.signInAs, f.deny = id, deny
}

// SetInstance sets who is in an Activity instance (no users: the instance ends).
func (f *Fake) SetInstance(instance string, users ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(users) == 0 {
		delete(f.instances, instance)
		return
	}
	m := map[string]bool{}
	for _, u := range users {
		m[u] = true
	}
	f.instances[instance] = m
}

// ActivityCode is what the SDK's authorize command returns inside Discord for this user: a code
// for this application, without a redirect_uri.
func (f *Fake) ActivityCode(user string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := rnd()
	f.codes[c] = grant{user: user, scope: "identify"}
	return c
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/api")
	switch {
	case p == "/oauth2/authorize" && r.Method == http.MethodGet:
		f.authorize(w, r)
	case p == "/oauth2/token" && r.Method == http.MethodPost:
		f.token(w, r)
	case p == "/users/@me" && r.Method == http.MethodGet:
		f.me(w, r)
	case strings.HasPrefix(p, "/applications/") && strings.Contains(p, "/activity-instances/") && r.Method == http.MethodGet:
		f.instance(w, r, p)
	case strings.HasPrefix(r.URL.Path, "/_fake/"):
		f.control(w, r)
	default:
		writeJSON(w, 404, map[string]any{"message": "404: Not Found", "code": 0})
	}
}

// authorize approves at once (as SignInAs) and redirects to redirect_uri with code and state.
func (f *Fake) authorize(w http.ResponseWriter, r *http.Request) {
	f.count("authorize")
	q := r.URL.Query()
	if q.Get("client_id") != f.AppID || q.Get("response_type") != "code" || q.Get("redirect_uri") == "" {
		http.Error(w, "invalid authorize request", 400)
		return
	}
	if q.Get("code_challenge") != "" && q.Get("code_challenge_method") != "S256" {
		http.Error(w, "unsupported challenge method", 400)
		return
	}
	f.mu.Lock()
	user, deny := f.signInAs, f.deny
	f.mu.Unlock()
	back, err := url.Parse(q.Get("redirect_uri"))
	if err != nil {
		http.Error(w, "bad redirect_uri", 400)
		return
	}
	v := url.Values{"state": {q.Get("state")}}
	if deny || user == "" {
		v.Set("error", "access_denied")
	} else {
		c := rnd()
		f.mu.Lock()
		f.codes[c] = grant{user: user, redirectURI: q.Get("redirect_uri"), challenge: q.Get("code_challenge"), scope: q.Get("scope")}
		f.mu.Unlock()
		v.Set("code", c)
	}
	back.RawQuery = v.Encode()
	http.Redirect(w, r, back.String(), http.StatusFound)
}

func (f *Fake) token(w http.ResponseWriter, r *http.Request) {
	f.count("token")
	if err := r.ParseForm(); err != nil || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		writeJSON(w, 400, map[string]any{"error": "invalid_request"})
		return
	}
	if r.PostForm.Get("client_id") != f.AppID || r.PostForm.Get("client_secret") != f.ClientSecret {
		writeJSON(w, 401, map[string]any{"error": "invalid_client"})
		return
	}
	if r.PostForm.Get("grant_type") != "authorization_code" {
		writeJSON(w, 400, map[string]any{"error": "unsupported_grant_type"})
		return
	}
	f.mu.Lock()
	g, ok := f.codes[r.PostForm.Get("code")]
	delete(f.codes, r.PostForm.Get("code")) // one use
	f.mu.Unlock()
	if !ok || g.redirectURI != r.PostForm.Get("redirect_uri") {
		writeJSON(w, 400, map[string]any{"error": "invalid_grant"})
		return
	}
	if g.challenge != "" {
		sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
			writeJSON(w, 400, map[string]any{"error": "invalid_grant", "error_description": "code_verifier"})
			return
		}
	}
	tok := rnd()
	f.mu.Lock()
	f.access[tok] = g.user
	f.mu.Unlock()
	scope := g.scope
	if s, _ := f.Scope.Load().(string); s != "" {
		scope = s
	}
	writeJSON(w, 200, map[string]any{"access_token": tok, "token_type": "Bearer", "expires_in": 604800, "refresh_token": rnd(), "scope": scope})
}

func (f *Fake) me(w http.ResponseWriter, r *http.Request) {
	f.count("me")
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	id, ok := f.access[tok]
	u := f.users[id]
	f.mu.Unlock()
	if !ok || u.ID == "" {
		writeJSON(w, 401, map[string]any{"message": "401: Unauthorized", "code": 0})
		return
	}
	out := map[string]any{"id": u.ID, "username": u.Username, "discriminator": "0", "avatar": nil, "global_name": nil}
	if u.Global != "" {
		out["global_name"] = u.Global
	}
	writeJSON(w, 200, out)
}

func (f *Fake) instance(w http.ResponseWriter, r *http.Request, p string) {
	f.count("instance")
	if r.Header.Get("Authorization") != "Bot "+f.BotToken {
		writeJSON(w, 401, map[string]any{"message": "401: Unauthorized", "code": 0})
		return
	}
	parts := strings.Split(strings.TrimPrefix(p, "/applications/"), "/")
	if len(parts) != 3 || parts[0] != f.AppID {
		writeJSON(w, 403, map[string]any{"message": "Missing Access", "code": 50001})
		return
	}
	inst := parts[2]
	f.mu.Lock()
	m, ok := f.instances[inst]
	users := []string{}
	for u := range m {
		users = append(users, u)
	}
	f.mu.Unlock()
	if !ok {
		writeJSON(w, 404, map[string]any{"message": "Unknown Activity Instance", "code": 10000})
		return
	}
	writeJSON(w, 200, map[string]any{"application_id": f.AppID, "instance_id": inst, "launch_id": "1", "location": map[string]any{"id": "gc-1", "kind": "gc"}, "users": users})
}

// control is the e2e tests' handle: /_fake/user, /_fake/signin-as, /_fake/instance, /_fake/code.
func (f *Fake) control(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID, Username, Global string
		User                 string
		Deny                 bool
		Instance             string
		Users                []string
	}
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&in) != nil {
		http.Error(w, "POST JSON", 400)
		return
	}
	switch r.URL.Path {
	case "/_fake/user":
		f.AddUser(User{ID: in.ID, Username: in.Username, Global: in.Global})
		writeJSON(w, 200, map[string]any{"ok": true})
	case "/_fake/signin-as":
		f.SignInAs(in.User, in.Deny)
		writeJSON(w, 200, map[string]any{"ok": true})
	case "/_fake/instance":
		f.SetInstance(in.Instance, in.Users...)
		writeJSON(w, 200, map[string]any{"ok": true})
	case "/_fake/code":
		writeJSON(w, 200, map[string]any{"code": f.ActivityCode(in.User)})
	default:
		http.NotFound(w, r)
	}
}
