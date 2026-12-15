package store

// Throwaway sessions: live while the stream runs, deleted (never frozen) when it ends. Keyed
// ones belong to a normal account; anonymous ones (no key, no sign-up) each get their own
// anonymous account (role "anon") so every existing per-account rule applies unchanged: blob
// ownership, the missing-blob answer, the "is this blob yours" manifest check and session
// isolation. A session-scoped push token (cs_tmp_…, stored hashed) is the only credential.
//
// Deletion is real and immediate: the session row (cursor included), its manifests, the
// token, the anonymous account and its blob ownership go in one transaction, then blob files
// that no account owns any more are removed from disk. Blob files are shared between accounts
// (content-addressed); account_blobs is the reference count, so a file another session or
// snapshot still uses is never removed, and a file only the throwaway session used never
// outlives it.

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// RoleAnon is the role of the per-session account behind an anonymous throwaway session.
const RoleAnon = "anon"

// TempPrefix is the recognisable prefix of anonymous throwaway push tokens.
const TempPrefix = "cs_tmp_"

// ScopeThrowaway is the only scope of a cs_tmp_ token: push to its own session.
const ScopeThrowaway = "throwaway"

// ErrThrowaway is returned when an operation that would keep data (freezing) is asked of a
// throwaway session.
var ErrThrowaway = errors.New("throwaway sessions are deleted, not frozen")

// ErrThrowawayEnded is returned for a cs_tmp_ token whose session no longer exists.
var ErrThrowawayEnded = errors.New("this throwaway session has ended")

// reportSessionID extracts a live session id from a report target (a link or a bare id).
func reportSessionID(target string) string {
	t := strings.TrimSpace(strings.ToLower(target))
	if i := strings.LastIndex(t, "#"); i >= 0 {
		t = t[i+1:]
	}
	return strings.TrimPrefix(t, "live=")
}

// CreateAnonSession creates an anonymous throwaway session: an anonymous account, the session
// and its push token, plus a record of the (hashed) client address for the per-address limits.
// Returns the session and the token (shown once; only its sha256 is stored).
func (s *Store) CreateAnonSession(ctx context.Context, title, ipHash string) (*Session, string, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", err
	}
	defer tx.Rollback()
	now := s.now()
	res, err := tx.ExecContext(ctx, `INSERT INTO accounts(name,role,created) VALUES('anonymous',?,?)`, RoleAnon, now.Unix())
	if err != nil {
		return nil, "", err
	}
	acct, _ := res.LastInsertId()
	ss := &Session{ID: RandomID(16), AccountID: acct, Title: title, Started: now, Updated: now, Throwaway: true, Anonymous: true}
	if _, err := tx.ExecContext(ctx, `INSERT INTO sessions(id,account_id,title,started,updated,throwaway) VALUES(?,?,?,?,?,1)`,
		ss.ID, acct, title, now.Unix(), now.Unix()); err != nil {
		return nil, "", err
	}
	token := TempPrefix + RandomID(32) // 256 bits
	if _, err := tx.ExecContext(ctx, `INSERT INTO anon_tokens(hash,session_id,account_id,created) VALUES(?,?,?,?)`,
		HashKey(token), ss.ID, acct, now.Unix()); err != nil {
		return nil, "", err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO anon_creations(ip_hash,session_id,created) VALUES(?,?,?)`, ipHash, ss.ID, now.Unix()); err != nil {
		return nil, "", err
	}
	return ss, token, tx.Commit()
}

// AuthenticateTemp checks a cs_tmp_ token. The returned Key is synthetic: its only scope is
// ScopeThrowaway and SessionID names the one session it may push to. Lookup is by sha256 and
// the stored hash is compared in constant time.
func (s *Store) AuthenticateTemp(ctx context.Context, token string) (*Key, error) {
	if !strings.HasPrefix(token, TempPrefix) || len(token) > 200 {
		return nil, ErrUnauthorized
	}
	h := HashKey(token)
	var stored, session string
	var acct int64
	err := s.DB.QueryRowContext(ctx, `SELECT hash, session_id, account_id FROM anon_tokens WHERE hash=?`, h).Scan(&stored, &session, &acct)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrThrowawayEnded
	}
	if err != nil {
		return nil, err
	}
	if !constantTimeEqual(stored, h) {
		return nil, ErrThrowawayEnded
	}
	return &Key{AccountID: acct, Name: "throwaway", Prefix: TempPrefix, Scopes: []string{ScopeThrowaway}, SessionID: session}, nil
}

// ErrNotExpired is returned by DeleteExpiredThrowaway when the session pushed again after the
// reaper listed it (the push won the race; it lives on).
var ErrNotExpired = errors.New("throwaway session is not expired")

// DeleteThrowaway deletes a throwaway session now: its row (cursor included), manifests, token,
// and for an anonymous session its account and blob ownership; for a keyed one, the account's
// ownership of blobs the session showed that no other manifest of that account references.
// Then blob files no account owns are removed from disk. Deleting a session that is already
// gone is ErrNotFound.
func (s *Store) DeleteThrowaway(ctx context.Context, id string) error {
	return s.deleteThrowaway(ctx, id, nil)
}

// DeleteExpiredThrowaway is DeleteThrowaway for the reaper: inside the deleting transaction it
// checks again that the session is still idle longer than idle or older than maxAge
// (ErrNotExpired otherwise), so a push that lands after the reaper listed it keeps it alive.
func (s *Store) DeleteExpiredThrowaway(ctx context.Context, id string, idle, maxAge time.Duration) error {
	return s.deleteThrowaway(ctx, id, func(ss *Session) bool {
		now := s.now()
		if ss.Expires != nil && ss.Expires.Unix() < now.Unix() {
			return true // a Discord session's own lifetime (session_ttl)
		}
		return (idle > 0 && ss.Updated.Unix() < now.Add(-idle).Unix()) ||
			(maxAge > 0 && ss.Expires == nil && ss.Started.Unix() < now.Add(-maxAge).Unix())
	})
}

func (s *Store) deleteThrowaway(ctx context.Context, id string, expired func(*Session) bool) error {
	tx, err := s.DB.BeginTx(ctx, nil) // _txlock=immediate: no push can land between check and delete
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ss, err := scanSession(tx.QueryRowContext(ctx, `SELECT `+sessCols+` FROM sessions WHERE id=?`, id))
	if err != nil {
		return err
	}
	if !ss.Throwaway {
		return errors.New("not a throwaway session")
	}
	if expired != nil && !expired(ss) {
		return ErrNotExpired
	}
	now := s.unix()
	// A manifest row another session shows too (byte-identical manifests) goes to that session
	// instead of being deleted under it (D91).
	if err := handOffShared(ctx, tx, id, `?2=?2`, now, 0); err != nil {
		return err
	}
	if ss.Anonymous {
		// The account is this session's alone: deleting it cascades to the session,
		// manifests (and their blob lists), the token and every blob ownership row.
		res, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE id=? AND role=?`, ss.AccountID, RoleAnon)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNotFound
		}
	} else {
		// Every blob the session showed: its current manifests and the ones pruned meanwhile.
		var shas []string
		rows, err := tx.QueryContext(ctx, `SELECT sha FROM throwaway_blobs WHERE session_id=?1 UNION
			SELECT mb.sha FROM manifest_blobs mb JOIN manifests m ON m.hash=mb.manifest WHERE m.session_id=?1`, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sha string
			if err := rows.Scan(&sha); err != nil {
				rows.Close()
				return err
			}
			shas = append(shas, sha)
		}
		rows.Close()
		res, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE id=?`, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrNotFound
		}
		// The account keeps owning blobs its other manifests (other sessions, snapshots) use.
		for _, sha := range shas {
			if _, err := tx.ExecContext(ctx, `DELETE FROM account_blobs WHERE account_id=?1 AND sha=?2 AND NOT EXISTS (
				SELECT 1 FROM manifest_blobs mb JOIN manifests m ON m.hash=mb.manifest WHERE mb.sha=?2 AND m.account_id=?1)`,
				ss.AccountID, sha); err != nil {
				return err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if !ss.Anonymous {
		// Blobs of this session that never reached a manifest, or a push racing the delete:
		// PruneThrowaway sweeps the account's unreferenced ownership for a while (D92).
		s.pruneMu.Lock()
		if s.prune == nil {
			s.prune = map[int64]time.Time{}
		}
		s.prune[ss.AccountID] = s.now().Add(keyedPruneGrace + time.Minute)
		s.pruneMu.Unlock()
	}
	if _, _, err := s.RemoveOrphanBlobs(ctx); err != nil {
		return err
	}
	if err := s.BumpEpoch(ctx); err != nil {
		return err
	}
	// secure_delete overwrote the rows in the database pages; the write-ahead log still holds
	// the old page images until a checkpoint copies the pages back and truncates it.
	_, _ = s.DB.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	return nil
}

// keyedPruneGrace: after a keyed throwaway session is deleted, its account's blob ownership
// that no manifest references is dropped once it is this old (younger ones may be another live
// session's upload whose manifest is on its way, as for the dashboard's GC).
const keyedPruneGrace = 5 * time.Minute

// handOffShared gives manifest rows of session id (those matching where, an SQL condition on
// manifests with ?1 = id and ?2 = arg) that another session currently shows to that session
// (a permanent one first), so deleting or pruning them never removes another session's data.
func handOffShared(ctx context.Context, tx *sql.Tx, id, where string, now int64, arg any) error {
	rows, err := tx.QueryContext(ctx, `SELECT m.hash, (SELECT o.id FROM sessions o WHERE (o.manifest=m.hash OR o.final=m.hash) AND o.id<>?1
		ORDER BY o.throwaway, o.started LIMIT 1) FROM manifests m WHERE m.session_id=?1 AND (`+where+`)`, id, arg)
	if err != nil {
		return err
	}
	type pair struct{ hash, to string }
	var moves []pair
	for rows.Next() {
		var h string
		var to sql.NullString
		if err := rows.Scan(&h, &to); err != nil {
			rows.Close()
			return err
		}
		if to.Valid {
			moves = append(moves, pair{h, to.String})
		}
	}
	rows.Close()
	for _, m := range moves {
		if err := adoptManifest(ctx, tx, m.hash, m.to, now); err != nil {
			return err
		}
	}
	return nil
}

// adoptManifest makes session to (and its account) the owner of manifest row hash, and makes
// its account own the manifest's blobs (it did when it set the manifest; a GC may have dropped
// that ownership since, because the row named the other account).
func adoptManifest(ctx context.Context, tx *sql.Tx, hash, to string, now int64) error {
	if _, err := tx.ExecContext(ctx, `UPDATE manifests SET session_id=?1, account_id=(SELECT account_id FROM sessions WHERE id=?1) WHERE hash=?2`, to, hash); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO account_blobs(account_id,sha,size,created)
		SELECT (SELECT account_id FROM sessions WHERE id=?1), mb.sha, b.size, ?3 FROM manifest_blobs mb JOIN blobs b ON b.hash=mb.sha WHERE mb.manifest=?2`,
		to, hash, now)
	return err
}

// RemoveOrphanBlobs deletes blob files (and rows) that no account owns. Safe at any time: a
// blob being stored is owned before its file is written (PutBlob, under the same lock).
func (s *Store) RemoveOrphanBlobs(ctx context.Context) (files int, bytes int64, err error) {
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	rows, err := s.DB.QueryContext(ctx, `SELECT hash, size FROM blobs WHERE NOT EXISTS (SELECT 1 FROM account_blobs ab WHERE ab.sha=blobs.hash)`)
	if err != nil {
		return 0, 0, err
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
			return 0, 0, err
		}
		orphans = append(orphans, o)
	}
	rows.Close()
	for _, o := range orphans {
		res, err := s.DB.ExecContext(ctx, `DELETE FROM blobs WHERE hash=? AND NOT EXISTS (SELECT 1 FROM account_blobs WHERE sha=?)`, o.sha, o.sha)
		if err != nil {
			return files, bytes, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			if p, err := s.blobPath(o.sha); err == nil {
				if err := os.Remove(p); err != nil && !errors.Is(err, os.ErrNotExist) {
					return files, bytes, err
				}
				_ = os.Remove(filepath.Dir(p)) // the <aa>/ folder, if now empty
			}
			files++
			bytes += o.size
		}
	}
	return files, bytes, nil
}

// ExpiredThrowaway lists throwaway sessions idle for longer than idle (no push) or older than
// maxAge (0 = no limit). It reads only the database, so expiry survives restarts.
func (s *Store) ExpiredThrowaway(ctx context.Context, idle, maxAge time.Duration) ([]string, error) {
	now := s.now()
	idleCut, ageCut := int64(-1), int64(-1)
	if idle > 0 {
		idleCut = now.Add(-idle).Unix()
	}
	if maxAge > 0 {
		ageCut = now.Add(-maxAge).Unix()
	}
	// A session with its own expiry (Discord: session_ttl) uses it instead of maxAge.
	rows, err := s.DB.QueryContext(ctx, `SELECT id FROM sessions WHERE throwaway=1 AND (updated < ?1 OR
		(expires IS NULL AND started < ?2) OR (expires IS NOT NULL AND expires < ?3))`, idleCut, ageCut, now.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ThrowawayUsage is what the anonymous-session limits look at.
type ThrowawayUsage struct {
	AnonSessions int   // live anonymous and Discord sessions, whole server
	AnonBytes    int64 // bytes of blobs owned by anonymous and Discord accounts
	IPHour       int   // sessions this address created in the last hour
	IPLive       int   // live anonymous sessions this address created
}

// ThrowawayUsageFor reports the current usage, for one hashed client address.
func (s *Store) ThrowawayUsageFor(ctx context.Context, ipHash string) (ThrowawayUsage, error) {
	var u ThrowawayUsage
	err := s.DB.QueryRowContext(ctx, `SELECT
		(SELECT count(*) FROM sessions s JOIN accounts a ON a.id=s.account_id WHERE a.role IN ('anon','discord') AND s.throwaway=1),
		(SELECT COALESCE(sum(ab.size),0) FROM account_blobs ab JOIN accounts a ON a.id=ab.account_id WHERE a.role IN ('anon','discord')),
		(SELECT count(*) FROM anon_creations WHERE ip_hash=?1 AND created >= ?2),
		(SELECT count(*) FROM anon_creations WHERE ip_hash=?1 AND session_id IS NOT NULL)`,
		ipHash, s.now().Add(-time.Hour).Unix()).Scan(&u.AnonSessions, &u.AnonBytes, &u.IPHour, &u.IPLive)
	return u, err
}

// AnonBytes is the bytes of blobs owned by anonymous and Discord accounts (the server-wide cap
// on content from people without a key).
func (s *Store) AnonBytes(ctx context.Context) (int64, error) {
	var n int64
	err := s.DB.QueryRowContext(ctx, `SELECT COALESCE(sum(ab.size),0) FROM account_blobs ab JOIN accounts a ON a.id=ab.account_id WHERE a.role IN ('anon','discord')`).Scan(&n)
	return n, err
}

// PruneThrowaway forgets hashed client addresses older than an hour (the limits no longer need
// them) and, for anonymous accounts, blob ownership no manifest uses after grace (old versions
// of saved files), so a long stream does not fill its storage cap with superseded versions.
func (s *Store) PruneThrowaway(ctx context.Context, grace time.Duration) error {
	// A live session's record stays while it lives (the concurrent-per-address limit).
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM anon_creations WHERE created < ? AND session_id IS NULL`, s.now().Add(-time.Hour).Unix()); err != nil {
		return err
	}
	if _, err := s.DB.ExecContext(ctx, `DELETE FROM account_blobs WHERE created < ? AND account_id IN (SELECT id FROM accounts WHERE role IN ('anon','discord')) AND NOT EXISTS (
		SELECT 1 FROM manifest_blobs mb JOIN manifests m ON m.hash=mb.manifest
		WHERE mb.sha=account_blobs.sha AND m.account_id=account_blobs.account_id)`, s.now().Add(-grace).Unix()); err != nil {
		return err
	}
	// Accounts whose keyed throwaway session was deleted recently (see deleteThrowaway).
	s.pruneMu.Lock()
	var accts []int64
	for a, until := range s.prune {
		accts = append(accts, a)
		if s.now().After(until) {
			delete(s.prune, a) // this pass is its last
		}
	}
	s.pruneMu.Unlock()
	for _, a := range accts {
		if _, err := s.DB.ExecContext(ctx, `DELETE FROM account_blobs WHERE account_id=? AND created < ? AND NOT EXISTS (
			SELECT 1 FROM manifest_blobs mb JOIN manifests m ON m.hash=mb.manifest
			WHERE mb.sha=account_blobs.sha AND m.account_id=account_blobs.account_id)`, a, s.now().Add(-keyedPruneGrace).Unix()); err != nil {
			return err
		}
	}
	_, _, err := s.RemoveOrphanBlobs(ctx)
	return err
}

// ThrowawayInfo is one throwaway session for the admin listing.
type ThrowawayInfo struct {
	Session
	Files   int
	Bytes   int64
	Account string // owner's name ("anonymous" for anonymous sessions)
}

// ListThrowaway lists live throwaway sessions, newest first.
func (s *Store) ListThrowaway(ctx context.Context) ([]ThrowawayInfo, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT `+sessCols+`, COALESCE((SELECT files FROM manifests WHERE hash=sessions.manifest),0),
		COALESCE((SELECT size FROM manifests WHERE hash=sessions.manifest),0), (SELECT name FROM accounts WHERE id=sessions.account_id)
		FROM sessions WHERE throwaway=1 ORDER BY started DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ThrowawayInfo
	for rows.Next() {
		var t ThrowawayInfo
		var extra struct {
			files int
			bytes int64
			name  sql.NullString
		}
		ss, err := scanSession(scanExtra{rows, []any{&extra.files, &extra.bytes, &extra.name}})
		if err != nil {
			return nil, err
		}
		t.Session, t.Files, t.Bytes, t.Account = *ss, extra.files, extra.bytes, extra.name.String
		out = append(out, t)
	}
	return out, rows.Err()
}

// scanExtra appends destinations to a session scan (extra columns after sessCols).
type scanExtra struct {
	sc    interface{ Scan(...any) error }
	extra []any
}

func (x scanExtra) Scan(dst ...any) error { return x.sc.Scan(append(dst, x.extra...)...) }

// ManifestThrowaway reports whether a manifest belongs to a throwaway session (its responses
// must not be cached).
func (s *Store) ManifestThrowaway(ctx context.Context, hash string) bool {
	var t int
	_ = s.DB.QueryRowContext(ctx, `SELECT COALESCE(s.throwaway,0) FROM manifests m JOIN sessions s ON s.id=m.session_id WHERE m.hash=?`, hash).Scan(&t)
	return t == 1
}

// HashIP turns a client address into a keyed hash (HMAC-SHA256 with a random per-server
// secret kept in the database), so the stored value cannot be reversed by trying every IPv4
// address without the secret.
func (s *Store) HashIP(ctx context.Context, ip string) (string, error) {
	secret, err := s.Meta(ctx, "ip_secret")
	if errors.Is(err, ErrNotFound) {
		if _, err := s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO meta(k,v) VALUES('ip_secret',?)`, RandomID(32)); err != nil {
			return "", err
		}
		secret, err = s.Meta(ctx, "ip_secret")
	}
	if err != nil {
		return "", err
	}
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(ip))
	return hex.EncodeToString(m.Sum(nil)), nil
}
