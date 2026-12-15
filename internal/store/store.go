// Package store keeps codeshow's state in a data directory: a SQLite database (pure Go,
// modernc.org/sqlite) for accounts, keys, sessions and manifests, and a content-addressed blob
// store on disk (blobs/<aa>/<sha256>). Blob file names are only ever built from validated hex
// hashes, so no request can name a path outside the store.
package store

import (
	"github.com/lcommit/codeshow/internal/live"

	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lcommit/codeshow/internal/snapshot"
	_ "modernc.org/sqlite"
)

var (
	ErrNotFound     = errors.New("not found")
	ErrUnauthorized = errors.New("invalid, revoked or expired key")
	ErrEnded        = errors.New("session has ended")
	// Specific reasons a key is refused (all wrap ErrUnauthorized). Only someone holding the
	// token can learn them, so they are safe to show to the client.
	ErrKeyRevoked       = fmt.Errorf("%w: key has been revoked", ErrUnauthorized)
	ErrKeyExpired       = fmt.Errorf("%w: key has expired", ErrUnauthorized)
	ErrAccountSuspended = fmt.Errorf("%w: account is suspended", ErrUnauthorized)
)

// Store is the data directory.
type Store struct {
	DB   *sql.DB
	Dir  string
	blob string
	now  func() time.Time
	gcMu sync.Mutex // serialises blob-file creation and garbage collection in this process

	// pruneMu guards prune: accounts whose keyed throwaway session was deleted recently, with
	// the time until which PruneThrowaway sweeps their unreferenced blob ownership (blobs that
	// arrived after the delete or never reached a manifest).
	pruneMu sync.Mutex
	prune   map[int64]time.Time
}

const schema = `
CREATE TABLE IF NOT EXISTS accounts (
	id        INTEGER PRIMARY KEY,
	name      TEXT NOT NULL,
	role      TEXT NOT NULL DEFAULT 'user',
	created   INTEGER NOT NULL,
	suspended INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS keys (
	id         INTEGER PRIMARY KEY,
	account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	name       TEXT NOT NULL,
	prefix     TEXT NOT NULL,
	hash       TEXT NOT NULL UNIQUE,
	scopes     TEXT NOT NULL,
	created    INTEGER NOT NULL,
	expires    INTEGER,
	last_used  INTEGER,
	revoked    INTEGER
);
CREATE TABLE IF NOT EXISTS sessions (
	id               TEXT PRIMARY KEY,
	account_id       INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	title            TEXT NOT NULL,
	started          INTEGER NOT NULL,
	updated          INTEGER NOT NULL,
	ended            INTEGER,
	seq              INTEGER NOT NULL DEFAULT 0,
	manifest         TEXT,
	final            TEXT,
	cursor           TEXT,
	excluded         TEXT NOT NULL DEFAULT '[]'
);
CREATE INDEX IF NOT EXISTS sessions_account ON sessions(account_id);
CREATE TABLE IF NOT EXISTS manifests (
	hash       TEXT PRIMARY KEY,
	account_id INTEGER NOT NULL REFERENCES accounts(id) ON DELETE CASCADE,
	session_id TEXT REFERENCES sessions(id) ON DELETE CASCADE,
	bytes      BLOB NOT NULL,
	files      INTEGER NOT NULL,
	size       INTEGER NOT NULL,
	final      INTEGER NOT NULL DEFAULT 0,
	created    INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS manifests_session ON manifests(session_id, created);
CREATE TABLE IF NOT EXISTS blobs (
	hash    TEXT PRIMARY KEY,
	size    INTEGER NOT NULL,
	created INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v TEXT NOT NULL);
`

// Open opens (and creates) the data directory.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	blob := filepath.Join(dir, "blobs")
	if err := os.MkdirAll(blob, 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + filepath.ToSlash(filepath.Join(dir, "codeshow.db")) +
		"?_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)" +
		// Deleted rows are overwritten, not left in free pages (throwaway sessions must
		// leave nothing behind in the database file).
		"&_pragma=secure_delete(1)" +
		// Write transactions take the write lock at BEGIN, so concurrent writers wait
		// (busy_timeout) instead of failing with SQLITE_BUSY when a read lock cannot be
		// upgraded (pre-existing: concurrent manifest pushes got HTTP 500).
		"&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("schema: %w", err)
	}
	_ = os.Chmod(filepath.Join(dir, "codeshow.db"), 0o600)
	s := &Store{DB: db, Dir: dir, blob: blob, now: time.Now}
	if err := s.migrate(context.Background()); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.DB.Close() }

// SetClock replaces the store's clock (tests: key expiry, link expiry).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func (s *Store) unix() int64 { return s.now().Unix() }

// ---- accounts and keys ------------------------------------------------------------------------

// Account is a key owner. Single-user mode has exactly one (id 1, role admin).
type Account struct {
	ID        int64
	Name      string
	Role      string
	Suspended bool
}

// EnsureAdmin creates the single-user admin account if it does not exist. It reports whether
// the account was created (so the caller can mint the first key).
func (s *Store) EnsureAdmin(ctx context.Context) (created bool, err error) {
	res, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO accounts(id,name,role,created) VALUES(1,'admin','admin',?)`, s.unix())
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Scopes a key can carry.
const (
	ScopePushLive    = "push-live"
	ScopeReadPrivate = "read-private"
)

// Key is a stored API key (never the secret itself).
type Key struct {
	ID        int64
	AccountID int64
	Name      string
	Prefix    string // shown to humans: cs_live_ + first 6 secret chars
	Scopes    []string
	Created   time.Time
	Expires   *time.Time
	LastUsed  *time.Time
	Revoked   *time.Time
	// SessionID is set only for an anonymous throwaway token (cs_tmp_…): the one session it
	// may push to. Such a key has ID 0 and the single scope ScopeThrowaway.
	SessionID string
}

// HasScope reports whether the key carries scope.
func (k *Key) HasScope(scope string) bool {
	for _, s := range k.Scopes {
		if s == scope {
			return true
		}
	}
	return false
}

// KeyPrefix is the recognisable prefix of every codeshow key.
const KeyPrefix = "cs_live_"

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// RandomID returns n random bytes as lowercase base32 (unguessable ids, tokens).
func RandomID(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return strings.ToLower(b32.EncodeToString(b))
}

// HashKey is how keys are stored: sha256 of the full token, hex.
func HashKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateKey mints a new key for the account and returns the secret token (shown once).
func (s *Store) CreateKey(ctx context.Context, accountID int64, name string, scopes []string, expires *time.Time) (string, *Key, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", nil, err
	}
	defer tx.Rollback()
	token, k, err := s.createKeyTx(ctx, tx, accountID, name, scopes, expires)
	if err != nil {
		return "", nil, err
	}
	return token, k, tx.Commit()
}

// ValidScope reports whether scope is one a key can carry.
func ValidScope(scope string) bool { return scope == ScopePushLive || scope == ScopeReadPrivate }

func (s *Store) createKeyTx(ctx context.Context, tx *sql.Tx, accountID int64, name string, scopes []string, expires *time.Time) (string, *Key, error) {
	for _, sc := range scopes {
		if !ValidScope(sc) {
			return "", nil, fmt.Errorf("unknown scope %q (push-live, read-private)", sc)
		}
	}
	if len(name) > 100 {
		name = name[:100]
	}
	if len(scopes) == 0 {
		scopes = []string{ScopePushLive}
	}
	token := KeyPrefix + RandomID(32) // 256 bits
	k := &Key{AccountID: accountID, Name: name, Prefix: token[:len(KeyPrefix)+6], Scopes: scopes, Created: s.now()}
	var exp any
	if expires != nil {
		exp = expires.Unix()
		k.Expires = expires
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO keys(account_id,name,prefix,hash,scopes,created,expires) VALUES(?,?,?,?,?,?,?)`,
		accountID, name, k.Prefix, HashKey(token), strings.Join(scopes, ","), k.Created.Unix(), exp)
	if err != nil {
		return "", nil, err
	}
	k.ID, _ = res.LastInsertId()
	return token, k, nil
}

func scanKey(sc interface{ Scan(...any) error }) (*Key, string, error) {
	var k Key
	var hash, scopes string
	var created int64
	var expires, lastUsed, revoked sql.NullInt64
	if err := sc.Scan(&k.ID, &k.AccountID, &k.Name, &k.Prefix, &hash, &scopes, &created, &expires, &lastUsed, &revoked); err != nil {
		return nil, "", err
	}
	k.Scopes = strings.Split(scopes, ",")
	k.Created = time.Unix(created, 0)
	opt := func(v sql.NullInt64) *time.Time {
		if !v.Valid {
			return nil
		}
		t := time.Unix(v.Int64, 0)
		return &t
	}
	k.Expires, k.LastUsed, k.Revoked = opt(expires), opt(lastUsed), opt(revoked)
	return &k, hash, nil
}

const keyCols = `id,account_id,name,prefix,hash,scopes,created,expires,last_used,revoked`

// Authenticate checks a presented token. Lookup is by the token's sha256 (the secret itself is
// never compared or stored); the stored hash is then compared in constant time as well.
func (s *Store) Authenticate(ctx context.Context, token string) (*Key, error) {
	if !strings.HasPrefix(token, KeyPrefix) || len(token) > 200 {
		return nil, ErrUnauthorized
	}
	h := HashKey(token)
	row := s.DB.QueryRowContext(ctx, `SELECT `+keyCols+` FROM keys WHERE hash=?`, h)
	k, stored, err := scanKey(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthorized
	}
	if err != nil {
		return nil, err
	}
	if subtle.ConstantTimeCompare([]byte(stored), []byte(h)) != 1 {
		return nil, ErrUnauthorized
	}
	now := s.now()
	if k.Revoked != nil {
		return nil, ErrKeyRevoked
	}
	if k.Expires != nil && !now.Before(*k.Expires) {
		return nil, ErrKeyExpired
	}
	var suspended int
	if err := s.DB.QueryRowContext(ctx, `SELECT suspended FROM accounts WHERE id=?`, k.AccountID).Scan(&suspended); err != nil {
		return nil, ErrUnauthorized
	}
	if suspended != 0 {
		return nil, ErrAccountSuspended
	}
	// last_used at minute granularity keeps writes rare.
	if k.LastUsed == nil || now.Sub(*k.LastUsed) > time.Minute {
		_, _ = s.DB.ExecContext(ctx, `UPDATE keys SET last_used=? WHERE id=?`, now.Unix(), k.ID)
	}
	return k, nil
}

// ListKeys lists an account's keys (or all keys when accountID is 0).
func (s *Store) ListKeys(ctx context.Context, accountID int64) ([]*Key, error) {
	q := `SELECT ` + keyCols + ` FROM keys`
	args := []any{}
	if accountID != 0 {
		q += ` WHERE account_id=?`
		args = append(args, accountID)
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Key
	for rows.Next() {
		k, _, err := scanKey(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// RevokeKey revokes a key by id or by its display prefix. accountID 0 = any account (admin).
func (s *Store) RevokeKey(ctx context.Context, accountID int64, idOrPrefix string) error {
	q := `UPDATE keys SET revoked=? WHERE revoked IS NULL AND (CAST(id AS TEXT)=? OR prefix=?)`
	args := []any{s.unix(), idOrPrefix, idOrPrefix}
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
	return nil
}

// ---- blobs ------------------------------------------------------------------------------------

func (s *Store) blobPath(sha string) (string, error) {
	if !snapshot.IsHash(sha) {
		return "", ErrNotFound
	}
	return filepath.Join(s.blob, sha[:2], sha), nil
}

// HasBlob reports whether the blob is stored (by any account).
func (s *Store) HasBlob(ctx context.Context, sha string) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM blobs WHERE hash=?`, sha).Scan(&n)
	return n > 0, err
}

// AccountHasBlob reports whether the account has uploaded the blob. Blob files are shared
// on disk, but ownership is per account: an account can only reference (and is only told
// about) blobs it uploaded itself, so the store is never an oracle for other tenants' content.
func (s *Store) AccountHasBlob(ctx context.Context, accountID int64, sha string) (bool, error) {
	var n int
	err := s.DB.QueryRowContext(ctx, `SELECT count(*) FROM account_blobs WHERE account_id=? AND sha=?`, accountID, sha).Scan(&n)
	return n > 0, err
}

// MissingBlobs returns the hashes from the list that the account has not uploaded.
func (s *Store) MissingBlobs(ctx context.Context, accountID int64, hashes []string) ([]string, error) {
	missing := []string{}
	for _, h := range hashes {
		if !snapshot.IsHash(h) {
			return nil, fmt.Errorf("invalid hash %q", h)
		}
		ok, err := s.AccountHasBlob(ctx, accountID, h)
		if err != nil {
			return nil, err
		}
		if !ok {
			missing = append(missing, h)
		}
	}
	return missing, nil
}

// PutBlob stores data under sha for the account after checking sha256(data)==sha. Idempotent.
// The bytes are always required (even if another account stored the same content), so
// uploading proves possession.
func (s *Store) PutBlob(ctx context.Context, accountID int64, sha string, data []byte) error {
	p, err := s.blobPath(sha)
	if err != nil {
		return fmt.Errorf("invalid blob hash")
	}
	if snapshot.Hash(data) != sha {
		return fmt.Errorf("blob %s: content does not match its hash", sha[:12])
	}
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	// Ownership first, so a concurrent garbage collection never removes a blob being stored.
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO account_blobs(account_id,sha,size,created) VALUES(?,?,?,?)
		ON CONFLICT(account_id,sha) DO UPDATE SET created=excluded.created`, accountID, sha, len(data), s.unix()); err != nil {
		return err
	}
	if ok, err := s.HasBlob(ctx, sha); err != nil {
		return err
	} else if ok {
		if _, err := os.Stat(p); err == nil {
			return nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	_, err = s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO blobs(hash,size,created) VALUES(?,?,?)`, sha, len(data), s.unix())
	return err
}

// ReadBlob returns the blob bytes.
func (s *Store) ReadBlob(sha string) ([]byte, error) {
	p, err := s.blobPath(sha)
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

// ---- sessions and manifests -------------------------------------------------------------------

// Cursor is where the streamer is in the editor. Lines are 1-based.
// Cursor is the streamer's position (the same type the live layer uses: file, line, column,
// visible range, selection; Private: in a file that isn't shared, nothing else is sent).
type Cursor = live.Cursor

// Session is a live (or ended) streaming session.
type Session struct {
	ID        string
	AccountID int64
	Title     string
	Started   time.Time
	Updated   time.Time
	Ended     *time.Time
	Seq       int64
	Manifest  string // current manifest hash ("" before the first upload)
	Final     string // frozen snapshot hash once ended
	Cursor    *Cursor
	Excluded  []string
	TakenDown string // non-empty: removed by the operator (the reason); never served
	// Throwaway: deleted (not frozen) when it ends; Anonymous: created without a key (its
	// account is a per-session anonymous account, role "anon").
	Throwaway bool
	Anonymous bool
	// Discord: created with a Discord-linked token; always throwaway, readable only through the
	// Activity of an instance it is bound to. Expires: deleted at this time at the latest.
	Discord bool
	Expires *time.Time
	// Deleted is set on the copy TakeDown returns when it deleted a throwaway session.
	Deleted bool
}

const sessCols = `id,account_id,title,started,updated,ended,seq,manifest,final,cursor,excluded,COALESCE(taken_down,''),throwaway,
	(SELECT role='anon' FROM accounts a WHERE a.id=sessions.account_id),discord,expires`

func scanSession(sc interface{ Scan(...any) error }) (*Session, error) {
	var ss Session
	var started, updated int64
	var ended sql.NullInt64
	var manifest, final, cursor sql.NullString
	var excluded string
	var anon sql.NullBool
	var expires sql.NullInt64
	if err := sc.Scan(&ss.ID, &ss.AccountID, &ss.Title, &started, &updated, &ended, &ss.Seq, &manifest, &final, &cursor, &excluded, &ss.TakenDown, &ss.Throwaway, &anon, &ss.Discord, &expires); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	ss.Anonymous = anon.Bool
	if expires.Valid {
		t := time.Unix(expires.Int64, 0)
		ss.Expires = &t
	}
	ss.Started, ss.Updated = time.Unix(started, 0), time.Unix(updated, 0)
	if ended.Valid {
		t := time.Unix(ended.Int64, 0)
		ss.Ended = &t
	}
	ss.Manifest, ss.Final = manifest.String, final.String
	if cursor.Valid && cursor.String != "" {
		ss.Cursor = &Cursor{}
		_ = json.Unmarshal([]byte(cursor.String), ss.Cursor)
	}
	_ = json.Unmarshal([]byte(excluded), &ss.Excluded)
	return &ss, nil
}

// CreateSession starts a new session with an unguessable id (128 bits).
func (s *Store) CreateSession(ctx context.Context, accountID int64, title string) (*Session, error) {
	return s.CreateSessionOpts(ctx, accountID, title, false)
}

// CreateSessionOpts starts a session; throwaway ones are deleted, not frozen, when they end.
func (s *Store) CreateSessionOpts(ctx context.Context, accountID int64, title string, throwaway bool) (*Session, error) {
	now := s.now()
	ss := &Session{ID: RandomID(16), AccountID: accountID, Title: title, Started: now, Updated: now, Throwaway: throwaway}
	_, err := s.DB.ExecContext(ctx, `INSERT INTO sessions(id,account_id,title,started,updated,throwaway) VALUES(?,?,?,?,?,?)`,
		ss.ID, accountID, title, now.Unix(), now.Unix(), throwaway)
	return ss, err
}

// SetSessionKey records the key that created a session (D215). Throwaway and anonymous
// sessions are not given one.
func (s *Store) SetSessionKey(ctx context.Context, sessionID string, keyID int64) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE sessions SET key_id=? WHERE id=?`, keyID, sessionID)
	return err
}

// SessionKey is the name and prefix of the key that created a session (never the key itself).
type SessionKey struct {
	Name   string
	Prefix string
}

// SessionKeys maps the account's session ids to the key that created them; sessions without a
// recorded key (older ones, throwaway ones) are absent.
func (s *Store) SessionKeys(ctx context.Context, accountID int64) (map[string]SessionKey, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT s.id, k.name, k.prefix FROM sessions s JOIN keys k ON k.id=s.key_id
		WHERE s.account_id=? AND k.account_id=s.account_id`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SessionKey{}
	for rows.Next() {
		var id string
		var sk SessionKey
		if err := rows.Scan(&id, &sk.Name, &sk.Prefix); err != nil {
			return nil, err
		}
		out[id] = sk
	}
	return out, rows.Err()
}

// GetSession loads a session by id.
func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	return scanSession(s.DB.QueryRowContext(ctx, `SELECT `+sessCols+` FROM sessions WHERE id=?`, id))
}

// ListSessions lists sessions, newest first (accountID 0 = all).
func (s *Store) ListSessions(ctx context.Context, accountID int64) ([]*Session, error) {
	q := `SELECT ` + sessCols + ` FROM sessions`
	args := []any{}
	if accountID != 0 {
		q += ` WHERE account_id=?`
		args = append(args, accountID)
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY started DESC, id`, args...)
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

// KeepLiveManifests is how many non-final manifests per session are kept (older ones are
// pruned; a viewer that is still loading one gets a 404 and moves on to the current one).
const KeepLiveManifests = 3

// SetManifest stores manifest bytes (already validated and hashed by the caller) as the
// session's current manifest. All referenced blobs must exist.
func (s *Store) SetManifest(ctx context.Context, sessionID string, b []byte, hash string, m *snapshot.Manifest, excluded []string) (*Session, error) {
	ss0, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	for _, f := range m.Files {
		var size int64
		err := s.DB.QueryRowContext(ctx, `SELECT size FROM account_blobs WHERE account_id=? AND sha=?`, ss0.AccountID, f.SHA256).Scan(&size)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("%w: blob %s for %s", ErrMissingBlob, f.SHA256, f.Path)
		}
		if err != nil {
			return nil, err
		}
		// Sizes come from the client; the per-project byte limit counts them, so they must be true.
		if size != f.Size {
			return nil, fmt.Errorf("%w: %s says %d bytes, its blob has %d", ErrSizeMismatch, f.Path, f.Size, size)
		}
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	ss, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessCols+` FROM sessions WHERE id=?`, sessionID))
	if err != nil {
		return nil, err
	}
	if ss.Ended != nil {
		return nil, ErrEnded
	}
	if ss.TakenDown != "" {
		return nil, ErrTakenDown
	}
	now := s.unix()
	// Byte-identical manifests of two sessions (same title, start second and files) share one
	// row. A throwaway session must never hold a row another session points at: it would be
	// deleted with it (D91).
	var prevOwner sql.NullString
	_ = tx.QueryRowContext(ctx, `SELECT session_id FROM manifests WHERE hash=?`, hash).Scan(&prevOwner)
	if _, err := tx.ExecContext(ctx, `INSERT INTO manifests(hash,account_id,session_id,bytes,files,size,created) VALUES(?,?,?,?,?,?,?)
		ON CONFLICT(hash) DO UPDATE SET created=excluded.created`,
		hash, ss.AccountID, sessionID, b, len(m.Files), m.TotalSize(), now); err != nil {
		return nil, err
	}
	if err := insertManifestBlobs(ctx, tx, hash, m); err != nil {
		return nil, err
	}
	if prevOwner.Valid && prevOwner.String != sessionID && !ss.Throwaway {
		var prevThrowaway bool
		if err := tx.QueryRowContext(ctx, `SELECT throwaway FROM sessions WHERE id=?`, prevOwner.String).Scan(&prevThrowaway); err != nil || prevThrowaway {
			if err := adoptManifest(ctx, tx, hash, sessionID, now); err != nil {
				return nil, err
			}
		}
	}
	if ss.Throwaway {
		// Every blob this session ever showed, so deleting it can drop the owner's copies of
		// superseded versions too (keyed sessions; their manifests are pruned as it goes).
		for _, f := range m.Files {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO throwaway_blobs(session_id,sha) VALUES(?,?)`, sessionID, f.SHA256); err != nil {
				return nil, err
			}
		}
	}
	exJSON := "[]"
	if excluded != nil {
		eb, _ := json.Marshal(excluded)
		exJSON = string(eb)
	} else {
		eb, _ := json.Marshal(ss.Excluded)
		if ss.Excluded != nil {
			exJSON = string(eb)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET manifest=?, seq=seq+1, updated=?, excluded=? WHERE id=?`, hash, now, exJSON, sessionID); err != nil {
		return nil, err
	}
	// Prune old live manifests of this session (keep the newest few, never finals). One that
	// another session currently shows (an identical manifest) is handed to that session.
	if err := handOffShared(ctx, tx, sessionID, `final=0 AND hash NOT IN (
		SELECT hash FROM manifests WHERE session_id=?1 AND final=0 ORDER BY created DESC, rowid DESC LIMIT ?2)`, now, KeepLiveManifests); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM manifests WHERE session_id=?1 AND final=0 AND hash NOT IN (
		SELECT hash FROM manifests WHERE session_id=?1 AND final=0 ORDER BY created DESC, rowid DESC LIMIT ?2)`,
		sessionID, KeepLiveManifests); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, sessionID)
}

// ErrMissingBlob is returned when a manifest references a blob that was not uploaded.
var ErrMissingBlob = errors.New("missing blob")

// ErrSizeMismatch is returned when a manifest entry's size differs from its blob's real size.
var ErrSizeMismatch = errors.New("size does not match the blob")

// SetCursor records the streamer's position.
func (s *Store) SetCursor(ctx context.Context, sessionID string, c *Cursor) (*Session, error) {
	var cj any
	if c != nil {
		b, _ := json.Marshal(c)
		cj = string(b)
	}
	res, err := s.DB.ExecContext(ctx, `UPDATE sessions SET cursor=?, seq=seq+1, updated=? WHERE id=? AND ended IS NULL`, cj, s.unix(), sessionID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetSession(ctx, sessionID); err != nil {
			return nil, err
		}
		return nil, ErrEnded
	}
	return s.GetSession(ctx, sessionID)
}

// Touch marks a session as active without changing what viewers see (live typing counts as
// activity for the idle timeout, D193).
func (s *Store) Touch(ctx context.Context, sessionID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE sessions SET updated=? WHERE id=? AND ended IS NULL`, s.unix(), sessionID)
	return err
}

// EditorChanged records that the streamer's editor connected or left (D173): it bumps seq so
// waiting viewers wake, and on leaving (closed) forgets the last cursor so no viewer is shown a
// stale "streamer is here". It does not touch `updated`: presence is not activity, so the idle
// timeout still counts from the last push.
func (s *Store) EditorChanged(ctx context.Context, sessionID string, closed bool) (*Session, error) {
	q := `UPDATE sessions SET seq=seq+1 WHERE id=? AND ended IS NULL`
	if closed {
		q = `UPDATE sessions SET seq=seq+1, cursor=NULL WHERE id=? AND ended IS NULL`
	}
	res, err := s.DB.ExecContext(ctx, q, sessionID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := s.GetSession(ctx, sessionID); err != nil {
			return nil, err
		}
		return nil, ErrEnded
	}
	return s.GetSession(ctx, sessionID)
}

// Manifest returns the stored manifest bytes and owner. A manifest of a session that was
// taken down returns ErrTakenDown.
func (s *Store) Manifest(ctx context.Context, hash string) ([]byte, int64, error) {
	var b []byte
	var acct int64
	var down string
	err := s.DB.QueryRowContext(ctx, `SELECT m.bytes, m.account_id, COALESCE(s.taken_down,'') FROM manifests m
		LEFT JOIN sessions s ON s.id=m.session_id WHERE m.hash=?`, hash).Scan(&b, &acct, &down)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, ErrNotFound
	}
	if err == nil && down != "" {
		return nil, acct, ErrTakenDown
	}
	return b, acct, err
}

// ErrTakenDown is returned for content an operator removed.
var ErrTakenDown = errors.New("taken down by the operator")

// EndSession freezes a session: the current manifest is re-issued with `ended` set and stored as
// the final (immutable) snapshot. Ending twice returns the same final hash.
func (s *Store) EndSession(ctx context.Context, sessionID string) (*Session, error) {
	ss, err := s.GetSession(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	if ss.Ended != nil {
		return ss, nil
	}
	if ss.Throwaway {
		return nil, ErrThrowaway // never frozen: the caller deletes it (DeleteThrowaway)
	}
	now := s.now()
	m := &snapshot.Manifest{Version: snapshot.Version, Title: ss.Title, Started: snapshot.FormatTime(ss.Started)}
	if ss.Manifest != "" {
		var b []byte
		if err := s.DB.QueryRowContext(ctx, `SELECT bytes FROM manifests WHERE hash=?`, ss.Manifest).Scan(&b); err != nil {
			return nil, err
		}
		cur, err := snapshot.Decode(b, ss.Manifest)
		if err != nil {
			return nil, err
		}
		m.Files = cur.Files
	}
	m.Ended = snapshot.FormatTime(now)
	b, hash, err := m.Encode()
	if err != nil {
		return nil, err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO manifests(hash,account_id,session_id,bytes,files,size,final,created) VALUES(?,?,?,?,?,?,1,?)
		ON CONFLICT(hash) DO UPDATE SET final=1`, hash, ss.AccountID, sessionID, b, len(m.Files), m.TotalSize(), now.Unix()); err != nil {
		return nil, err
	}
	if err := insertManifestBlobs(ctx, tx, hash, m); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE sessions SET ended=?, final=?, manifest=?, seq=seq+1, updated=? WHERE id=? AND ended IS NULL`,
		now.Unix(), hash, hash, now.Unix(), sessionID); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM manifests WHERE session_id=? AND final=0`, sessionID); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.GetSession(ctx, sessionID)
}

// FinalSnapshot is a frozen snapshot row.
type FinalSnapshot struct {
	Hash      string
	SessionID string
	Title     string
	Files     int
	Size      int64
	Created   time.Time
	Excluded  []string
}

// ListFinal lists frozen snapshots, newest first (accountID 0 = all).
func (s *Store) ListFinal(ctx context.Context, accountID int64) ([]FinalSnapshot, error) {
	q := `SELECT m.hash, COALESCE(m.session_id,''), COALESCE(s.title,''), m.files, m.size, m.created, COALESCE(s.excluded,'[]')
		FROM manifests m LEFT JOIN sessions s ON s.id=m.session_id WHERE m.final=1`
	args := []any{}
	if accountID != 0 {
		q += ` AND m.account_id=?`
		args = append(args, accountID)
	}
	rows, err := s.DB.QueryContext(ctx, q+` ORDER BY m.created DESC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []FinalSnapshot
	for rows.Next() {
		var f FinalSnapshot
		var created int64
		var ex string
		if err := rows.Scan(&f.Hash, &f.SessionID, &f.Title, &f.Files, &f.Size, &created, &ex); err != nil {
			return nil, err
		}
		f.Created = time.Unix(created, 0)
		_ = json.Unmarshal([]byte(ex), &f.Excluded)
		out = append(out, f)
	}
	return out, rows.Err()
}

// EndIdle ends live sessions with no update for longer than idle. Returns the ended ids.
func (s *Store) EndIdle(ctx context.Context, idle time.Duration) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM sessions WHERE ended IS NULL AND throwaway=0 AND updated < ?`, s.now().Add(-idle).Unix())
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	for _, id := range ids {
		if _, err := s.EndSession(ctx, id); err != nil {
			return nil, err
		}
	}
	return ids, nil
}

// Meta reads a value from the meta table.
func (s *Store) Meta(ctx context.Context, k string) (string, error) {
	var v string
	err := s.DB.QueryRowContext(ctx, `SELECT v FROM meta WHERE k=?`, k).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

// SetMeta writes a value to the meta table.
func (s *Store) SetMeta(ctx context.Context, k, v string) error {
	_, err := s.DB.ExecContext(ctx, `INSERT INTO meta(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, k, v)
	return err
}
