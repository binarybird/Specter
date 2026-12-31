package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

const (
	deadLettersKept = 14 * 24 * time.Hour
	maxDeadLetters  = 500
	resent          = "resent"
	discarded       = "discarded"
)

// DeadLetter is a message that was accepted and then failed.
type DeadLetter struct {
	Run      string    `json:"run"`
	ID       string    `json:"id"` // as agents see it, such as m12
	From     string    `json:"from"`
	To       string    `json:"to"`
	Kind     string    `json:"kind"`
	Type     string    `json:"type"`
	Reason   string    `json:"reason"`
	At       time.Time `json:"at"`
	Until    time.Time `json:"until"`              // when it leaves the list
	ClosedBy string    `json:"closedBy,omitempty"` // resent or discarded

	Text string          `json:"text,omitempty"` // left out of lists
	Data json.RawMessage `json:"data,omitempty"`

	uid, fromUID, toUID, source, thread string
	fromMember, toMember                string
	fromIdx, depth                      int
}

// deadLetters finds those that are still kept, oldest first.
func deadLetters(ctx context.Context, q queryer, where string, args ...any) ([]DeadLetter, error) {
	rows, err := q.Query(ctx, `SELECT * FROM (SELECT i.number, o.name, f.member, f.idx, a.member, a.idx, i.kind, i.type, i.reason, i.dead_at, i.closed_by, i.body,
			i.id, f.uid, a.uid, i.from_conversation, i.thread, i.depth
		FROM inbox i JOIN objects o ON o.uid = i.run_uid JOIN agents f ON f.uid = i.from_agent JOIN agents a ON a.uid = i.to_agent
		WHERE i.state = 'dead' AND i.dead_at > now() - $1::interval AND `+where+` ORDER BY i.dead_at DESC, i.number DESC LIMIT $2) newest ORDER BY dead_at, number`,
		append([]any{deadLettersKept, maxDeadLetters}, args...)...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (d DeadLetter, err error) {
		var number int64
		var toIdx int
		var b body
		err = row.Scan(&number, &d.Run, &d.fromMember, &d.fromIdx, &d.toMember, &toIdx, &d.Kind, &d.Type, &d.Reason, &d.At, &d.ClosedBy, &b,
			&d.uid, &d.fromUID, &d.toUID, &d.source, &d.thread, &d.depth)
		d.ID, d.Until = fmt.Sprintf("m%d", number), d.At.Add(deadLettersKept)
		d.From, d.To = address(d.Run, d.fromMember, d.fromIdx), address(d.Run, d.toMember, toIdx)
		d.Text, d.Data = b.Text, b.Data
		return d, err
	})
}

// DeadLetters lists a project's, or those of one run, without their content.
func (c *Control) DeadLetters(ctx context.Context, project, run string) ([]DeadLetter, error) {
	all, err := deadLetters(ctx, c.db, `o.project = $3 AND ($4 = '' OR o.name = $4)`, project, run)
	for i := range all {
		all[i].Text, all[i].Data = "", nil
	}
	return all, err
}

func deadLetter(ctx context.Context, q queryer, run Run, number int64) (DeadLetter, error) {
	all, err := deadLetters(ctx, q, `i.run_uid = $3 AND i.number = $4`, run.UID, number)
	if err == nil && len(all) == 0 {
		err = refuse("NotFound", "%s has no dead letter m%d", run.Name, number)
	}
	if err != nil {
		return DeadLetter{}, err
	}
	return all[0], nil
}

func (d DeadLetter) entry(run Run, action, id string) audit.Entry {
	e := run.entry(action, "succeeded")
	e.Target = audit.Target{Kind: "Message", ID: id, Name: d.Run + "/" + d.ID}
	return e
}

// DeadLetter returns one with its content, after recording who read it.
func (c *Control) DeadLetter(ctx context.Context, by Caller, k spec.Key, number int64) (DeadLetter, error) {
	s, err := c.Get(ctx, k)
	if err != nil {
		return DeadLetter{}, err
	}
	r, ok := s.Status.(*RunStatus)
	if !ok {
		return DeadLetter{}, errors.New("the run has no status")
	}
	d, err := deadLetter(ctx, c.db, r.Run, number)
	if err != nil {
		return DeadLetter{}, err
	}
	if _, err := c.record(ctx, by, d.entry(r.Run, "message.read", d.uid)); err != nil {
		return DeadLetter{}, err
	}
	return d, nil
}

// closing changes a dead letter that nobody has dealt with, on a user's behalf.
func closing[T any](ctx context.Context, c *Control, by Caller, k spec.Key, number int64, how string, request any, fn func(*write, Run, DeadLetter) (T, error)) (T, error) {
	return change(ctx, c, by, how, []any{k, number, request}, false, func(w *write) (T, error) {
		var none T
		if err := lockProject(ctx, w, k.Project); err != nil {
			return none, err
		}
		s, err := get(ctx, w, k)
		if err != nil {
			return none, err
		}
		run, err := w.lockRun(ctx, s.UID)
		if err != nil {
			return none, err
		}
		d, err := deadLetter(ctx, w, run, number)
		if err != nil {
			return none, err
		}
		if d.ClosedBy != "" {
			return none, refuse("InvalidRequest", "%s/%s was %s already", d.Run, d.ID, d.ClosedBy)
		}
		out, err := fn(w, run, d)
		if err != nil {
			return none, err
		}
		_, err = w.Exec(ctx, `UPDATE inbox SET closed_by = $2 WHERE id = $1`, d.uid, how)
		return out, err
	})
}

// DiscardMessage marks a dead letter as dealt with.
func (c *Control) DiscardMessage(ctx context.Context, by Caller, k spec.Key, number int64) error {
	_, err := closing(ctx, c, by, k, number, discarded, nil, func(w *write, run Run, d DeadLetter) (struct{}, error) {
		return struct{}{}, w.audit(ctx, d.entry(run, "message.discarded", d.uid))
	})
	return err
}

// ResendMessage sends a dead letter again as a new message from the same agent.
// The run's rules and loop limits hold, but no rate, because a user decided. If
// the agent that was to get it has failed, another of its member does.
func (c *Control) ResendMessage(ctx context.Context, by Caller, k spec.Key, number int64, deadline time.Duration) (Accepted, error) {
	return closing(ctx, c, by, k, number, resent, deadline, func(w *write, run Run, d DeadLetter) (out Accepted, err error) {
		if ended(run.Phase) {
			return out, refuse("InvalidRequest", "%s has already ended: %s", run.Name, run.Phase)
		}
		keep := deadline
		if keep == 0 {
			if keep = tellKept; d.Kind == "ask" {
				keep = askDeadline
			}
		}
		if keep < time.Second || keep > maxAskDeadline {
			return out, refuse("InvalidRequest", "a deadline is between 1 second and 24 hours")
		}
		p, err := loadSnapshot(ctx, w, run.Snapshot)
		if err != nil {
			return out, err
		}
		team := p.team()
		if a := policy.Message(&team, d.fromMember, d.toMember, d.Kind, d.Type); !a.Allowed {
			return out, refuse("Denied", "%s may not send this to %s: %s", d.From, d.To, a.Rule)
		}
		var length int
		if err := w.QueryRow(ctx, `SELECT count(*) FROM inbox WHERE thread = $1`, d.thread).Scan(&length); err != nil {
			return out, err
		}
		if limit := team.Communication.Limits.ThreadMessages; length >= limit {
			return out, refuse("LoopLimit", "this exchange already has %d messages", limit)
		}
		to, err := w.resendTo(ctx, run, d, team.Communication.Limits.Inbox)
		if err != nil {
			return out, err
		}
		source, from, err := w.sourceOf(ctx, run, d)
		if err != nil {
			return out, err
		}
		target, exists, err := w.conversationFor(ctx, to.uid, from)
		if err == nil && !exists {
			target, err = w.openConversation(ctx, run, to.uid, "general", nil)
		}
		if err != nil {
			return out, err
		}
		id := uuid.NewString()
		if out.Number, err = w.deliver(ctx, run, letter{id: id, to: to.uid, from: &d.fromUID, kind: d.Kind, typ: d.Type, body: body{d.Text, d.Data},
			thread: d.thread, depth: d.depth, source: &source, conversation: target, keep: keep, resendOf: &d.uid}); err != nil {
			return out, err
		}
		out.Agent = to.address
		if d.Kind == "ask" { // it was told that there would be no answer
			if err := w.notify(ctx, run, source, fmt.Sprintf("An operator has sent your question %s again, as m%d. The answer will arrive as a message.", d.ID, out.Number)); err != nil {
				return out, err
			}
		}
		e := d.entry(run, "message.resent", id)
		e.Details = map[string]any{"kind": d.Kind, "resendOf": d.uid}
		return out, w.audit(ctx, e)
	})
}

// resendTo chooses the agent that gets a dead letter: the same one if it still can.
func (w *write) resendTo(ctx context.Context, run Run, d DeadLetter, limit int) (recipient, error) {
	var idx int
	var works bool
	if err := w.QueryRow(ctx, `SELECT idx, state NOT IN ('Failed', 'Stopped') FROM agents WHERE uid = $1`, d.toUID).Scan(&idx, &works); err != nil {
		return recipient{}, err
	}
	if !works {
		idx = -1
	}
	return w.recipient(ctx, run, AgentRef{UID: d.fromUID}, target{d.To, []string{d.toMember}, idx}, limit)
}

// sourceOf finds the conversation that an answer goes to: the one that sent the
// message, or the general one of its agent if that has ended.
func (w *write) sourceOf(ctx context.Context, run Run, d DeadLetter) (string, talk, error) {
	t := talk{uid: d.source}
	var open bool
	var task *string
	if err := w.QueryRow(ctx, `SELECT open, kind, task_uid FROM conversations WHERE uid = $1`, d.source).Scan(&open, &t.kind, &task); err != nil {
		return "", t, err
	}
	if open {
		var err error
		if task != nil {
			t.task, err = getTask(ctx, w, `t.uid = $1`, *task)
		}
		return d.source, t, err
	}
	if d.Kind != "ask" { // nothing comes back
		return d.source, talk{}, nil
	}
	var works bool
	if err := w.QueryRow(ctx, `SELECT state NOT IN ('Failed', 'Stopped') FROM agents WHERE uid = $1`, d.fromUID).Scan(&works); err != nil {
		return "", t, err
	}
	if !works {
		return "", t, refuse("InvalidRequest", "%s, which asked, has failed and cannot take an answer", d.From)
	}
	uid, exists, err := w.conversationFor(ctx, d.fromUID, talk{})
	if err == nil && !exists {
		uid, err = w.openConversation(ctx, run, d.fromUID, "general", nil)
	}
	return uid, talk{}, err
}
