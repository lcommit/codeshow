package store

// Hosted (multi-tenant) state: accounts with identities, browser sessions, one-time sign-in
// tokens, OAuth states, quotas, abuse reports, takedowns and blob garbage collection.
// Single-user mode uses the same tables with exactly one account.

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/lcommit/codeshow/internal/snapshot"
)

// SchemaVersion is the current database schema version (meta "schema").
const SchemaVersion = 7

// migrate brings an existing database up to SchemaVersion. Phase-2 databases (version 1, no
// meta row) get identities, per-account blob ownership, browser sessions and moderation tables;
// all existing blobs belong to the single-user account (id 1).
func (s *Store) migrate(ctx context.Context) error {
	v := 1
	if mv, err := s.Meta(ctx, "schema"); err == nil {
		v, _ = strconv.Atoi(mv)
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	if v >= SchemaVersion {
		return nil
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if v < 2 {
		stmts := []string{
			`ALTER TABLE accounts ADD COLUMN email TEXT`,
			`ALTER TABLE accounts ADD COLUMN github_id INTEGER`,
			`ALTER TABLE accounts ADD COLUMN github_login TEXT`,
			`ALTER TABLE accounts ADD COLUMN quota TEXT NOT NULL DEFAULT '{}'`,
			`CREATE UNIQUE INDEX accounts_email ON accounts(email) WHERE email IS NOT NULL`,
			`CREATE UNIQUE INDEX accounts_github ON accounts(github_id) WHERE github_id IS NOT NULL`,
			`ALTER TABLE sessions ADD COLUMN taken_down TEXT`,
			`CREATE TABLE account_blobs (
				account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				sha        TEXT NOT NULL,
				size       INTEGER NOT NULL,
				created    INTEGER NOT NULL,
				PRIMARY KEY(account_id, sha))`,
			`CREATE INDEX account_blobs_sha ON account_blobs(sha)`,
			`CREATE TABLE manifest_blobs (
				manifest TEXT NOT NULL REFERENCES manifests(hash) ON DELETE CASCADE,
				sha      TEXT NOT NULL,
				PRIMARY KEY(manifest, sha))`,
			`CREATE INDEX manifest_blobs_sha ON manifest_blobs(sha)`,
			`CREATE TABLE web_sessions (
				hash       TEXT PRIMARY KEY,
				account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				csrf       TEXT NOT NULL,
				created    INTEGER NOT NULL,
				expires    INTEGER NOT NULL)`,
			`CREATE TABLE login_tokens (
				hash       TEXT PRIMARY KEY,
				email      TEXT NOT NULL,
				account_id INTEGER REFERENCES accounts(id) ON DELETE CASCADE,
				created    INTEGER NOT NULL,
				expires    INTEGER NOT NULL,
				used       INTEGER)`,
			`CREATE TABLE oauth_states (
				hash    TEXT PRIMARY KEY,
				expires INTEGER NOT NULL)`,
			`CREATE TABLE reports (
				id       INTEGER PRIMARY KEY,
				target   TEXT NOT NULL,
				reason   TEXT NOT NULL,
				details  TEXT NOT NULL,
				contact  TEXT NOT NULL,
				created  INTEGER NOT NULL,
				resolved INTEGER)`,
		}
		for _, q := range stmts {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("%s: %w", strings.Fields(q)[0]+" "+strings.Fields(q)[2], err)
			}
		}
		// Backfill: every stored blob belongs to account 1 (phase 2 was single-user), and every
		// manifest's blob list is indexed.
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO account_blobs(account_id,sha,size,created)
			SELECT 1, hash, size, created FROM blobs WHERE EXISTS (SELECT 1 FROM accounts WHERE id=1)`); err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT hash, bytes FROM manifests`)
		if err != nil {
			return err
		}
		type mrow struct {
			hash string
			b    []byte
		}
		var ms []mrow
		for rows.Next() {
			var r mrow
			if err := rows.Scan(&r.hash, &r.b); err != nil {
				rows.Close()
				return err
			}
			ms = append(ms, r)
		}
		rows.Close()
		for _, r := range ms {
			m, err := snapshot.Decode(r.b, r.hash)
			if err != nil {
				return fmt.Errorf("manifest %s: %w", r.hash[:12], err)
			}
			if err := insertManifestBlobs(ctx, tx, r.hash, m); err != nil {
				return err
			}
		}
	}
	if v < 3 {
		// Loopback ("sign in with your browser") grants for `codeshow setup`/`codeshow login`.
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS cli_grants (
				hash       TEXT PRIMARY KEY,
				account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				challenge  TEXT NOT NULL,
				name       TEXT NOT NULL,
				expires    INTEGER NOT NULL)`); err != nil {
			return fmt.Errorf("cli_grants: %w", err)
		}
	}
	if v < 4 {
		// Throwaway sessions (deleted when they end, never frozen) and anonymous ones: a
		// session-scoped push token (stored hashed) and hashed client addresses for the
		// per-address limits, kept for an hour.
		for _, q := range []string{
			`ALTER TABLE sessions ADD COLUMN throwaway INTEGER NOT NULL DEFAULT 0`,
			`CREATE TABLE IF NOT EXISTS anon_tokens (
				hash       TEXT PRIMARY KEY,
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				created    INTEGER NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS anon_tokens_session ON anon_tokens(session_id)`,
			`CREATE TABLE IF NOT EXISTS anon_creations (
				ip_hash    TEXT NOT NULL,
				session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
				created    INTEGER NOT NULL)`,
			`CREATE INDEX IF NOT EXISTS anon_creations_ip ON anon_creations(ip_hash, created)`,
			`CREATE INDEX IF NOT EXISTS sessions_throwaway ON sessions(throwaway) WHERE throwaway=1`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("schema 4: %w", err)
			}
		}
	}
	if v < 5 {
		// Every blob a throwaway session showed (its pruned manifests included), so deleting
		// a keyed one drops the owner's copies of superseded versions at once (D92).
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS throwaway_blobs (
				session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				sha        TEXT NOT NULL,
				PRIMARY KEY(session_id, sha))`); err != nil {
			return fmt.Errorf("schema 5: %w", err)
		}
	}
	if v < 6 {
		// Discord mode (D122–): Discord-linked accounts and push tokens, the CLI sign-in's
		// one-time codes and Discord OAuth flows, Activity tokens, instance bindings, per-user /
		// per-address creation records, and a per-session expiry (Discord sessions live at most
		// session_ttl, not the throwaway max_duration).
		for _, q := range []string{
			`ALTER TABLE accounts ADD COLUMN discord_id TEXT`,
			`CREATE UNIQUE INDEX IF NOT EXISTS accounts_discord ON accounts(discord_id) WHERE discord_id IS NOT NULL`,
			`ALTER TABLE sessions ADD COLUMN discord INTEGER NOT NULL DEFAULT 0`,
			`ALTER TABLE sessions ADD COLUMN expires INTEGER`,
			`CREATE TABLE IF NOT EXISTS discord_tokens (
				id         INTEGER PRIMARY KEY,
				account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				hash       TEXT NOT NULL UNIQUE,
				prefix     TEXT NOT NULL,
				name       TEXT NOT NULL,
				created    INTEGER NOT NULL,
				expires    INTEGER NOT NULL,
				last_used  INTEGER,
				revoked    INTEGER)`,
			`CREATE TABLE IF NOT EXISTS discord_grants (
				hash       TEXT PRIMARY KEY,
				account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				challenge  TEXT NOT NULL,
				name       TEXT NOT NULL,
				expires    INTEGER NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS discord_flows (
				hash     TEXT PRIMARY KEY,
				browser  TEXT NOT NULL,
				request  TEXT NOT NULL,
				verifier TEXT NOT NULL,
				expires  INTEGER NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS activity_tokens (
				hash        TEXT PRIMARY KEY,
				discord_id  TEXT NOT NULL,
				name        TEXT NOT NULL,
				instance_id TEXT NOT NULL,
				expires     INTEGER NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS discord_bindings (
				instance_id TEXT NOT NULL,
				session_id  TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
				created     INTEGER NOT NULL,
				PRIMARY KEY(instance_id, session_id))`,
			`CREATE INDEX IF NOT EXISTS discord_bindings_session ON discord_bindings(session_id)`,
			`CREATE TABLE IF NOT EXISTS discord_creations (
				account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
				ip_hash    TEXT NOT NULL,
				created    INTEGER NOT NULL)`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return fmt.Errorf("schema 6: %w", err)
			}
		}
	}
	if v < 7 {
		// The key that created each session (D215): GET /api/v1/sessions names it, so a status
		// page reading the list can publish only the sessions of the keys it trusts. Old
		// sessions have none.
		if _, err := tx.ExecContext(ctx, `ALTER TABLE sessions ADD COLUMN key_id INTEGER`); err != nil {
			return fmt.Errorf("schema 7: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES('schema',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, strconv.Itoa(SchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func insertManifestBlobs(ctx context.Context, tx *sql.Tx, hash string, m *snapshot.Manifest) error {
	for _, f := range m.Files {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO manifest_blobs(manifest,sha) VALUES(?,?)`, hash, f.SHA256); err != nil {
			return err
		}
	}
	return nil
}

// ---- accounts ----------------------------------------------------------------------------------

// Quota holds per-account overrides of the server limits (0 = use the server default).
type Quota struct {
	Storage      int64 `json:"storage,omitempty"`       // bytes of uploaded blobs
	LiveSessions int   `json:"live_sessions,omitempty"` // concurrent live sessions
	MaxFiles     int   `json:"max_files,omitempty"`     // files per project
	MaxBytes     int64 `json:"max_bytes,omitempty"`     // bytes per project
}

// AccountInfo is an account with identities and usage (for dashboards and the admin CLI).
type AccountInfo struct {
	Account
	Email        string
	GitHubID     int64
	GitHubLogin  string
	Created      time.Time
	Quota        Quota
	Keys         int   // active keys
	Sessions     int   // all sessions
	LiveSessions int   // not ended
	Storage      int64 // bytes of blobs this account uploaded
}

const acctCols = `id,name,role,suspended,COALESCE(email,''),COALESCE(github_id,0),COALESCE(github_login,''),created,quota`

func scanAccount(sc interface{ Scan(...any) error }) (*AccountInfo, error) {
	var a AccountInfo
	var susp int
	var created int64
	var quota string
	if err := sc.Scan(&a.ID, &a.Name, &a.Role, &susp, &a.Email, &a.GitHubID, &a.GitHubLogin, &created, &quota); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	a.Suspended = susp != 0
	a.Created = time.Unix(created, 0)
	_ = json.Unmarshal([]byte(quota), &a.Quota)
	return &a, nil
}

// NewAccount describes an account to create.
type NewAccount struct {
	Name        string
	Email       string
	GitHubID    int64
	GitHubLogin string
	Role        string // "user" (default) or "admin"
}

// ErrExists is returned when an identity (email, GitHub id) already has an account.
var ErrExists = errors.New("an account with this identity already exists")

// CreateAccount adds an account.
func (s *Store) CreateAccount(ctx context.Context, n NewAccount) (*AccountInfo, error) {
	if n.Role == "" {
		n.Role = "user"
	}
	if n.Role != "user" && n.Role != "admin" {
		return nil, fmt.Errorf("invalid role %q", n.Role)
	}
	name := strings.TrimSpace(n.Name)
	if name == "" {
		name = "user"
	}
	var email, ghID, ghLogin any
	if n.Email != "" {
		email = NormalizeEmail(n.Email)
	}
	if n.GitHubID != 0 {
		ghID, ghLogin = n.GitHubID, n.GitHubLogin
	}
	res, err := s.DB.ExecContext(ctx, `INSERT INTO accounts(name,role,created,email,github_id,github_login) VALUES(?,?,?,?,?,?)`,
		name, n.Role, s.unix(), email, ghID, ghLogin)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrExists
		}
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.GetAccount(ctx, id)
}

// NormalizeEmail lower-cases and trims an address (identity comparison only).
func NormalizeEmail(e string) string { return strings.ToLower(strings.TrimSpace(e)) }

// GetAccount loads an account with its usage.
func (s *Store) GetAccount(ctx context.Context, id int64) (*AccountInfo, error) {
	a, err := scanAccount(s.DB.QueryRowContext(ctx, `SELECT `+acctCols+` FROM accounts WHERE id=?`, id))
	if err != nil {
		return nil, err
	}
	return a, s.fillUsage(ctx, a)
}

func (s *Store) fillUsage(ctx context.Context, a *AccountInfo) error {
	return s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM keys WHERE account_id=?1 AND revoked IS NULL AND (expires IS NULL OR expires > ?2)),
		(SELECT count(*) FROM sessions WHERE account_id=?1),
		(SELECT count(*) FROM sessions WHERE account_id=?1 AND ended IS NULL),
		(SELECT COALESCE(sum(size),0) FROM account_blobs WHERE account_id=?1)`, a.ID, s.unix()).
		Scan(&a.Keys, &a.Sessions, &a.LiveSessions, &a.Storage)
}

// AccountByEmail finds the account with this email identity.
func (s *Store) AccountByEmail(ctx context.Context, email string) (*AccountInfo, error) {
	a, err := scanAccount(s.DB.QueryRowContext(ctx, `SELECT `+acctCols+` FROM accounts WHERE email=?`, NormalizeEmail(email)))
	if err != nil {
		return nil, err
	}
	return a, s.fillUsage(ctx, a)
}

// AccountByGitHub finds the account linked to a GitHub user id.
func (s *Store) AccountByGitHub(ctx context.Context, githubID int64) (*AccountInfo, error) {
	a, err := scanAccount(s.DB.QueryRowContext(ctx, `SELECT `+acctCols+` FROM accounts WHERE github_id=?`, githubID))
	if err != nil {
		return nil, err
	}
	return a, s.fillUsage(ctx, a)
}

// UpdateGitHubLogin records a changed GitHub login name (ids are stable, logins are not).
func (s *Store) UpdateGitHubLogin(ctx context.Context, id int64, login string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE accounts SET github_login=? WHERE id=?`, login, id)
	return err
}

// FindAccount resolves an admin's reference: a numeric id, an email, a GitHub login
// ("github:login" or plain), or a name. Ambiguous references are an error.
func (s *Store) FindAccount(ctx context.Context, ref string) (*AccountInfo, error) {
	ref = strings.TrimSpace(ref)
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
		a, err := s.GetAccount(ctx, id)
		if err == nil && a.Role == RoleAnon {
			return nil, fmt.Errorf("account %d is an anonymous throwaway session (codeshow admin throwaway): %w", id, ErrNotFound)
		}
		if err == nil && a.Role == RoleDiscord {
			return nil, fmt.Errorf("account %d is a Discord sign-in (codeshow admin discord): %w", id, ErrNotFound)
		}
		return a, err
	}
	if strings.Contains(ref, "@") {
		return s.AccountByEmail(ctx, ref)
	}
	login := strings.TrimPrefix(ref, "github:")
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM accounts WHERE role NOT IN ('anon','discord') AND (lower(github_login)=lower(?1) OR name=?2)`, login, ref)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	switch len(ids) {
	case 0:
		return nil, fmt.Errorf("no account %q: %w", ref, ErrNotFound)
	case 1:
		return s.GetAccount(ctx, ids[0])
	}
	return nil, fmt.Errorf("%q matches %d accounts; use the numeric id", ref, len(ids))
}

// ListAccounts lists every account with usage, oldest first (not anonymous throwaway sessions
// nor Discord sign-ins: they have their own admin commands, and a Discord name is chosen by a
// stranger).
func (s *Store) ListAccounts(ctx context.Context) ([]*AccountInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+acctCols+` FROM accounts WHERE role NOT IN ('anon','discord') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	var out []*AccountInfo
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, a)
	}
	rows.Close()
	for _, a := range out {
		if err := s.fillUsage(ctx, a); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// CountAccountsSince counts accounts created after t (signup rate limiting).
func (s *Store) CountAccountsSince(ctx context.Context, t time.Time) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM accounts WHERE created >= ? AND role NOT IN ('anon','discord')`, t.Unix()).Scan(&n)
	return n, err
}

func (s *Store) updateAccount(ctx context.Context, id int64, q string, args ...any) error {
	res, err := s.DB.ExecContext(ctx, q, append(args, id)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return s.BumpEpoch(ctx)
}

// SetSuspended suspends or reinstates an account. A suspended account's keys stop working at
// once and its browser sessions are signed out; its public links keep working unless taken down.
func (s *Store) SetSuspended(ctx context.Context, id int64, suspended bool) error {
	v := 0
	if suspended {
		v = 1
	}
	if err := s.updateAccount(ctx, id, `UPDATE accounts SET suspended=? WHERE id=?`, v); err != nil {
		return err
	}
	if suspended {
		_, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions WHERE account_id=?`, id)
		return err
	}
	return nil
}

// SetRole makes an account an admin or a normal user.
func (s *Store) SetRole(ctx context.Context, id int64, role string) error {
	if role != "user" && role != "admin" {
		return fmt.Errorf("invalid role %q (user|admin)", role)
	}
	return s.updateAccount(ctx, id, `UPDATE accounts SET role=? WHERE id=?`, role)
}

// SetQuota stores per-account limit overrides.
func (s *Store) SetQuota(ctx context.Context, id int64, q Quota) error {
	b, _ := json.Marshal(q)
	return s.updateAccount(ctx, id, `UPDATE accounts SET quota=? WHERE id=?`, string(b))
}

// DeleteAccount removes an account and everything it owns (keys, sessions, snapshots, browser
// sessions, blob ownership). Blob files nobody else owns are removed by the next GC.
func (s *Store) DeleteAccount(ctx context.Context, id int64) error {
	res, err := s.DB.ExecContext(ctx, `DELETE FROM accounts WHERE id=?`, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return s.BumpEpoch(ctx)
}

// ---- keys (hosted extras) -------------------------------------------------------------------------

// GetKey loads one key of an account (accountID 0 = any).
func (s *Store) GetKey(ctx context.Context, accountID, id int64) (*Key, error) {
	q := `SELECT ` + keyCols + ` FROM keys WHERE id=?`
	args := []any{id}
	if accountID != 0 {
		q += ` AND account_id=?`
		args = append(args, accountID)
	}
	k, _, err := scanKey(s.DB.QueryRowContext(ctx, q, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return k, err
}

// RotateKey replaces a key: a new token with the same name, scopes and lifetime is minted and
// the old key is revoked in the same transaction. Returns the new token (shown once).
func (s *Store) RotateKey(ctx context.Context, accountID, id int64) (string, *Key, error) {
	old, err := s.GetKey(ctx, accountID, id)
	if err != nil {
		return "", nil, err
	}
	if old.Revoked != nil {
		return "", nil, fmt.Errorf("key %s… is already revoked", old.Prefix)
	}
	// An expired key is not counted against the key limit; rotating it would mint an extra one.
	if old.Expires != nil && !s.now().Before(*old.Expires) {
		return "", nil, fmt.Errorf("key %s… has expired; create a new key instead", old.Prefix)
	}
	var exp *time.Time
	if old.Expires != nil {
		life := old.Expires.Sub(old.Created)
		t := s.now().Add(life)
		exp = &t
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE keys SET revoked=? WHERE id=? AND revoked IS NULL`, s.unix(), old.ID)
	if err != nil {
		return "", nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 { // a concurrent rotation got there first
		return "", nil, fmt.Errorf("key %s… is already revoked", old.Prefix)
	}
	token, k, err := s.createKeyTx(ctx, tx, old.AccountID, old.Name, old.Scopes, exp)
	if err != nil {
		return "", nil, err
	}
	return token, k, tx.Commit()
}

// ---- browser sessions ---------------------------------------------------------------------------

// WebSession is a signed-in browser.
type WebSession struct {
	AccountID int64
	CSRF      string
	Expires   time.Time
}

// CreateWebSession signs an account in. The returned token goes into an HttpOnly cookie; only
// its sha256 is stored. Each session has its own CSRF token for forms.
func (s *Store) CreateWebSession(ctx context.Context, accountID int64, ttl time.Duration) (string, *WebSession, error) {
	token := RandomID(32)
	ws := &WebSession{AccountID: accountID, CSRF: RandomID(20), Expires: s.now().Add(ttl)}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO web_sessions(hash,account_id,csrf,created,expires) VALUES(?,?,?,?,?)`,
		HashKey(token), accountID, ws.CSRF, s.unix(), ws.Expires.Unix())
	return token, ws, err
}

// WebSessionFor returns the live browser session for a cookie token (ErrNotFound otherwise).
func (s *Store) WebSessionFor(ctx context.Context, token string) (*WebSession, error) {
	if token == "" || len(token) > 200 {
		return nil, ErrNotFound
	}
	var ws WebSession
	var exp int64
	var susp int
	err := s.DB.QueryRowContext(ctx, `SELECT w.account_id, w.csrf, w.expires, a.suspended FROM web_sessions w
		JOIN accounts a ON a.id=w.account_id WHERE w.hash=?`, HashKey(token)).Scan(&ws.AccountID, &ws.CSRF, &exp, &susp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	ws.Expires = time.Unix(exp, 0)
	if !s.now().Before(ws.Expires) || susp != 0 {
		return nil, ErrNotFound
	}
	return &ws, nil
}

// DeleteWebSession signs a browser out.
func (s *Store) DeleteWebSession(ctx context.Context, token string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM web_sessions WHERE hash=?`, HashKey(token))
	return err
}

// ---- one-time sign-in tokens (email magic links, admin login links) --------------------------------

// CreateLoginToken mints a single-use sign-in token for an email address (and optionally a
// specific account, for admin-issued links). Only its sha256 is stored.
func (s *Store) CreateLoginToken(ctx context.Context, email string, accountID int64, ttl time.Duration) (string, error) {
	token := RandomID(32)
	var acct any
	if accountID != 0 {
		acct = accountID
	}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO login_tokens(hash,email,account_id,created,expires) VALUES(?,?,?,?,?)`,
		HashKey(token), NormalizeEmail(email), acct, s.unix(), s.now().Add(ttl).Unix())
	return token, err
}

// LoginToken is a validated, not yet used sign-in token.
type LoginToken struct {
	Email     string
	AccountID int64
}

// PeekLoginToken checks a token without using it (for the confirmation page).
func (s *Store) PeekLoginToken(ctx context.Context, token string) (*LoginToken, error) {
	var lt LoginToken
	var acct sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT email, account_id FROM login_tokens WHERE hash=? AND used IS NULL AND expires > ?`,
		HashKey(token), s.unix()).Scan(&lt.Email, &acct)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	lt.AccountID = acct.Int64
	return &lt, err
}

// ConsumeLoginToken uses a token exactly once: of two concurrent attempts only one succeeds.
func (s *Store) ConsumeLoginToken(ctx context.Context, token string) (*LoginToken, error) {
	lt, err := s.PeekLoginToken(ctx, token)
	if err != nil {
		return nil, err
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE login_tokens SET used=? WHERE hash=? AND used IS NULL AND expires > ?`,
		s.unix(), HashKey(token), s.unix())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, ErrNotFound
	}
	return lt, nil
}

// CountLoginTokensSince counts tokens issued to an address since t (per-address rate limit).
func (s *Store) CountLoginTokensSince(ctx context.Context, email string, t time.Time) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM login_tokens WHERE email=? AND created >= ?`, NormalizeEmail(email), t.Unix()).Scan(&n)
	return n, err
}

// ---- OAuth states ----------------------------------------------------------------------------------

// CreateOAuthState returns a random state for one OAuth round trip (valid for ttl, single use).
func (s *Store) CreateOAuthState(ctx context.Context, ttl time.Duration) (string, error) {
	st := RandomID(24)
	_, err := s.DB.ExecContext(ctx, `INSERT INTO oauth_states(hash,expires) VALUES(?,?)`, HashKey(st), s.now().Add(ttl).Unix())
	return st, err
}

// ConsumeOAuthState reports whether state was issued, is unexpired and unused; it can be used once.
func (s *Store) ConsumeOAuthState(ctx context.Context, state string) bool {
	if state == "" || len(state) > 200 {
		return false
	}
	res, err := s.DB.ExecContext(ctx, `DELETE FROM oauth_states WHERE hash=? AND expires > ?`, HashKey(state), s.unix())
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

// ---- sessions (hosted extras) ------------------------------------------------------------------------

// CountLiveSessions counts an account's sessions that have not ended.
func (s *Store) CountLiveSessions(ctx context.Context, accountID int64) (int, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM sessions WHERE account_id=? AND ended IS NULL`, accountID).Scan(&n)
	return n, err
}

// AccountStorage is the bytes of blobs the account has uploaded.
func (s *Store) AccountStorage(ctx context.Context, accountID int64) (int64, error) {
	var n int64
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(size),0) FROM account_blobs WHERE account_id=?`, accountID).Scan(&n)
	return n, err
}

// DeleteSession removes a session with its live and frozen snapshots (accountID 0 = any
// account, for admins). Blob files are reclaimed by the next GC.
func (s *Store) DeleteSession(ctx context.Context, accountID int64, id string) error {
	if ss, err := s.GetSession(ctx, id); err == nil && ss.Throwaway && (accountID == 0 || ss.AccountID == accountID) {
		return s.DeleteThrowaway(ctx, id)
	}
	q := `DELETE FROM sessions WHERE id=?`
	args := []any{id}
	if accountID != 0 {
		q += ` AND account_id=?`
		args = append(args, accountID)
	}
	res, err := s.DB.ExecContext(ctx, q, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return s.BumpEpoch(ctx)
}

// ResolveTarget turns a session id or a snapshot (manifest) hash into its session.
func (s *Store) ResolveTarget(ctx context.Context, target string) (*Session, error) {
	target = strings.TrimSpace(strings.ToLower(target))
	if i := strings.LastIndex(target, "#"); i >= 0 { // a pasted link: …/#s=<hash> or #live=<id>
		target = target[i+1:]
	}
	target = strings.TrimPrefix(strings.TrimPrefix(target, "s="), "live=")
	if snapshot.IsHash(target) {
		var sid sql.NullString
		err := s.DB.QueryRowContext(ctx, `SELECT session_id FROM manifests WHERE hash=?`, target).Scan(&sid)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && !sid.Valid) {
			return nil, fmt.Errorf("no snapshot %s: %w", target, ErrNotFound)
		}
		if err != nil {
			return nil, err
		}
		target = sid.String
	}
	return s.GetSession(ctx, target)
}

// TakeDown removes a session (and all its snapshots) from public view: it is ended if live,
// every read of it answers 451, and pushes to it are refused. The data is kept for review
// until the owner or an admin deletes it; Restore undoes a takedown.
func (s *Store) TakeDown(ctx context.Context, target, reason string) (*Session, error) {
	ss, err := s.ResolveTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if ss.Throwaway {
		// Nothing of a throwaway session is kept, not even for review: it is deleted now.
		if err := s.DeleteThrowaway(ctx, ss.ID); err != nil {
			return nil, err
		}
		if open, err := s.ListReports(ctx, false); err == nil {
			for _, r := range open {
				if t := reportSessionID(r.Target); t == ss.ID {
					_ = s.ResolveReport(ctx, r.ID)
				}
			}
		}
		ss.Deleted = true
		return ss, nil
	}
	if ss.Ended == nil {
		if _, err := s.EndSession(ctx, ss.ID); err != nil {
			return nil, err
		}
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "removed by the operator"
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE sessions SET taken_down=?, seq=seq+1 WHERE id=?`, reason, ss.ID); err != nil {
		return nil, err
	}
	// Open reports about this session (by any of its links) are handled by the takedown.
	if open, err := s.ListReports(ctx, false); err == nil {
		for _, r := range open {
			if rs, err := s.ResolveTarget(ctx, r.Target); err == nil && rs.ID == ss.ID {
				_ = s.ResolveReport(ctx, r.ID)
			}
		}
	}
	if err := s.BumpEpoch(ctx); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, ss.ID)
}

// Restore lifts a takedown.
func (s *Store) Restore(ctx context.Context, target string) (*Session, error) {
	ss, err := s.ResolveTarget(ctx, target)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE sessions SET taken_down=NULL, seq=seq+1 WHERE id=?`, ss.ID); err != nil {
		return nil, err
	}
	if err := s.BumpEpoch(ctx); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, ss.ID)
}

// ---- abuse reports ------------------------------------------------------------------------------------

// Report is an abuse report from the public form.
type Report struct {
	ID       int64
	Target   string
	Reason   string
	Details  string
	Contact  string
	Created  time.Time
	Resolved *time.Time
}

// AddReport stores an abuse report.
func (s *Store) AddReport(ctx context.Context, r Report) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `INSERT INTO reports(target,reason,details,contact,created) VALUES(?,?,?,?,?)`,
		r.Target, r.Reason, r.Details, r.Contact, s.unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ListReports lists reports, open ones first, newest first.
func (s *Store) ListReports(ctx context.Context, includeResolved bool) ([]Report, error) {
	q := `SELECT id,target,reason,details,contact,created,resolved FROM reports`
	if !includeResolved {
		q += ` WHERE resolved IS NULL`
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY resolved IS NOT NULL, created DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Report
	for rows.Next() {
		var r Report
		var created int64
		var resolved sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Target, &r.Reason, &r.Details, &r.Contact, &created, &resolved); err != nil {
			return nil, err
		}
		r.Created = time.Unix(created, 0)
		if resolved.Valid {
			t := time.Unix(resolved.Int64, 0)
			r.Resolved = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResolveReport marks a report handled.
func (s *Store) ResolveReport(ctx context.Context, id int64) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE reports SET resolved=? WHERE id=? AND resolved IS NULL`, s.unix(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---- change epoch -----------------------------------------------------------------------------------

// BumpEpoch records that moderation/ownership state changed outside the normal request flow
// (admin CLI, deletions). A running server polls Epoch and drops its live-state cache, so a
// takedown or deletion made from the CLI reaches waiting viewers within seconds.
func (s *Store) BumpEpoch(ctx context.Context) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES('epoch','1') ON CONFLICT(k) DO UPDATE SET v=CAST(v AS INTEGER)+1`)
	return err
}

// Epoch returns the current change epoch.
func (s *Store) Epoch(ctx context.Context) string {
	v, _ := s.Meta(ctx, "epoch")
	return v
}

// ---- maintenance ---------------------------------------------------------------------------------------

// GCStats reports what a garbage collection removed.
type GCStats struct {
	Ownerships int   // account→blob rows no manifest of that account uses
	Files      int   // blob files nobody owns
	Bytes      int64 // their size
	Expired    int   // expired browser sessions, sign-in tokens and OAuth states
}

// GC removes blob ownership that no manifest of the owning account references any more (after
// grace, so blobs uploaded just before their manifest are safe), then blob files no account
// owns, then expired browser sessions, sign-in tokens and OAuth states.
func (s *Store) GC(ctx context.Context, grace time.Duration) (GCStats, error) {
	var st GCStats
	res, err := s.DB.ExecContext(ctx, `DELETE FROM account_blobs WHERE created < ? AND NOT EXISTS (
		SELECT 1 FROM manifest_blobs mb JOIN manifests m ON m.hash=mb.manifest
		WHERE mb.sha=account_blobs.sha AND m.account_id=account_blobs.account_id)`, s.now().Add(-grace).Unix())
	if err != nil {
		return st, err
	}
	n, _ := res.RowsAffected()
	st.Ownerships = int(n)

	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	rows, err := s.DB.QueryContext(ctx, `SELECT hash, size FROM blobs WHERE NOT EXISTS (SELECT 1 FROM account_blobs ab WHERE ab.sha=blobs.hash)`)
	if err != nil {
		return st, err
	}
	type orphan struct {
		sha  string
		size int64
	}
	var orphans []orphan
	for rows.Next() {
		var o orphan
		if err := rows.Scan(&o.sha, &o.size); err != nil {
			rows.Close()
			return st, err
		}
		orphans = append(orphans, o)
	}
	rows.Close()
	for _, o := range orphans {
		res, err := s.DB.ExecContext(ctx, `DELETE FROM blobs WHERE hash=? AND NOT EXISTS (SELECT 1 FROM account_blobs WHERE sha=?)`, o.sha, o.sha)
		if err != nil {
			return st, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			if p, err := s.blobPath(o.sha); err == nil {
				if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
					return st, err
				}
			}
			st.Files++
			st.Bytes += o.size
		}
	}
	now := s.unix()
	for _, q := range []string{
		`DELETE FROM web_sessions WHERE expires <= ?`,
		`DELETE FROM login_tokens WHERE expires <= ? - 86400`,
		`DELETE FROM oauth_states WHERE expires <= ?`,
	} {
		res, err := s.DB.ExecContext(ctx, q, now)
		if err != nil {
			return st, err
		}
		n, _ := res.RowsAffected()
		st.Expired += int(n)
	}
	return st, nil
}

// constantTimeEqual compares two secrets without leaking where they differ.
func constantTimeEqual(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// CheckCSRF compares a submitted CSRF token with the session's, in constant time.
func (ws *WebSession) CheckCSRF(token string) bool {
	return token != "" && constantTimeEqual(ws.CSRF, token)
}

// ---- loopback sign-in for the CLI ----------------------------------------------------------------

// CreateCLIGrant records that the signed-in account approved "create a key for codeshow on
// <name>" for a CLI whose PKCE challenge is challenge (base64url sha256 of its verifier). It
// returns a one-time code (stored hashed) that the browser carries to the CLI's loopback
// listener. The code alone is useless: the key is only issued for code + verifier.
func (s *Store) CreateCLIGrant(ctx context.Context, accountID int64, challenge, name string, ttl time.Duration) (string, error) {
	code := RandomID(32)
	_, err := s.DB.ExecContext(ctx, `INSERT INTO cli_grants(hash,account_id,challenge,name,expires) VALUES(?,?,?,?,?)`,
		HashKey(code), accountID, challenge, name, s.now().Add(ttl).Unix())
	return code, err
}

// ErrBadGrant is any failed code exchange (unknown, used, expired, or wrong verifier).
var ErrBadGrant = errors.New("invalid, expired or already used code")

// ExchangeCLIGrant consumes a code (once, whatever the outcome, so a stolen code cannot be
// retried with guesses) and, if verifier matches the stored challenge, mints a push-live key
// named after the grant. Returns the key token (shown to nobody: the CLI stores it).
func (s *Store) ExchangeCLIGrant(ctx context.Context, code string, verify func(challenge string) bool) (string, *Key, error) {
	if code == "" || len(code) > 200 {
		return "", nil, ErrBadGrant
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	var acct, exp int64
	var challenge, name string
	err = tx.QueryRowContext(ctx, `DELETE FROM cli_grants WHERE hash=? RETURNING account_id, challenge, name, expires`, HashKey(code)).
		Scan(&acct, &challenge, &name, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrBadGrant
	}
	if err != nil {
		return "", nil, err
	}
	if exp <= s.unix() || !verify(challenge) {
		if err := tx.Commit(); err != nil { // the code is burnt either way
			return "", nil, err
		}
		return "", nil, ErrBadGrant
	}
	var suspended int
	if err := tx.QueryRowContext(ctx, `SELECT suspended FROM accounts WHERE id=?`, acct).Scan(&suspended); err != nil || suspended != 0 {
		_ = tx.Commit()
		return "", nil, ErrBadGrant
	}
	token, k, err := s.createKeyTx(ctx, tx, acct, name, []string{ScopePushLive}, nil)
	if err != nil {
		return "", nil, err
	}
	return token, k, tx.Commit()
}
