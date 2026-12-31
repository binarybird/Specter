package db_test

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"specter.dev/specter/internal/db"
	"specter.dev/specter/internal/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

func TestMigrateTwice(t *testing.T) {
	pool := dbtest.New(t)
	count := func() (n int) {
		if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	if err := db.Migrate(context.Background(), dbtest.OwnerURL(pool)); err != nil {
		t.Fatal(err)
	}
	if before == 0 || count() != before {
		t.Errorf("migrations: %d, then %d", before, count())
	}
}

func TestAppRoleCannotChangeAudit(t *testing.T) {
	pool := dbtest.New(t)
	ctx := context.Background()
	var user string
	if err := pool.QueryRow(ctx, `SELECT session_user`).Scan(&user); err != nil || user != "specter_app" {
		t.Fatalf("connected as %s: %v", user, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO audit_entries (stream, sequence, id, operation, action, target_id, entry, time)
		VALUES ('s', nextval('audit_sequence'), gen_random_uuid(), 'o', 'a', 't', '{}', now())`); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{`UPDATE audit_entries SET action = 'b'`, `DELETE FROM audit_entries`, `TRUNCATE audit_entries`,
		`SELECT setval('audit_sequence', 1)`, `SET ROLE postgres`} {
		_, err := pool.Exec(ctx, q)
		var pg *pgconn.PgError
		if !errors.As(err, &pg) || pg.Code != "42501" {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestAuditSequenceNotCached(t *testing.T) {
	var n int
	err := dbtest.New(t).QueryRow(context.Background(),
		`SELECT cache_size FROM pg_sequences WHERE sequencename = 'audit_sequence'`).Scan(&n)
	if err != nil || n != 1 {
		t.Errorf("cache %d, %v", n, err)
	}
}

func TestPasswordRequired(t *testing.T) {
	if _, err := db.Open(context.Background(), "postgres://someone@127.0.0.1:1/x"); err == nil {
		t.Error("accepted a URL without a password")
	}
}

func TestEmbeddedGuards(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	u, stop, err := db.Embedded(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, u, `CREATE TABLE kept (n int)`)
	if _, _, err := db.Embedded(ctx, dir); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("a second server started on the same directory: %v", err)
	}
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	u, stop, err = db.Embedded(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	dbtest.Exec(t, u, `INSERT INTO kept VALUES (1)`) // the data survived
	if err := stop(); err != nil {
		t.Fatal(err)
	}

	// Data from another PostgreSQL version must never be wiped.
	version := filepath.Join(dir, "data", "PG_VERSION")
	if err := os.WriteFile(version, []byte("16\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := db.Embedded(ctx, dir); err == nil || !strings.Contains(err.Error(), "version 16") {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(version); err != nil {
		t.Error("the data was removed")
	}
}

// PostgreSQL logs failing statements, and creating the role holds a password.
func TestMigrateCausesNoErrors(t *testing.T) {
	pool := dbtest.New(t)
	u := dbtest.OwnerURL(pool)
	ctx := context.Background()
	stats := func() (commits, rollbacks int) {
		if err := pool.QueryRow(ctx, `SELECT xact_commit, xact_rollback FROM pg_stat_database WHERE datname = current_database()`).Scan(&commits, &rollbacks); err != nil {
			t.Fatal(err)
		}
		return
	}
	time.Sleep(200 * time.Millisecond) // counts arrive when a connection closes
	_, before := stats()
	for range 3 {
		if err := db.Migrate(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if _, after := stats(); after != before {
		t.Errorf("%d statements failed", after-before)
	}
}

// Another program may take a port between choosing and using it.
func TestPortTaken(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	number := taken.Addr().(*net.TCPAddr).Port
	choose, asked := db.FreePort, 0
	defer func() { db.FreePort = choose }()
	db.FreePort = func() (int, error) {
		if asked++; asked == 1 {
			return number, nil
		}
		return choose()
	}
	_, stop, err := db.Embedded(t.Context(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := stop(); err != nil {
		t.Error(err)
	}
	if asked != 2 {
		t.Errorf("chose %d ports", asked)
	}

	db.FreePort = func() (int, error) { return number, nil }
	if _, _, err := db.Embedded(t.Context(), t.TempDir()); err == nil {
		t.Error("it started on a taken port")
	}
}
