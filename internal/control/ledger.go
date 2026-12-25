package control

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// Limit is the budget that a call would exceed.
type Limit struct {
	Level string `json:"level"` // run, role or task
	Field string `json:"field"`
	Used  int64  `json:"used"` // activeTime is in milliseconds
	Max   int64  `json:"max"`
}

func fields(b spec.Budget) [4]int64 {
	return [4]int64{b.Tokens, b.CachedTokens, b.Turns, time.Duration(b.ActiveTime).Milliseconds()}
}

var fieldNames = [4]string{"tokens", "cachedTokens", "turns", "activeTime"}

// over reports the first field that adding next would take past its limit. A
// field with nothing left is over even if the call is not expected to use it.
func over(level string, limit, used, next spec.Budget) *Limit {
	l, u, n := fields(limit), fields(used), fields(next)
	for i := range l {
		if l[i] > 0 && (u[i]+n[i] > l[i] || u[i] >= l[i]) {
			return &Limit{level, fieldNames[i], u[i], l[i]}
		}
	}
	return nil
}

// near reports that 80% or more of a limit is already used.
func near(level string, limit, used spec.Budget) []Limit {
	var all []Limit
	l, u := fields(limit), fields(used)
	for i := range l {
		if l[i] > 0 && u[i] >= l[i]-l[i]/5 {
			all = append(all, Limit{level, fieldNames[i], u[i], l[i]})
		}
	}
	return all
}

// Reservation is what was set aside for a call. If Over is set, the call may
// not be made. Near lists limits that are at least 80% used.
type Reservation struct {
	ID   string
	Over *Limit
	Near []Limit
}

// Reserve sets aside a call's expected use, unless a budget has too little left.
// The role's budget covers one task or review. General conversations count
// toward the run only.
func (c *Control) Reserve(ctx context.Context, ref AgentRef, conversation string, estimate spec.Budget) (r Reservation, err error) {
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		a, err := assignment(ctx, w, ref.UID)
		if err != nil {
			return err
		}
		if t.kind != "general" {
			own, err := used(ctx, w, "conversation_uid", conversation)
			if err != nil {
				return err
			}
			if r.Over = over("role", a.Role.Budget, own, estimate); r.Over != nil {
				return nil
			}
			r.Near = near("role", a.Role.Budget, own)
		}
		if r.Over = over("run", run.Budget, run.Used, estimate); r.Over != nil {
			return nil
		}
		r.Near = append(r.Near, near("run", run.Budget, run.Used)...)
		var task *string
		if t.kind == "task" {
			task = &t.task.UID
		}
		if _, err := w.Exec(ctx, `UPDATE conversations SET resting = false WHERE uid = $1 AND resting`, conversation); err != nil {
			return err
		}
		r.ID = uuid.NewString()
		f := fields(estimate)
		_, err = w.Exec(ctx, `INSERT INTO ledger (id, project, run_uid, conversation_uid, task_uid, agent_uid, endpoint, model, state,
			tokens, cached_tokens, turns, active_ms, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'reserved', $9, $10, $11, $12, now())`,
			r.ID, run.Project, run.UID, conversation, task, ref.UID, a.Role.Model.EndpointRef, a.Role.Model.Name, f[0], f[1], f[2], f[3])
		return err
	})
	return r, err
}

// CommitReply stores a model's reply together with what it used and which
// messages it read. It returns what to tell the model if it stops here.
func (c *Control) CommitReply(ctx context.Context, ref AgentRef, reservation string, appended []model.Message, read []string, reply model.Message, u *model.Usage, active time.Duration) (nudge string, err error) {
	err = c.asAgent(ctx, ref, func(w *write, _ Run) error {
		conversation, err := w.settle(ctx, ref, reservation, u, active)
		if err != nil {
			return err
		}
		if err := w.addTurns(ctx, ref, conversation, append(append([]model.Message{}, appended...), reply)...); err != nil {
			return err
		}
		if len(read) > 0 {
			if _, err := w.Exec(ctx, `UPDATE inbox SET state = 'consumed' WHERE id = ANY($1) AND conversation = $2 AND state = 'accepted'`, read, conversation); err != nil {
				return err
			}
		}
		if len(reply.ToolCalls) > 0 {
			return nil
		}
		t := talk{uid: conversation}
		var task *string
		if err := w.QueryRow(ctx, `SELECT kind, task_uid FROM conversations WHERE uid = $1`, conversation).Scan(&t.kind, &task); err != nil {
			return err
		}
		if task != nil {
			if t.task, err = getTask(ctx, w, `t.uid = $1`, *task); err != nil {
				return err
			}
		}
		if nudge, err = reminder(ctx, w, t); err != nil || nudge != "" {
			return err
		}
		return w.rest(ctx, conversation)
	})
	return nudge, err
}

// CommitFailure closes the reservation of a call that gave no reply. If the
// provider refused the call, nothing was used. If its answer was lost, the
// provider may have charged for it, so the estimate stands.
func (c *Control) CommitFailure(ctx context.Context, ref AgentRef, reservation string, lost bool, active time.Duration) error {
	return c.asAgent(ctx, ref, func(w *write, _ Run) error {
		if lost {
			_, err := w.settle(ctx, ref, reservation, nil, active)
			return err
		}
		_, err := w.settle(ctx, ref, reservation, &model.Usage{}, active)
		if err == nil {
			_, err = w.Exec(ctx, `UPDATE ledger SET turns = 0 WHERE id = $1`, reservation)
		}
		return err
	})
}

func (w *write) settle(ctx context.Context, ref AgentRef, reservation string, u *model.Usage, active time.Duration) (conversation string, err error) {
	state := "actual"
	if u == nil {
		state, u = "estimated", &model.Usage{}
	}
	err = w.QueryRow(ctx, `UPDATE ledger SET state = $3, active_ms = $4,
		tokens = CASE WHEN $3 = 'actual' THEN $5 ELSE tokens END,
		cached_tokens = CASE WHEN $3 = 'actual' THEN $6 ELSE cached_tokens END
		WHERE id = $1 AND agent_uid = $2 AND state = 'reserved' RETURNING conversation_uid`,
		reservation, ref.UID, state, active.Milliseconds(), u.Tokens, u.CachedTokens).Scan(&conversation)
	if errors.Is(err, pgx.ErrNoRows) {
		err = refuse("InvalidRequest", "that call was already settled")
	}
	return conversation, err
}

// RecoverReservations settles calls that a crash cut off, as estimates.
func (c *Control) RecoverReservations(ctx context.Context, agentUID string) error {
	_, err := c.db.Exec(ctx, `UPDATE ledger SET state = 'estimated' WHERE agent_uid = $1 AND state = 'reserved'`, agentUID)
	return err
}

var limitNames = map[string]string{"tokens": "tokens", "cachedTokens": "cached tokens", "turns": "turns"}

func (l Limit) String() string {
	if l.Field == "activeTime" {
		return (time.Duration(l.Max) * time.Millisecond).String() + " of active time"
	}
	return fmt.Sprintf("%d %s", l.Max, limitNames[l.Field])
}
