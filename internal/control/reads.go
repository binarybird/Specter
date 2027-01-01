package control

import (
	"context"
	"encoding/json"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter/internal/audit"
)

// record writes one entry that belongs to no other change.
func (c *Control) record(ctx context.Context, by Caller, e audit.Entry) (out audit.Entry, err error) {
	e.Actor, e.Operation, e.Context.Request = by.Actor, uuid.NewString(), by.RequestID
	err = pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) (err error) {
		out, err = audit.Append(ctx, tx, e)
		return err
	})
	return out, wrap(err)
}

// QueryAudit reads the audit log. The read is recorded first, and is not part
// of its own result.
func (c *Control) QueryAudit(ctx context.Context, by Caller, f audit.Filter) (all []audit.Entry, more bool, err error) {
	b, err := json.Marshal(f)
	if err != nil {
		return nil, false, err
	}
	var filter map[string]any
	if err := json.Unmarshal(b, &filter); err != nil {
		return nil, false, err
	}
	e, err := c.record(ctx, by, audit.Entry{Stream: f.Stream, Action: "audit.queried", Outcome: "succeeded",
		Target: audit.Target{Kind: "Audit", ID: f.Stream}, Details: map[string]any{"filter": filter}})
	if err != nil {
		return nil, false, err
	}
	f.Before = e.Sequence
	most := f.Limit
	if most <= 0 {
		most = audit.Page
	}
	f.Limit = most + 1
	all, err = audit.List(ctx, c.db, f)
	all, more = firstOf(all, most)
	return all, more, err
}

// firstOf keeps a page of a list, and says whether there was more.
func firstOf[T any](all []T, most int) ([]T, bool) {
	return all[:min(len(all), most)], len(all) > most
}

// RecordAccess notes a token's creation or a failed sign-in.
func (c *Control) RecordAccess(ctx context.Context, by Caller, action string) error {
	outcome := "succeeded"
	if action == "auth.failed" {
		outcome = "denied"
	}
	_, err := c.record(ctx, by, audit.Entry{Stream: audit.Cluster, Action: action, Outcome: outcome,
		Target: audit.Target{Kind: "Token", ID: "admin", Name: "admin"}})
	return err
}
