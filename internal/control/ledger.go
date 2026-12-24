package control

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// Limit is the budget that a call would exceed.
type Limit struct {
	Level string `json:"level"` // run or role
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

// Reserve sets aside a call's expected use, or says which budget has too little left.
func (c *Control) Reserve(ctx context.Context, ref AgentRef, task string, estimate spec.Budget) (id string, limit *Limit, err error) {
	err = c.asAgent(ctx, ref, func(w *write, run Run) error {
		if _, err := w.openTask(ctx, ref, task); err != nil {
			return err
		}
		a, err := assignment(ctx, w, ref.UID)
		if err != nil {
			return err
		}
		taskUsed, err := used(ctx, w, "task_uid", task)
		if err != nil {
			return err
		}
		if limit = over("role", a.Role.Budget, taskUsed, estimate); limit != nil {
			return nil
		}
		if limit = over("run", run.Budget, run.Used, estimate); limit != nil {
			return nil
		}
		id = uuid.NewString()
		f := fields(estimate)
		_, err = w.Exec(ctx, `INSERT INTO ledger (id, project, run_uid, task_uid, agent_uid, endpoint, model, state,
			tokens, cached_tokens, turns, active_ms, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, 'reserved', $8, $9, $10, $11, now())`,
			id, run.Project, run.UID, task, ref.UID, a.Role.Model.EndpointRef, a.Role.Model.Name, f[0], f[1], f[2], f[3])
		return err
	})
	return id, limit, err
}

// CommitReply stores a model's reply together with what it used.
func (c *Control) CommitReply(ctx context.Context, ref AgentRef, reservation string, appended []model.Message, reply model.Message, u *model.Usage, active time.Duration) error {
	return c.asAgent(ctx, ref, func(w *write, _ Run) error {
		task, err := w.settle(ctx, ref, reservation, u, active)
		if err != nil {
			return err
		}
		return w.addMessages(ctx, ref, task, append(append([]model.Message{}, appended...), reply)...)
	})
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

func (w *write) settle(ctx context.Context, ref AgentRef, reservation string, u *model.Usage, active time.Duration) (task string, err error) {
	state := "actual"
	if u == nil {
		state, u = "estimated", &model.Usage{}
	}
	err = w.QueryRow(ctx, `UPDATE ledger SET state = $3, active_ms = $4,
		tokens = CASE WHEN $3 = 'actual' THEN $5 ELSE tokens END,
		cached_tokens = CASE WHEN $3 = 'actual' THEN $6 ELSE cached_tokens END
		WHERE id = $1 AND agent_uid = $2 AND state = 'reserved' RETURNING task_uid`,
		reservation, ref.UID, state, active.Milliseconds(), u.Tokens, u.CachedTokens).Scan(&task)
	if errors.Is(err, pgx.ErrNoRows) {
		err = refuse("InvalidRequest", "that call was already settled")
	}
	return task, err
}

// RecoverReservations settles calls that a crash cut off, as estimates.
func (c *Control) RecoverReservations(ctx context.Context, agentUID string) error {
	_, err := c.db.Exec(ctx, `UPDATE ledger SET state = 'estimated' WHERE agent_uid = $1 AND state = 'reserved'`, agentUID)
	return err
}
