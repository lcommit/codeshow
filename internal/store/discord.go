package store

// Discord mode (docs/DISCORD-RELAY.md, DECISIONS D121–): Discord-linked accounts and push
// tokens, the CLI sign-in's Discord OAuth flows and one-time codes, Activity tokens and the
// binding of live sessions to Activity instances.
//
// A Discord-linked account (role "discord") is keyed by the numeric Discord user id the server
// itself read from Discord (never one a client sent). Its push token (cs_dsc_…, stored hashed,
// expiring, revocable) can only create and push throwaway sessions of that account; every
// session it creates is marked discord, expires at session_ttl at the latest, and is readable
// only through the Activity of an instance it is bound to.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// RoleDiscord is the role of a Discord-linked account (it cannot sign in to the web UI).
const RoleDiscord = "discord"

// DiscordPrefix is the recognisable prefix of Discord-linked push tokens.
const DiscordPrefix = "cs_dsc_"

// ActivityPrefix is the recognisable prefix of Activity bearer tokens.
const ActivityPrefix = "cs_act_"

// ScopeDiscord is the only scope of a cs_dsc_ token: create and push its own account's
// throwaway (Discord) sessions.
const ScopeDiscord = "discord"

// DiscordUser is a Discord identity as the server read it from Discord's API.
type DiscordUser struct {
	ID   string `json:"id"`   // numeric snowflake, as a string
	Name string `json:"name"` // global_name, else username
}

// ValidSnowflake reports whether s looks like a Discord id (digits only, 1–20 characters).
func ValidSnowflake(s string) bool {
	if len(s) == 0 || len(s) > 20 {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

func cleanDiscordName(n string) string {
	n = strings.TrimSpace(n)
	var b strings.Builder
	for _, r := range n {
		if r < 0x20 || r == 0x7f || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069) {
			continue
		}
		b.WriteRune(r)
		if b.Len() >= 64 {
			break
		}
	}
	if b.Len() == 0 {
		return "discord user"
	}
	return b.String()
}

// UpsertDiscordAccount returns the account of a Discord user, creating it on first sign-in and
// refreshing its display name otherwise.
func (s *Store) UpsertDiscordAccount(ctx context.Context, u DiscordUser) (*AccountInfo, error) {
	if !ValidSnowflake(u.ID) {
		return nil, errors.New("invalid Discord user id")
	}
	name := cleanDiscordName(u.Name)
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO accounts(name,role,created,discord_id) VALUES(?,?,?,?)
		ON CONFLICT(discord_id) WHERE discord_id IS NOT NULL DO UPDATE SET name=excluded.name`, name, RoleDiscord, s.unix(), u.ID); err != nil {
		return nil, err
	}
	return s.DiscordAccount(ctx, u.ID)
}

// DiscordAccount looks up the account of a Discord user id (ErrNotFound if none).
func (s *Store) DiscordAccount(ctx context.Context, discordID string) (*AccountInfo, error) {
	var id int64
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM accounts WHERE discord_id=? AND role=?`, discordID, RoleDiscord).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return s.GetAccount(ctx, id)
}

// DiscordIDOf returns the Discord user id of an account ("" for other accounts).
func (s *Store) DiscordIDOf(ctx context.Context, accountID int64) string {
	var id sql.NullString
	_ = s.DB.QueryRowContext(ctx, `SELECT discord_id FROM accounts WHERE id=?`, accountID).Scan(&id)
	return id.String
}

// ---- Discord-linked push tokens ----------------------------------------------------------------

// DiscordToken is a stored Discord-linked push token (never the secret itself).
type DiscordToken struct {
	ID        int64
	AccountID int64
	Prefix    string
	Name      string
	Created   time.Time
	Expires   time.Time
	LastUsed  *time.Time
	Revoked   *time.Time
	DiscordID string
	User      string // the account's display name
}

func (s *Store) createDiscordTokenTx(ctx context.Context, tx *sql.Tx, accountID int64, name string, ttl time.Duration) (string, *DiscordToken, error) {
	if len(name) > 100 {
		name = name[:100]
	}
	token := DiscordPrefix + RandomID(32) // 256 bits
	now := s.now()
	t := &DiscordToken{AccountID: accountID, Prefix: token[:len(DiscordPrefix)+6], Name: name, Created: now, Expires: now.Add(ttl)}
	res, err := tx.ExecContext(ctx, `INSERT INTO discord_tokens(account_id,hash,prefix,name,created,expires) VALUES(?,?,?,?,?,?)`,
		accountID, HashKey(token), t.Prefix, name, now.Unix(), t.Expires.Unix())
	if err != nil {
		return "", nil, err
	}
	t.ID, _ = res.LastInsertId()
	return token, t, nil
}

// AuthenticateDiscord checks a cs_dsc_ token. The returned Key is synthetic: its only scope is
// ScopeDiscord, ID is the token's id (negated, so it never collides with a key id in rate
// limits) and AccountID is the Discord-linked account.
func (s *Store) AuthenticateDiscord(ctx context.Context, token string) (*Key, error) {
	if !strings.HasPrefix(token, DiscordPrefix) || len(token) > 200 {
		return nil, ErrUnauthorized
	}
	h := HashKey(token)
	var id, acct, expires int64
	var stored, prefix, name string
	var revoked, lastUsed sql.NullInt64
	err := s.DB.QueryRowContext(ctx, `SELECT id, account_id, hash, prefix, name, expires, revoked, last_used FROM discord_tokens WHERE hash=?`, h).
		Scan(&id, &acct, &stored, &prefix, &name, &expires, &revoked, &lastUsed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if !constantTimeEqual(stored, h) {
		return nil, ErrUnauthorized
	}
	now := s.now()
	if revoked.Valid {
		return nil, ErrKeyRevoked
	}
	if now.Unix() >= expires {
		return nil, ErrKeyExpired
	}
	var suspended int
	if err := s.DB.QueryRowContext(ctx, `SELECT suspended FROM accounts WHERE id=?`, acct).Scan(&suspended); err != nil {
		return nil, ErrUnauthorized
	}
	if suspended != 0 {
		return nil, ErrAccountSuspended
	}
	if !lastUsed.Valid || now.Unix()-lastUsed.Int64 > 60 {
		_, _ = s.DB.ExecContext(ctx, `UPDATE discord_tokens SET last_used=? WHERE id=?`, now.Unix(), id)
	}
	exp := time.Unix(expires, 0)
	return &Key{ID: -id, AccountID: acct, Name: name, Prefix: prefix, Scopes: []string{ScopeDiscord}, Expires: &exp}, nil
}

// RevokeDiscordToken revokes the token presented (a holder signing out). When the account then
// has no usable token and no live session, the account itself is deleted: nothing about a
// Discord user who signed out is kept.
func (s *Store) RevokeDiscordToken(ctx context.Context, token string) error {
	k, err := s.AuthenticateDiscord(ctx, token)
	if err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE discord_tokens SET revoked=? WHERE id=?`, s.unix(), -k.ID); err != nil {
		return err
	}
	return s.forgetIdleDiscordAccount(ctx, k.AccountID)
}

// forgetIdleDiscordAccount deletes a Discord-linked account with no usable token and no session.
func (s *Store) forgetIdleDiscordAccount(ctx context.Context, accountID int64) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM accounts WHERE id=?1 AND role=?2
		AND suspended=0
		AND NOT EXISTS (SELECT 1 FROM discord_tokens WHERE account_id=?1 AND revoked IS NULL AND expires > ?3)
		AND NOT EXISTS (SELECT 1 FROM sessions WHERE account_id=?1)`, accountID, RoleDiscord, s.unix())
	return err
}

// BanDiscordUser blocks a Discord user from this server (operator): their account is created if
// they never signed in, suspended (sign-in, token exchange and ingest refuse it), every token of
// theirs is revoked, and the ids of their live Discord sessions are returned for the caller to
// delete. A banned account is kept (only its Discord id and name) so the ban outlives their tokens;
// UnbanDiscordUser lifts it.
func (s *Store) BanDiscordUser(ctx context.Context, discordID string) ([]string, error) {
	if !ValidSnowflake(discordID) {
		return nil, errors.New("not a Discord user id (digits only)")
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO accounts(name,role,created,discord_id,suspended) VALUES(?,?,?,?,1)
		ON CONFLICT(discord_id) WHERE discord_id IS NOT NULL DO UPDATE SET suspended=1`, "banned Discord user", RoleDiscord, s.unix(), discordID); err != nil {
		return nil, err
	}
	a, err := s.DiscordAccount(ctx, discordID)
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.ExecContext(ctx, `UPDATE discord_tokens SET revoked=? WHERE account_id=? AND revoked IS NULL`, s.unix(), a.ID); err != nil {
		return nil, err
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM discord_grants WHERE account_id=?`, a.ID); err != nil {
		return nil, err
	}
	var ids []string
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM sessions WHERE account_id=?`, a.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	return ids, s.BumpEpoch(ctx)
}

// UnbanDiscordUser lifts a ban (ErrNotFound if the user has no account here).
func (s *Store) UnbanDiscordUser(ctx context.Context, discordID string) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE accounts SET suspended=0 WHERE discord_id=? AND role=?`, discordID, RoleDiscord)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RevokeDiscordTokenByRef revokes a token by id or prefix (operator).
func (s *Store) RevokeDiscordTokenByRef(ctx context.Context, ref string) error {
	res, err := s.DB.ExecContext(ctx, `UPDATE discord_tokens SET revoked=?1 WHERE revoked IS NULL AND (CAST(id AS TEXT)=?2 OR prefix=?2 OR prefix=?3)`,
		s.unix(), ref, strings.TrimSuffix(ref, "…"))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return s.BumpEpoch(ctx)
}

// ListDiscordTokens lists every Discord-linked token, newest first (operator).
func (s *Store) ListDiscordTokens(ctx context.Context) ([]DiscordToken, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT t.id, t.account_id, t.prefix, t.name, t.created, t.expires, t.last_used, t.revoked,
		COALESCE(a.discord_id,''), a.name FROM discord_tokens t JOIN accounts a ON a.id=t.account_id ORDER BY t.id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DiscordToken
	for rows.Next() {
		var t DiscordToken
		var created, expires int64
		var lastUsed, revoked sql.NullInt64
		if err := rows.Scan(&t.ID, &t.AccountID, &t.Prefix, &t.Name, &created, &expires, &lastUsed, &revoked, &t.DiscordID, &t.User); err != nil {
			return nil, err
		}
		t.Created, t.Expires = time.Unix(created, 0), time.Unix(expires, 0)
		if lastUsed.Valid {
			x := time.Unix(lastUsed.Int64, 0)
			t.LastUsed = &x
		}
		if revoked.Valid {
			x := time.Unix(revoked.Int64, 0)
			t.Revoked = &x
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ---- the CLI sign-in: Discord OAuth flows and one-time codes ------------------------------------

// DiscordFlow is a CLI sign-in waiting for Discord to send the browser back.
type DiscordFlow struct {
	Request  json.RawMessage // the CLI's request (state, port, challenge, name), as the relay stored it
	Verifier string          // the PKCE verifier for Discord's token endpoint
}

// CreateDiscordFlow stores a flow under the hash of its OAuth state, bound to the browser by the
// hash of a cookie value (login CSRF: only the browser that started it may finish it).
func (s *Store) CreateDiscordFlow(ctx context.Context, state, browser string, request []byte, verifier string, ttl time.Duration) error {
	now := s.unix()
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM discord_flows WHERE expires < ?`, now)
	_, err := s.DB.ExecContext(ctx, `INSERT INTO discord_flows(hash,browser,request,verifier,expires) VALUES(?,?,?,?,?)`,
		HashKey(state), HashKey(browser), string(request), verifier, s.now().Add(ttl).Unix())
	return err
}

// ConsumeDiscordFlow takes a flow by its state (once, whatever the outcome) and checks that the
// same browser started it.
func (s *Store) ConsumeDiscordFlow(ctx context.Context, state, browser string) (*DiscordFlow, error) {
	if state == "" || len(state) > 200 {
		return nil, ErrBadGrant
	}
	var stored, req, verifier string
	var exp int64
	err := s.DB.QueryRowContext(ctx, `DELETE FROM discord_flows WHERE hash=? RETURNING browser, request, verifier, expires`, HashKey(state)).
		Scan(&stored, &req, &verifier, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrBadGrant
	}
	if err != nil {
		return nil, err
	}
	if exp <= s.unix() || browser == "" || !constantTimeEqual(stored, HashKey(browser)) {
		return nil, ErrBadGrant
	}
	return &DiscordFlow{Request: json.RawMessage(req), Verifier: verifier}, nil
}

// CreateDiscordGrant records a finished Discord sign-in for a CLI whose PKCE challenge is
// challenge, and returns the one-time code (stored hashed) the browser carries to the CLI.
func (s *Store) CreateDiscordGrant(ctx context.Context, accountID int64, challenge, name string, ttl time.Duration) (string, error) {
	code := RandomID(32)
	now := s.unix()
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM discord_grants WHERE expires < ?`, now)
	_, err := s.DB.ExecContext(ctx, `INSERT INTO discord_grants(hash,account_id,challenge,name,expires) VALUES(?,?,?,?,?)`,
		HashKey(code), accountID, challenge, name, s.now().Add(ttl).Unix())
	return code, err
}

// ExchangeDiscordGrant consumes a code (once, whatever the outcome) and, if verifier matches,
// mints a Discord-linked push token valid for ttl. Returns the token (shown to nobody: the CLI
// stores it) and its record.
func (s *Store) ExchangeDiscordGrant(ctx context.Context, code string, verify func(challenge string) bool, ttl time.Duration) (string, *DiscordToken, error) {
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
	err = tx.QueryRowContext(ctx, `DELETE FROM discord_grants WHERE hash=? RETURNING account_id, challenge, name, expires`, HashKey(code)).
		Scan(&acct, &challenge, &name, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, ErrBadGrant
	}
	if err != nil {
		return "", nil, err
	}
	var suspended int
	serr := tx.QueryRowContext(ctx, `SELECT suspended FROM accounts WHERE id=?`, acct).Scan(&suspended)
	if exp <= s.unix() || !verify(challenge) || serr != nil || suspended != 0 {
		if err := tx.Commit(); err != nil { // the code is burnt either way
			return "", nil, err
		}
		return "", nil, ErrBadGrant
	}
	token, t, err := s.createDiscordTokenTx(ctx, tx, acct, name, ttl)
	if err != nil {
		return "", nil, err
	}
	if err := tx.Commit(); err != nil {
		return "", nil, err
	}
	t.DiscordID = s.DiscordIDOf(ctx, acct)
	if a, err := s.GetAccount(ctx, acct); err == nil {
		t.User = a.Name
	}
	return token, t, nil
}

// ---- Activity tokens ----------------------------------------------------------------------------

// ActivityToken is what an Activity bearer token stands for: a Discord user (as the server read
// it from Discord) in one Activity instance.
type ActivityToken struct {
	DiscordID  string
	Name       string
	InstanceID string
	Expires    time.Time
}

// CreateActivityToken mints a short-lived Activity bearer token (stored hashed).
func (s *Store) CreateActivityToken(ctx context.Context, u DiscordUser, instanceID string, ttl time.Duration) (string, *ActivityToken, error) {
	if !ValidSnowflake(u.ID) {
		return "", nil, errors.New("invalid Discord user id")
	}
	now := s.now()
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM activity_tokens WHERE expires < ?`, now.Unix())
	token := ActivityPrefix + RandomID(32)
	t := &ActivityToken{DiscordID: u.ID, Name: cleanDiscordName(u.Name), InstanceID: instanceID, Expires: now.Add(ttl)}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO activity_tokens(hash,discord_id,name,instance_id,expires) VALUES(?,?,?,?,?)`,
		HashKey(token), t.DiscordID, t.Name, t.InstanceID, t.Expires.Unix())
	if err != nil {
		return "", nil, err
	}
	return token, t, nil
}

// AuthenticateActivity checks a cs_act_ token (ErrUnauthorized if unknown or expired).
func (s *Store) AuthenticateActivity(ctx context.Context, token string) (*ActivityToken, error) {
	if !strings.HasPrefix(token, ActivityPrefix) || len(token) > 200 {
		return nil, ErrUnauthorized
	}
	h := HashKey(token)
	var stored string
	var t ActivityToken
	var exp int64
	err := s.DB.QueryRowContext(ctx, `SELECT hash, discord_id, name, instance_id, expires FROM activity_tokens WHERE hash=?`, h).
		Scan(&stored, &t.DiscordID, &t.Name, &t.InstanceID, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if !constantTimeEqual(stored, h) || exp <= s.unix() {
		return nil, ErrUnauthorized
	}
	t.Expires = time.Unix(exp, 0)
	return &t, nil
}

// DeleteActivityToken removes a token (refresh rotates it).
func (s *Store) DeleteActivityToken(ctx context.Context, token string) {
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM activity_tokens WHERE hash=?`, HashKey(token))
}

// ---- Discord sessions and bindings ----------------------------------------------------------------

// CreateDiscordSession starts a throwaway Discord session for the account, expiring at ttl, and
// records the creation (account, hashed client address) for the per-user / per-address limits.
func (s *Store) CreateDiscordSession(ctx context.Context, accountID int64, title, ipHash string, ttl time.Duration) (*Session, error) {
	now := s.now()
	exp := now.Add(ttl)
	ss := &Session{ID: RandomID(16), AccountID: accountID, Title: title, Started: now, Updated: now, Throwaway: true, Discord: true, Expires: &exp}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,account_id,title,started,updated,throwaway,discord,expires) VALUES(?,?,?,?,?,1,1,?)`,
		ss.ID, accountID, title, now.Unix(), now.Unix(), exp.Unix()); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO discord_creations(account_id,ip_hash,created) VALUES(?,?,?)`, accountID, ipHash, now.Unix()); err != nil {
		return nil, err
	}
	return ss, tx.Commit()
}

// DiscordUsage is what the Discord limits look at.
type DiscordUsage struct {
	UserLive int // live sessions of this account
	UserHour int // sessions this account created in the last hour
	IPHour   int // Discord sessions created from this address in the last hour
}

// DiscordUsageFor reports the current usage of one account and one hashed client address.
func (s *Store) DiscordUsageFor(ctx context.Context, accountID int64, ipHash string) (DiscordUsage, error) {
	var u DiscordUsage
	hour := s.now().Add(-time.Hour).Unix()
	_, _ = s.DB.ExecContext(ctx, `DELETE FROM discord_creations WHERE created < ?`, hour)
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM sessions WHERE account_id=?1 AND discord=1),
		(SELECT count(*) FROM discord_creations WHERE account_id=?1 AND created >= ?3),
		(SELECT count(*) FROM discord_creations WHERE ip_hash=?2 AND created >= ?3)`, accountID, ipHash, hour).
		Scan(&u.UserLive, &u.UserHour, &u.IPHour)
	return u, err
}

// LiveDiscordSessions lists an account's live Discord sessions, newest first.
func (s *Store) LiveDiscordSessions(ctx context.Context, accountID int64) ([]*Session, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+sessCols+` FROM sessions WHERE account_id=? AND discord=1 AND ended IS NULL ORDER BY started DESC`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Session
	for rows.Next() {
		ss, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, ss)
	}
	return out, rows.Err()
}

// Bind shows a Discord session in an Activity instance. Only the relay calls it, for a session of
// the account whose Discord user the server itself verified in that instance.
func (s *Store) Bind(ctx context.Context, instanceID, sessionID string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO discord_bindings(instance_id,session_id,created)
		SELECT ?1, id, ?3 FROM sessions WHERE id=?2 AND discord=1`, instanceID, sessionID, s.unix())
	return err
}

// Unbind stops showing a session in an instance.
func (s *Store) Unbind(ctx context.Context, instanceID, sessionID string) error {
	_, err := s.DB.ExecContext(ctx, `DELETE FROM discord_bindings WHERE instance_id=? AND session_id=?`, instanceID, sessionID)
	return err
}

// Bound reports whether a session is bound to an instance.
func (s *Store) Bound(ctx context.Context, instanceID, sessionID string) bool {
	var one int
	err := s.DB.QueryRowContext(ctx, `SELECT 1 FROM discord_bindings WHERE instance_id=? AND session_id=?`, instanceID, sessionID).Scan(&one)
	return err == nil
}

// BoundSession is one session shown in an instance, with its streamer.
type BoundSession struct {
	Session   *Session
	DiscordID string
	User      string
}

// InstanceSessions lists the live sessions bound to an instance, oldest binding first.
func (s *Store) InstanceSessions(ctx context.Context, instanceID string) ([]BoundSession, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+sessCols+`, (SELECT COALESCE(discord_id,'') FROM accounts WHERE id=sessions.account_id),
		(SELECT name FROM accounts WHERE id=sessions.account_id)
		FROM sessions JOIN discord_bindings b ON b.session_id=sessions.id WHERE b.instance_id=? AND sessions.ended IS NULL
		ORDER BY b.created, sessions.id`, instanceID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BoundSession
	for rows.Next() {
		var b BoundSession
		ss, err := scanSession(scanExtra{rows, []any{&b.DiscordID, &b.User}})
		if err != nil {
			return nil, err
		}
		b.Session = ss
		out = append(out, b)
	}
	return out, rows.Err()
}

// SessionInstances lists the instances a session is bound to.
func (s *Store) SessionInstances(ctx context.Context, sessionID string) []string {
	rows, err := s.DB.QueryContext(ctx, `SELECT instance_id FROM discord_bindings WHERE session_id=?`, sessionID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var i string
		if rows.Scan(&i) == nil {
			out = append(out, i)
		}
	}
	return out
}

// ManifestSession names the session a manifest belongs to and whether it is a Discord session.
func (s *Store) ManifestSession(ctx context.Context, hash string) (sessionID string, discord bool) {
	var sid sql.NullString
	var d sql.NullBool
	_ = s.DB.QueryRowContext(ctx, `SELECT m.session_id, s.discord FROM manifests m LEFT JOIN sessions s ON s.id=m.session_id WHERE m.hash=?`, hash).Scan(&sid, &d)
	return sid.String, d.Bool
}

// ListDiscordSessions lists live Discord sessions with their streamer and instances (operator).
func (s *Store) ListDiscordSessions(ctx context.Context) ([]BoundSession, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+sessCols+`, (SELECT COALESCE(discord_id,'') FROM accounts WHERE id=sessions.account_id),
		(SELECT name FROM accounts WHERE id=sessions.account_id) FROM sessions WHERE discord=1 ORDER BY started DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []BoundSession
	for rows.Next() {
		var b BoundSession
		ss, err := scanSession(scanExtra{rows, []any{&b.DiscordID, &b.User}})
		if err != nil {
			return nil, err
		}
		b.Session = ss
		out = append(out, b)
	}
	return out, rows.Err()
}

// PruneDiscord drops expired Activity tokens, sign-in flows and codes, old creation records, and
// Discord-linked accounts whose tokens have all expired or been revoked and that have no
// session left (nothing about a Discord user is kept once nothing needs it).
func (s *Store) PruneDiscord(ctx context.Context) error {
	now := s.unix()
	for _, q := range []string{
		`DELETE FROM activity_tokens WHERE expires < ?1`,
		`DELETE FROM discord_flows WHERE expires < ?1`,
		`DELETE FROM discord_grants WHERE expires < ?1`,
		`DELETE FROM discord_creations WHERE created < ?1 - 3600`,
		`DELETE FROM accounts WHERE role='discord' AND suspended=0
			AND NOT EXISTS (SELECT 1 FROM discord_tokens t WHERE t.account_id=accounts.id AND t.revoked IS NULL AND t.expires > ?1)
			AND NOT EXISTS (SELECT 1 FROM sessions WHERE account_id=accounts.id)
			AND NOT EXISTS (SELECT 1 FROM discord_grants g WHERE g.account_id=accounts.id)`,
	} {
		if _, err := s.DB.ExecContext(ctx, q, now); err != nil {
			return err
		}
	}
	return nil
}
