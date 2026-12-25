package control

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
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
func (c *Control) QueryAudit(ctx context.Context, by Caller, f audit.Filter) ([]audit.Entry, error) {
	b, err := json.Marshal(f)
	if err != nil {
		return nil, err
	}
	var filter map[string]any
	if err := json.Unmarshal(b, &filter); err != nil {
		return nil, err
	}
	e, err := c.record(ctx, by, audit.Entry{Stream: f.Stream, Action: "audit.queried", Outcome: "succeeded",
		Target: audit.Target{Kind: "Audit", ID: f.Stream}, Details: map[string]any{"filter": filter}})
	if err != nil {
		return nil, err
	}
	f.Before = e.Sequence
	return audit.List(ctx, c.db, f)
}

// Transcript returns a run's conversation, after recording who read it.
func (c *Control) Transcript(ctx context.Context, by Caller, k spec.Key) ([]model.Message, error) {
	s, err := c.Get(ctx, k)
	if err != nil {
		return nil, err
	}
	e := s.Status.Run.entry("transcript.read", "succeeded")
	if _, err := c.record(ctx, by, e); err != nil {
		return nil, err
	}
	var conversation string
	err = c.db.QueryRow(ctx, `SELECT v.uid FROM conversations v JOIN tasks t ON t.uid = v.task_uid
		WHERE v.run_uid = $1 AND v.kind = 'task' ORDER BY t.position LIMIT 1`, s.UID).Scan(&conversation)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return c.Turns(ctx, conversation)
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
