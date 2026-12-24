package audit

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/db/dbtest"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

var ctx = context.Background()

func sample() Entry {
	return Entry{Stream: "demo", Actor: Actor{Kind: "user", ID: "u1", Name: "admin"}, Action: "object.applied",
		Outcome: "succeeded", Target: Target{Kind: "Role", ID: "r1", Name: "writer"},
		Context: Context{Request: "req-1", Run: "run-1"}, Operation: "op-1", Details: map[string]any{"revision": 1, "transaction": "op-1"}}
}

func add(t *testing.T, pool *pgxpool.Pool, e Entry) (out Entry) {
	t.Helper()
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) (err error) { out, err = Append(ctx, tx, e); return }); err != nil {
		t.Fatal(err)
	}
	return out
}

func list(t *testing.T, pool *pgxpool.Pool, f Filter) []Entry {
	t.Helper()
	f.Stream = "demo"
	es, err := List(ctx, pool, f)
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func TestHashRoundTrip(t *testing.T) {
	pool := dbtest.New(t)
	written := add(t, pool, sample())
	read := list(t, pool, Filter{})
	if len(read) != 1 || read[0].Hash == "" || read[0].Hash != written.Hash {
		t.Fatalf("wrote %+v, read %+v", written, read)
	}
	if h, err := ComputeHash(read[0]); err != nil || h != read[0].Hash {
		t.Errorf("hash %s, stored %s, %v", h, read[0].Hash, err)
	}
	read[0].Outcome = "failed"
	if h, _ := ComputeHash(read[0]); h == read[0].Hash {
		t.Error("a changed entry kept its hash")
	}
}

func TestRollbackLeavesNothing(t *testing.T) {
	pool := dbtest.New(t)
	tx, _ := pool.Begin(ctx)
	lost, err := Append(ctx, tx, sample())
	if err != nil {
		t.Fatal(err)
	}
	tx.Rollback(ctx)
	if es := list(t, pool, Filter{}); len(es) != 0 {
		t.Errorf("found %v", es)
	}
	if next := add(t, pool, sample()); next.Sequence <= lost.Sequence {
		t.Errorf("sequence %d after %d", next.Sequence, lost.Sequence)
	}
}

func TestSameOperationOnce(t *testing.T) {
	pool := dbtest.New(t)
	first := add(t, pool, sample())
	second := add(t, pool, sample())
	if second.ID != first.ID || len(list(t, pool, Filter{})) != 1 {
		t.Errorf("a retry added an entry: %+v", second)
	}
}

func TestRefusedEntries(t *testing.T) {
	pool := dbtest.New(t)
	for name, change := range map[string]func(*Entry){
		"unknown detail":  func(e *Entry) { e.Details = map[string]any{"password": 1} },
		"unknown action":  func(e *Entry) { e.Action = "object.eaten" },
		"unknown outcome": func(e *Entry) { e.Outcome = "fine" },
		"no operation":    func(e *Entry) { e.Operation = "" },
		"no actor":        func(e *Entry) { e.Actor = Actor{} },
		"large details":   func(e *Entry) { e.Details["transaction"] = strings.Repeat("x", 65<<10) },
	} {
		e := sample()
		change(&e)
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { _, err := Append(ctx, tx, e); return err })
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if es := list(t, pool, Filter{}); len(es) != 0 {
		t.Errorf("wrote %v", es)
	}
}

func TestWritersHoldSharedLock(t *testing.T) {
	pool := dbtest.New(t)
	free := func() (ok bool) {
		pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended('audit:demo', 0))`).Scan(&ok)
		})
		return ok
	}
	tx, _ := pool.Begin(ctx)
	if _, err := Append(ctx, tx, sample()); err != nil {
		t.Fatal(err)
	}
	if free() {
		t.Error("the stream could be closed while a writer was open")
	}
	tx.Commit(ctx)
	if !free() {
		t.Error("still locked after commit")
	}
}

func TestUnavailable(t *testing.T) {
	pool := dbtest.New(t)
	repair := dbtest.BreakAudit(t, pool)
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { _, err := Append(ctx, tx, sample()); return err })
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("got %v", err)
	}
	repair()
	add(t, pool, sample())
}

func TestFilters(t *testing.T) {
	pool := dbtest.New(t)
	a := add(t, pool, sample())
	b := sample()
	b.Operation, b.Action, b.Context.Run, b.Actor.Name, b.Details = "op-2", "run.created", "run-2", "bob", nil
	b = add(t, pool, b)
	for name, tt := range map[string]struct {
		f    Filter
		want string
	}{
		"run": {Filter{Run: "run-2"}, b.ID}, "action": {Filter{Action: "object.applied"}, a.ID},
		"actor": {Filter{Actor: "bob"}, b.ID}, "after": {Filter{After: a.Sequence}, b.ID},
		"id": {Filter{ID: a.ID}, a.ID}, "limit": {Filter{Limit: 1}, a.ID},
		"until": {Filter{Until: b.Time, Action: "object.applied"}, a.ID}, "since": {Filter{Since: b.Time}, b.ID},
	} {
		if es := list(t, pool, tt.f); len(es) != 1 || es[0].ID != tt.want {
			t.Errorf("%s: %+v", name, es)
		}
	}
	if es := list(t, pool, Filter{Outcome: "denied"}); len(es) != 0 {
		t.Errorf("outcome: %v", es)
	}
}
