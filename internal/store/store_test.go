package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lcommit/codeshow/internal/snapshot"
)

// A phase-2 (schema v1) database is upgraded in place: blobs become account 1's, manifests are
// indexed, and the data still works.
func TestMigrateFromV1(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "codeshow.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	content := []byte("package main\n")
	sha := snapshot.Hash(content)
	m := &snapshot.Manifest{Version: snapshot.Version, Title: "old", Started: snapshot.FormatTime(time.Unix(1700000000, 0)),
		Files: []snapshot.File{{Path: "main.go", SHA256: sha, Size: int64(len(content))}}}
	b, hash, err := m.Encode()
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []struct {
		q    string
		args []any
	}{
		{`INSERT INTO accounts(id,name,role,created) VALUES(1,'admin','admin',1)`, nil},
		{`INSERT INTO sessions(id,account_id,title,started,updated,manifest) VALUES('aaaaaaaaaaaaaaaaaaaaaaaaaa',1,'old',1,1,?)`, []any{hash}},
		{`INSERT INTO manifests(hash,account_id,session_id,bytes,files,size,created) VALUES(?,1,'aaaaaaaaaaaaaaaaaaaaaaaaaa',?,1,13,1)`, []any{hash, b}},
		{`INSERT INTO blobs(hash,size,created) VALUES(?,13,1)`, []any{sha}},
	} {
		if _, err := db.Exec(q.q, q.args...); err != nil {
			t.Fatal(q.q, err)
		}
	}
	db.Close()

	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	if v, _ := st.Meta(ctx, "schema"); v != strconv.Itoa(SchemaVersion) {
		t.Fatalf("schema version %q", v)
	}
	if ok, _ := st.AccountHasBlob(ctx, 1, sha); !ok {
		t.Fatal("existing blob not owned by account 1 after migration")
	}
	var n int
	st.DB.QueryRow(`SELECT count(*) FROM manifest_blobs WHERE manifest=? AND sha=?`, hash, sha).Scan(&n)
	if n != 1 {
		t.Fatal("manifest blobs not indexed")
	}
	// GC keeps the referenced blob.
	if gs, err := st.GC(ctx, 0); err != nil || gs.Ownerships != 0 {
		t.Fatalf("gc after migration: %+v %v", gs, err)
	}
	// Re-opening is a no-op.
	st.Close()
	if st, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if a, err := st.GetAccount(ctx, 1); err != nil || a.Storage != 13 {
		t.Fatalf("account after reopen: %+v %v", a, err)
	}
}

func TestLoginTokenSingleUseUnderRace(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	tok, err := st.CreateLoginToken(ctx, "x@example.test", 0, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := st.ConsumeLoginToken(ctx, tok); err == nil {
				wins.Add(1)
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("token used %d times", wins.Load())
	}
	if st.ConsumeOAuthState(ctx, "never-issued") {
		t.Fatal("unknown OAuth state accepted")
	}
	s, _ := st.CreateOAuthState(ctx, time.Minute)
	if !st.ConsumeOAuthState(ctx, s) || st.ConsumeOAuthState(ctx, s) {
		t.Fatal("OAuth state not single-use")
	}
}

func TestBlobOwnershipIsPerAccount(t *testing.T) {
	st, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	st.EnsureAdmin(ctx)
	b, _ := st.CreateAccount(ctx, NewAccount{Name: "b"})
	data := []byte("x\n")
	sha := snapshot.Hash(data)
	if err := st.PutBlob(ctx, 1, sha, data); err != nil {
		t.Fatal(err)
	}
	if miss, _ := st.MissingBlobs(ctx, b.ID, []string{sha}); len(miss) != 1 {
		t.Fatal("account b is told it has a blob only account 1 uploaded")
	}
	if err := st.PutBlob(ctx, b.ID, sha, []byte("y\n")); err == nil {
		t.Fatal("blob with wrong content accepted")
	}
}
