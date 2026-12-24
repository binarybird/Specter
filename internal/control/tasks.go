package control

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

type Task struct {
	UID          string          `json:"uid"`
	RunUID       string          `json:"-"`
	AgentUID     string          `json:"-"`
	Phase        string          `json:"phase"` // Queued, Running, Blocked, Succeeded, Failed or Cancelled
	Reason       string          `json:"reason,omitempty"`
	Input        Input           `json:"input"`
	ResultSchema json.RawMessage `json:"resultSchema,omitempty"`
	Result       *Result         `json:"result,omitempty"`
	Deadline     time.Time       `json:"deadline"`
}

type Input struct {
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

type Result struct {
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Assignment is what a host needs to run an agent, all of it pinned.
type Assignment struct {
	AgentUID string
	Address  string
	Epoch    int64
	State    string
	Role     spec.Role
	RuleSets []spec.RuleSet // in the order the model sees them
	Endpoint spec.ModelEndpoint
	Run      Run
	Task     Task
}

// AgentRef identifies one start of an agent. Writes from an older start are refused.
type AgentRef struct {
	UID   string
	Epoch int64
}

const hostName = "local"

func (w *write) createTask(ctx context.Context, run Run, agent, assignee string, t *spec.RunTask) error {
	uid := uuid.NewString()
	if _, err := w.Exec(ctx, `INSERT INTO tasks (uid, run_uid, agent_uid, phase, input, result_schema, deadline, created_at)
		VALUES ($1, $2, $3, 'Queued', $4, $5, now() + $6 * interval '1 second', now())`,
		uid, run.UID, agent, Input{t.Input.Text, t.Input.Data}, t.ResultSchema, int64(time.Duration(t.Deadline)/time.Second)); err != nil {
		return err
	}
	e := run.taskEntry("task.created", "succeeded", uid)
	e.Details = map[string]any{"assignee": assignee}
	return w.audit(ctx, e)
}

func (r Run) taskEntry(action, outcome, task string) audit.Entry {
	e := r.entry(action, outcome)
	e.Target, e.Context.Task = audit.Target{Kind: "Task", ID: task}, task
	return e
}

func getTask(ctx context.Context, q queryer, where, uid string) (Task, error) {
	var t Task
	err := q.QueryRow(ctx, `SELECT uid, run_uid, agent_uid, phase, reason, input, result_schema, result, deadline FROM tasks WHERE `+where, uid).
		Scan(&t.UID, &t.RunUID, &t.AgentUID, &t.Phase, &t.Reason, &t.Input, &t.ResultSchema, &t.Result, &t.Deadline)
	if errors.Is(err, pgx.ErrNoRows) {
		return t, refuse("NotFound", "there is no such task")
	}
	return t, err
}

func getAgents(ctx context.Context, q queryer, where, uid string) ([]AgentStatus, error) {
	rows, err := q.Query(ctx, `SELECT a.uid, o.name, a.member, a.idx, a.state, a.reason, a.epoch, a.restarts,
			CASE WHEN a.reason = 'BudgetExceeded' THEN a.limit_reached END
		FROM agents a JOIN objects o ON o.uid = a.run_uid WHERE `+where, uid)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AgentStatus, error) {
		var a AgentStatus
		var run, member string
		var idx int
		err := row.Scan(&a.UID, &run, &member, &idx, &a.State, &a.Reason, &a.Epoch, &a.Restarts, &a.Limit)
		a.Address = address(run, member, idx)
		return a, err
	})
}

func (c *Control) Agent(ctx context.Context, uid string) (AgentStatus, error) {
	all, err := getAgents(ctx, c.db, `a.uid = $1`, uid)
	if err == nil && len(all) == 0 {
		err = refuse("NotFound", "there is no such agent")
	}
	if err != nil {
		return AgentStatus{}, err
	}
	return all[0], nil
}

const runnable = ` r.phase = 'Running' AND NOT r.paused AND a.state IN ('Pending', 'Active') AND t.phase IN ('Queued', 'Running') `

// Assignments lists the agents that should be running.
func (c *Control) Assignments(ctx context.Context) ([]Assignment, error) {
	rows, err := c.db.Query(ctx, `SELECT a.uid FROM agents a JOIN runs r ON r.uid = a.run_uid JOIN tasks t ON t.agent_uid = a.uid
		WHERE `+runnable+` ORDER BY r.created_at, a.uid`)
	if err != nil {
		return nil, err
	}
	uids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var all []Assignment
	for _, uid := range uids {
		a, err := assignment(ctx, c.db, uid)
		if Code(err) == "NotFound" {
			continue // ended and deleted a moment ago
		}
		if err != nil {
			return nil, err
		}
		all = append(all, a)
	}
	return all, nil
}

func assignment(ctx context.Context, q queryer, agent string) (Assignment, error) {
	var a Assignment
	var member string
	var idx int
	var runUID string
	err := q.QueryRow(ctx, `SELECT uid, run_uid, member, idx, epoch, state FROM agents WHERE uid = $1`, agent).Scan(&a.AgentUID, &runUID, &member, &idx, &a.Epoch, &a.State)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, refuse("NotFound", "there is no such agent")
	}
	if err != nil {
		return a, err
	}
	if a.Run, err = getRun(ctx, q, runUID, ""); err != nil {
		return a, err
	}
	a.Address = address(a.Run.Name, member, idx)
	if a.Task, err = getTask(ctx, q, `agent_uid = $1`, agent); err != nil {
		return a, err
	}
	p, err := loadSnapshot(ctx, q, a.Run.Snapshot)
	if err != nil {
		return a, err
	}
	for _, v := range p {
		if t, ok := v.(*spec.Team); ok {
			for _, m := range t.Members {
				if m.Name == member {
					a.Role, err = pin[spec.Role](p, "Role", m.RoleRef)
				}
			}
		}
	}
	if err != nil {
		return a, err
	}
	type named struct {
		name string
		spec.RuleSet
	}
	var rules []named
	for _, name := range a.Role.RuleSets {
		r, err := pin[spec.RuleSet](p, "RuleSet", name)
		if err != nil {
			return a, err
		}
		rules = append(rules, named{name, r})
	}
	slices.SortFunc(rules, func(x, y named) int {
		if x.Order != y.Order {
			return x.Order - y.Order
		}
		return strings.Compare(x.name, y.name)
	})
	for _, r := range rules {
		a.RuleSets = append(a.RuleSets, r.RuleSet)
	}
	a.Endpoint, err = pin[spec.ModelEndpoint](p, "ModelEndpoint", a.Role.Model.EndpointRef)
	return a, err
}

// StartAgent begins a new epoch, which cuts off any earlier start of the agent.
func (c *Control) StartAgent(ctx context.Context, agent string) (Assignment, error) {
	var a Assignment
	err := pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
		w := &write{Tx: tx, actor: systemActor, operation: uuid.NewString()}
		var runUID string
		if err := tx.QueryRow(ctx, `SELECT run_uid FROM agents WHERE uid = $1`, agent).Scan(&runUID); errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such agent")
		} else if err != nil {
			return err
		}
		run, err := w.lockRun(ctx, runUID)
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE agents a SET epoch = epoch + 1, state = 'Active', reason = '',
			restarts = restarts + CASE WHEN a.state = 'Active' THEN 1 ELSE 0 END
			FROM runs r, tasks t WHERE a.uid = $1 AND r.uid = a.run_uid AND t.agent_uid = a.uid AND`+runnable, agent)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("NotRunnable", "the agent has nothing to run")
		}
		if _, err := tx.Exec(ctx, `UPDATE tasks SET phase = 'Running' WHERE agent_uid = $1 AND phase = 'Queued'`, agent); err != nil {
			return err
		}
		if a, err = assignment(ctx, tx, agent); err != nil {
			return err
		}
		e := run.entry("agent.started", "succeeded")
		e.Target = audit.Target{Kind: "Agent", ID: agent, Name: a.Address}
		e.Details = map[string]any{"epoch": a.Epoch}
		return w.audit(ctx, e)
	})
	return a, wrap(err)
}

// asAgent makes a change on behalf of one start of an agent.
func (c *Control) asAgent(ctx context.Context, ref AgentRef, fn func(*write, Run) error) error {
	var stale error
	err := pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
		w := &write{Tx: tx, operation: uuid.NewString()}
		var runUID, member string
		var idx int
		if err := tx.QueryRow(ctx, `SELECT run_uid, member, idx FROM agents WHERE uid = $1`, ref.UID).Scan(&runUID, &member, &idx); errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such agent")
		} else if err != nil {
			return err
		}
		run, err := w.lockRun(ctx, runUID)
		if err != nil {
			return err
		}
		var epoch int64
		if err := tx.QueryRow(ctx, `SELECT epoch FROM agents WHERE uid = $1`, ref.UID).Scan(&epoch); err != nil {
			return err
		}
		w.actor = audit.Actor{Kind: "agent", ID: ref.UID, Name: address(run.Name, member, idx), Host: hostName, Epoch: ref.Epoch}
		if epoch != ref.Epoch {
			stale = refuse("StaleEpoch", "%s was started again: this is epoch %d, and the current one is %d", w.actor.Name, ref.Epoch, epoch)
			e := run.entry("agent.staleEpoch", "denied")
			e.Target = audit.Target{Kind: "Agent", ID: ref.UID, Name: w.actor.Name}
			e.Details = map[string]any{"attempted": ref.Epoch, "current": epoch}
			return w.audit(ctx, e) // committed, unlike the refused change
		}
		return fn(w, run)
	})
	if err != nil {
		return wrap(err)
	}
	return stale
}

// SetAgentState records that an agent paused or failed, and the limit it reached if that is why.
func (c *Control) SetAgentState(ctx context.Context, ref AgentRef, state, reason string, over ...Limit) error {
	return c.asAgent(ctx, ref, func(w *write, run Run) error {
		var limit *Limit
		if len(over) > 0 {
			limit = &over[0]
		}
		var restarts int
		err := w.QueryRow(ctx, `UPDATE agents SET state = $2, reason = $3, limit_reached = $4 WHERE uid = $1 AND state NOT IN ('Stopped', 'Failed')
			AND NOT (state = 'Paused' AND $2 = 'Paused') RETURNING restarts`, ref.UID, state, reason, limit).Scan(&restarts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // it stopped for another reason first
		}
		if err != nil || reason == "AuditUnavailable" { // which cannot be recorded, by its nature
			return err
		}
		e := run.entry("agent.paused", "succeeded")
		if limit != nil {
			e.Details = map[string]any{"limit": limit}
		}
		if state == "Failed" {
			e = run.entry("agent.failed", "failed")
			e.Details = map[string]any{"restarts": restarts}
		}
		e.Target = audit.Target{Kind: "Agent", ID: ref.UID, Name: w.actor.Name}
		e.Reason = &audit.Reason{Code: reason}
		return w.audit(ctx, e)
	})
}

func (w *write) openTask(ctx context.Context, ref AgentRef, uid string) (Task, error) {
	t, err := getTask(ctx, w, `uid = $1`, uid)
	switch {
	case err != nil:
		return t, err
	case t.AgentUID != ref.UID:
		return t, refuse("NotFound", "there is no such task")
	case ended(t.Phase):
		return t, refuse("TaskEnded", "the task has already ended: %s", t.Phase)
	}
	return t, nil
}

// FinishTask records a successful result. In this version a run has one task,
// so the run ends with it. The record joins the conversation in the same transaction.
func (c *Control) FinishTask(ctx context.Context, ref AgentRef, uid string, r Result, record ...model.Message) error {
	return c.asAgent(ctx, ref, func(w *write, run Run) error {
		t, err := w.openTask(ctx, ref, uid)
		if err != nil {
			return err
		}
		if t.ResultSchema != nil {
			if err := checkResult(t.ResultSchema, r.Data); err != nil {
				return refuse("InvalidResult", "data does not match the task's schema: %v", err)
			}
		}
		if err := w.addMessages(ctx, ref, uid, record...); err != nil {
			return err
		}
		return w.endRun(ctx, run, "Succeeded", "", &r)
	})
}

func checkResult(schema, data json.RawMessage) error {
	if data == nil {
		return errors.New("data is missing")
	}
	s, err := spec.ResolveSchema(schema)
	if err != nil {
		return err
	}
	var v any
	if err := json.Unmarshal(data, &v); err != nil {
		return err
	}
	return s.Validate(v)
}

// endRun ends a run with its task and agent. The caller holds the run's lock.
func (w *write) endRun(ctx context.Context, run Run, phase, reason string, r *Result) error {
	t, err := getTask(ctx, w, `run_uid = $1`, run.UID)
	if err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `UPDATE tasks SET phase = $2, reason = $3, result = $4 WHERE uid = $1`, t.UID, phase, reason, r); err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `UPDATE runs SET phase = $2, reason = $3 WHERE uid = $1`, run.UID, phase, reason); err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `UPDATE agents SET state = 'Stopped', reason = '' WHERE run_uid = $1`, run.UID); err != nil {
		return err
	}
	outcome := "succeeded"
	if phase != "Succeeded" { // the phase tells a failure from a cancellation
		outcome = "failed"
	}
	for _, e := range []audit.Entry{run.taskEntry("task.finished", outcome, t.UID), run.entry("run.finished", outcome)} {
		e.Details = map[string]any{"phase": phase}
		if reason != "" {
			e.Reason = &audit.Reason{Code: reason}
		}
		if e.Action == "run.finished" {
			w.actor = systemActor
		}
		if err := w.audit(ctx, e); err != nil {
			return err
		}
	}
	return nil
}

func (c *Control) BlockTask(ctx context.Context, ref AgentRef, uid, reason string, record ...model.Message) error {
	return c.asAgent(ctx, ref, func(w *write, run Run) error {
		if _, err := w.openTask(ctx, ref, uid); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE tasks SET phase = 'Blocked', reason = $2 WHERE uid = $1`, uid, strings.ReplaceAll(reason, "\x00", "")); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE agents SET state = 'Idle', reason = '' WHERE uid = $1`, ref.UID); err != nil {
			return err
		}
		if err := w.addMessages(ctx, ref, uid, record...); err != nil {
			return err
		}
		return w.audit(ctx, run.taskEntry("task.blocked", "succeeded", uid)) // the reason is model output, so it stays out
	})
}

// ExpireTasks fails tasks past their deadline.
func (c *Control) ExpireTasks(ctx context.Context, now time.Time) error {
	const due = `SELECT run_uid FROM tasks WHERE deadline <= $1 AND phase NOT IN ('Succeeded', 'Failed', 'Cancelled')`
	rows, err := c.db.Query(ctx, due, now)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, uid := range runs {
		err := pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
			w := &write{Tx: tx, actor: systemActor, operation: uuid.NewString()}
			run, err := w.lockRun(ctx, uid)
			if err != nil || ended(run.Phase) {
				return err
			}
			return w.endRun(ctx, run, "Failed", "DeadlineExceeded", nil)
		})
		if err != nil && Code(err) != "NotFound" {
			return wrap(err)
		}
	}
	_, err = c.db.Exec(ctx, `DELETE FROM operations WHERE created_at < $1`, now.Add(-operationsKept))
	return err
}

// DenyTool records a tool call that was refused before it ran.
func (c *Control) DenyTool(ctx context.Context, ref AgentRef, task string, call model.ToolCall, code string) error {
	return c.asAgent(ctx, ref, func(w *write, run Run) error {
		e := run.taskEntry("tool.denied", "denied", task)
		e.Target = audit.Target{Kind: "ToolCall", ID: task + "/" + call.ID, Name: call.Name}
		e.Context.ToolCall = call.ID
		e.Reason = &audit.Reason{Code: code}
		sum := sha256.Sum256([]byte(call.Args))
		const kept = 4 << 10
		e.Details = map[string]any{"arguments": call.Args[:min(len(call.Args), kept)], "argumentsSize": len(call.Args),
			"argumentsHash": "sha256:" + hex.EncodeToString(sum[:])}
		return w.audit(ctx, e)
	})
}
