package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrUnavailable means an entry could not be written, so the action it records
// must not happen.
var ErrUnavailable = errors.New("AuditUnavailable: the audit log cannot be written")

// Append writes an entry in the transaction that makes the change it records.
// If the same operation already recorded this action, the first entry is returned.
//
// The shared lock comes before the sequence number, so that a checkpoint can
// close a range by taking the lock exclusively.
func Append(ctx context.Context, tx pgx.Tx, e Entry) (Entry, error) {
	if err := check(e); err != nil {
		return Entry{}, err
	}
	failed := func(err error) (Entry, error) { return Entry{}, fmt.Errorf("%w: %w", ErrUnavailable, err) }
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared(hashtextextended('audit:' || $1, 0))`, e.Stream); err != nil {
		return failed(err)
	}
	if err := tx.QueryRow(ctx, `SELECT nextval('audit_sequence')`).Scan(&e.Sequence); err != nil {
		return failed(err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return failed(err)
	}
	e.Schema, e.ID, e.Time = Schema, id.String(), time.Now().UTC().Truncate(time.Microsecond)
	if e.Hash, err = ComputeHash(e); err != nil {
		return Entry{}, err
	}
	b, err := canonical(e)
	if err != nil {
		return Entry{}, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO audit_entries
		(stream, sequence, id, operation, action, target_id, entry, time, actor, outcome, run, task)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12) ON CONFLICT (operation, action, target_id) DO NOTHING`,
		e.Stream, e.Sequence, e.ID, e.Operation, e.Action, e.Target.ID, string(b), e.Time,
		e.Actor.Name, e.Outcome, e.Context.Run, e.Context.Task)
	if err != nil {
		return failed(err)
	}
	if tag.RowsAffected() == 1 {
		return e, nil
	}
	var first string
	if err := tx.QueryRow(ctx, `SELECT entry FROM audit_entries WHERE operation = $1 AND action = $2 AND target_id = $3`,
		e.Operation, e.Action, e.Target.ID).Scan(&first); err != nil {
		return failed(err)
	}
	var out Entry
	return out, json.Unmarshal([]byte(first), &out)
}

// Filter selects entries. Empty fields match everything.
type Filter struct {
	Stream  string    `json:"-"`
	ID      string    `json:"id,omitempty"`
	Run     string    `json:"run,omitempty"`
	Task    string    `json:"task,omitempty"`
	Action  string    `json:"action,omitempty"`
	Actor   string    `json:"actor,omitempty"`
	Outcome string    `json:"outcome,omitempty"`
	Since   time.Time `json:"since,omitzero"`
	Until   time.Time `json:"until,omitzero"` // exclusive
	After   int64     `json:"after,omitempty"`
	Before  int64     `json:"-"`               // sequence numbers below this one
	Limit   int       `json:"limit,omitempty"` // Page by default
}

// Page is the most entries that people get at once.
const Page = 500

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

var _ querier = (*pgxpool.Pool)(nil)

// List returns entries in log order.
func List(ctx context.Context, db querier, f Filter) ([]Entry, error) {
	if f.Limit <= 0 {
		f.Limit = Page
	}
	null := func(t time.Time) *time.Time {
		if t.IsZero() {
			return nil
		}
		return &t
	}
	rows, err := db.Query(ctx, `SELECT entry FROM audit_entries WHERE stream = $1
		AND ($2 = '' OR id::text = $2) AND ($3 = '' OR run = $3) AND ($4 = '' OR task = $4)
		AND ($5 = '' OR action = $5) AND ($6 = '' OR actor = $6) AND ($7 = '' OR outcome = $7)
		AND ($8::timestamptz IS NULL OR time >= $8) AND ($9::timestamptz IS NULL OR time < $9)
		AND sequence > $10 AND ($12 = 0 OR sequence < $12) ORDER BY sequence LIMIT $11`,
		f.Stream, f.ID, f.Run, f.Task, f.Action, f.Actor, f.Outcome, null(f.Since), null(f.Until), f.After, f.Limit, f.Before)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (e Entry, err error) {
		var s string
		if err = row.Scan(&s); err == nil {
			err = json.Unmarshal([]byte(s), &e)
		}
		return e, err
	})
}
