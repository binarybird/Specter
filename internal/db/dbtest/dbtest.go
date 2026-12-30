// Package dbtest gives each test its own database on one server per test binary.
package dbtest

import (
	"context"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/db"
)

var (
	serverURL string
	number    atomic.Int64
)

// Main runs a package's tests with a server. Call it from TestMain.
func Main(m *testing.M) int {
	dir, err := os.MkdirTemp("", "specter-db-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	u, stop, err := db.Embedded(context.Background(), dir)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer stop()
	serverURL = u
	return m.Run()
}

// New returns a migrated, empty database, connected as the application.
func New(t *testing.T) *pgxpool.Pool { return Upgraded(t, "", "") }

// Upgraded returns a database that had only the migrations up to the named one
// when it was filled, and has them all now.
func Upgraded(t *testing.T, last, fill string) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	name := fmt.Sprintf("test%d", number.Add(1))
	Exec(t, serverURL, "CREATE DATABASE "+name)
	u := withDatabase(name)
	if last != "" {
		if err := db.MigrateTo(ctx, u, last); err != nil {
			t.Fatal(err)
		}
		Exec(t, u, fill)
	}
	if err := db.Migrate(ctx, u); err != nil {
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, u)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func withDatabase(name string) string {
	u, _ := url.Parse(serverURL)
	u.Path = "/" + name
	q := u.Query()
	q.Set("pool_max_conns", "5") // tests run in parallel against one server
	u.RawQuery = q.Encode()
	return u.String()
}

// OwnerURL connects to a test's database as its owner.
func OwnerURL(pool *pgxpool.Pool) string { return withDatabase(pool.Config().ConnConfig.Database) }

func Exec(t *testing.T, url, sql string) {
	t.Helper()
	c, err := pgxpool.ParseConfig(url) // it understands pool_max_conns
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.ConnectConfig(context.Background(), c.ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

// BreakAudit makes every audit insert fail until the returned function is called.
func BreakAudit(t *testing.T, pool *pgxpool.Pool) (repair func()) {
	t.Helper()
	Exec(t, OwnerURL(pool), "REVOKE INSERT ON audit_entries FROM specter_app")
	return func() { Exec(t, OwnerURL(pool), "GRANT INSERT ON audit_entries TO specter_app") }
}

// Holding lists the columns of all tables that hold a text, whether as text or
// as bytes.
func Holding(t *testing.T, pool *pgxpool.Pool, text string) []string {
	t.Helper()
	ctx := context.Background()
	rows, err := pool.Query(ctx, `SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	columns, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct{ Table, Column string }])
	if err != nil || len(columns) < 50 {
		t.Fatalf("found %d columns: %v", len(columns), err)
	}
	var found []string
	for _, c := range columns {
		var yes bool
		column := pgx.Identifier{c.Column}.Sanitize()
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT FROM `+pgx.Identifier{c.Table}.Sanitize()+` WHERE strpos(`+column+`::text, $1) > 0 OR strpos(`+column+`::text, $2) > 0)`,
			text, hex.EncodeToString([]byte(text))).Scan(&yes); err != nil {
			t.Fatal(err)
		}
		if yes {
			found = append(found, c.Table+"."+c.Column)
		}
	}
	return found
}
