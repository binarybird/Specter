package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// Limit is the budget that a call would exceed.
type Limit struct {
	Level string `json:"level"`          // run, role or task
	Task  string `json:"task,omitempty"` // whose budget it is, if not the caller's own task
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
			return &Limit{Level: level, Field: fieldNames[i], Used: u[i], Max: l[i]}
		}
	}
	return nil
}

// raised reports whether a budget has more room now than when a limit was reached.
func raised(b spec.Budget, l Limit) bool {
	i := slices.Index(fieldNames[:], l.Field)
	return i >= 0 && (fields(b)[i] == 0 || fields(b)[i] > l.Max)
}

// near reports that 80% or more of a limit is already used.
func near(level string, limit, used spec.Budget) []Limit {
	var all []Limit
	l, u := fields(limit), fields(used)
	for i := range l {
		if l[i] > 0 && u[i] >= l[i]-l[i]/5 {
			all = append(all, Limit{Level: level, Field: fieldNames[i], Used: u[i], Max: l[i]})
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

	Context    int64 // tokens in the conversation's last call, or 0 if unknown
	KeyVersion int64 // of the project's secrets; a key from an earlier one is out of date
	Edits      int64 // of the conversation; if the host counts fewer, it reads the turns again
}

// Committed is what became of a reply. The turns are as they are stored.
type Committed struct {
	Reminder string // what to tell the model if it stops here
	Added    []model.Message
	Reply    model.Message
	Edits    int64 // of the conversation, with those that these turns needed
}

// node is a task in the tree that budgets are counted over.
type node struct {
	name, parent string
	children     []*node
	open         bool
	limit, own   [4]int64
}

// total is what a task and its subtasks have used. An unfinished subtask
// counts with its whole budget, which was taken from its parent's.
func (n *node) total() [4]int64 {
	sum := n.own
	for _, c := range n.children {
		t := c.total()
		for i := range sum {
			if c.open {
				t[i] = max(t[i], c.limit[i])
			}
			sum[i] += t[i]
		}
	}
	return sum
}

func budgetTree(ctx context.Context, q queryer, run string) (map[string]*node, error) {
	rows, err := q.Query(ctx, `SELECT t.uid, t.name, coalesce(t.parent_uid::text, ''), t.phase, t.budget,
			coalesce(sum(l.tokens), 0)::bigint, coalesce(sum(l.cached_tokens), 0)::bigint, coalesce(sum(l.turns), 0)::bigint, coalesce(sum(l.active_ms), 0)::bigint
		FROM tasks t LEFT JOIN ledger l ON l.task_uid = t.uid WHERE t.run_uid = $1 GROUP BY t.uid`, run)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	tree := map[string]*node{}
	for rows.Next() {
		var n node
		var uid, phase string
		var b spec.Budget
		if err := rows.Scan(&uid, &n.name, &n.parent, &phase, &b, &n.own[0], &n.own[1], &n.own[2], &n.own[3]); err != nil {
			return nil, err
		}
		n.open, n.limit = !ended(phase), fields(b)
		tree[uid] = &n
	}
	for _, n := range tree {
		if p := tree[n.parent]; p != nil {
			p.children = append(p.children, n)
		}
	}
	return tree, rows.Err()
}

// taskBudget checks a call against the budgets of its task and of the tasks
// that contain it. A call within what was set aside for a subtask costs the
// outer ones nothing more.
func taskBudget(ctx context.Context, q queryer, run Run, t Task, estimate spec.Budget, r *Reservation) error {
	tree, err := budgetTree(ctx, q, run.UID)
	if err != nil {
		return err
	}
	own, next := tree[t.UID], fields(estimate)
	for uid := t.UID; uid != ""; uid = tree[uid].parent {
		n := tree[uid]
		if n.limit == [4]int64{} {
			continue
		}
		before := own.own
		used := n.total()
		for i := range next {
			own.own[i] += next[i]
		}
		after := n.total()
		for i := range next {
			own.own[i]++ // to see whether any use at all would count
		}
		more := n.total()
		own.own = before
		for i := range next {
			l := Limit{Level: "task", Field: fieldNames[i], Used: used[i], Max: n.limit[i]}
			if n != own {
				l.Task = n.name
			}
			if l.Max > 0 && more[i] > used[i] && (after[i] > l.Max || used[i] >= l.Max) {
				r.Over = &l
				return nil
			}
			if n == own && l.Max > 0 && used[i] >= l.Max-l.Max/5 {
				r.Near = append(r.Near, l)
			}
		}
	}
	return nil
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
		if t.kind == "task" {
			if err := taskBudget(ctx, w, run, t.task, estimate, &r); err != nil || r.Over != nil {
				return err
			}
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
		if err := w.QueryRow(ctx, `SELECT edits, context_tokens FROM conversations WHERE uid = $1`, conversation).Scan(&r.Edits, &r.Context); err != nil {
			return err
		}
		if r.KeyVersion, err = secretVersion(ctx, w, run.Project); err != nil {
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
// messages it read.
func (c *Control) CommitReply(ctx context.Context, ref AgentRef, reservation string, appended []model.Message, read []string, reply model.Message, u *model.Usage, active time.Duration) (out Committed, err error) {
	err = c.asAgent(ctx, ref, func(w *write, _ Run) error {
		conversation, err := w.settle(ctx, ref, reservation, u, active)
		if err != nil {
			return err
		}
		stored, err := w.storeTurns(ctx, ref, conversation, append(append([]model.Message{}, appended...), reply))
		if err != nil {
			return err
		}
		var size int64
		if u != nil {
			size = u.Tokens + u.CachedTokens
		}
		if _, err := w.Exec(ctx, `UPDATE conversations SET context_tokens = $2 WHERE uid = $1`, conversation, size); err != nil {
			return err
		}
		out.Added, out.Reply = stored[:len(appended)], stored[len(appended)]
		if err := w.QueryRow(ctx, `SELECT edits FROM conversations WHERE uid = $1`, conversation).Scan(&out.Edits); err != nil {
			return err
		}
		if len(read) > 0 {
			if _, err := w.Exec(ctx, `UPDATE inbox SET state = 'consumed' WHERE id = ANY($1) AND conversation = $2 AND state = 'accepted'`, read, conversation); err != nil {
				return err
			}
		}
		if len(reply.ToolCalls) > 0 || reply.Cut {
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
		if out.Reminder, err = reminder(ctx, w, t); err != nil || out.Reminder != "" {
			return err
		}
		return w.rest(ctx, conversation)
	})
	return out, err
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
