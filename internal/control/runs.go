package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/spec"
)

// Locking rule: anything that changes a run, its agents, tasks, messages or
// ledger first locks the row in runs. Changes to one run happen in turn.

type Run struct {
	UID         string      `json:"uid"`
	Project     string      `json:"project"`
	Name        string      `json:"name"`
	Snapshot    string      `json:"snapshot"`
	Phase       string      `json:"phase"` // Running, Succeeded, Failed or Cancelled
	Reason      string      `json:"reason,omitempty"`
	Paused      bool        `json:"paused,omitempty"`
	Interactive bool        `json:"interactive,omitempty"` // it may wait for a person
	Budget      spec.Budget `json:"budget"`
	Used        spec.Budget `json:"used"`
}

type RunStatus struct {
	Run
	Agents []AgentStatus `json:"agents"`
	Tasks  []Task        `json:"tasks"` // in order of creation
	Result *Result       `json:"result,omitempty"`

	Activity    []Activity   `json:"activity,omitempty"`    // in workspaces
	Escalations []Escalation `json:"escalations,omitempty"` // the newest, latest last
}

type AgentStatus struct {
	UID      string `json:"uid"`
	Address  string `json:"address"`
	State    string `json:"state"` // Idle, Pending, Active, Paused, Stopped or Failed
	Reason   string `json:"reason,omitempty"`
	Message  string `json:"message,omitempty"` // explains the reason
	Limit    *Limit `json:"limit,omitempty"`   // set when the reason is BudgetExceeded
	Epoch    int64  `json:"epoch"`
	Restarts int    `json:"restarts"`
	Waiting  bool   `json:"waiting,omitempty"` // it is active only because it waits for subtasks
}

var systemActor = audit.Actor{Kind: "system", ID: "controller", Name: "controller"}

func ended(phase string) bool {
	return phase == "Succeeded" || phase == "Failed" || phase == "Cancelled"
}

const selectRun = `SELECT r.uid, o.project, o.name, r.snapshot, r.phase, r.reason, r.paused, r.interactive, r.budget
	FROM runs r JOIN objects o USING (uid) `

func scanRun(row pgx.CollectableRow) (r Run, err error) {
	err = row.Scan(&r.UID, &r.Project, &r.Name, &r.Snapshot, &r.Phase, &r.Reason, &r.Paused, &r.Interactive, &r.Budget)
	return r, err
}

func getRun(ctx context.Context, q queryer, uid, suffix string) (Run, error) {
	rows, err := q.Query(ctx, selectRun+`WHERE r.uid = $1 `+suffix, uid)
	if err != nil {
		return Run{}, err
	}
	r, err := pgx.CollectExactlyOneRow(rows, scanRun)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, refuse("NotFound", "the run no longer exists")
	}
	if err != nil {
		return r, err
	}
	r.Used, err = used(ctx, q, "run_uid", uid)
	return r, err
}

func (w *write) lockRun(ctx context.Context, uid string) (Run, error) {
	return getRun(ctx, w, uid, "FOR UPDATE OF r")
}

// used totals ledger lines. The column is a constant, never input.
func used(ctx context.Context, q queryer, column, uid string) (spec.Budget, error) {
	var b spec.Budget
	var ms int64
	err := q.QueryRow(ctx, `SELECT coalesce(sum(tokens), 0)::bigint, coalesce(sum(cached_tokens), 0)::bigint,
		coalesce(sum(turns), 0)::bigint, coalesce(sum(active_ms), 0)::bigint FROM ledger WHERE `+column+` = $1`, uid).
		Scan(&b.Tokens, &b.CachedTokens, &b.Turns, &ms)
	b.ActiveTime = spec.Duration(time.Duration(ms) * time.Millisecond)
	return b, err
}

func (r Run) entry(action, outcome string) audit.Entry {
	return audit.Entry{Stream: r.Project, Action: action, Outcome: outcome, Configuration: r.Snapshot,
		Target: audit.Target{Kind: "TeamRun", ID: r.UID, Name: r.Name}, Context: audit.Context{Run: r.Name}}
}

func runBudget(ctx context.Context, q queryer, snapshot string, r *spec.TeamRun) (spec.Budget, error) {
	if r.Budget != (spec.Budget{}) {
		return r.Budget, nil
	}
	p, err := loadSnapshot(ctx, q, snapshot)
	if err != nil {
		return spec.Budget{}, err
	}
	team, err := pin[spec.Team](p, "Team", r.TeamRef)
	return team.RunBudget, err
}

func (w *write) createRun(ctx context.Context, k spec.Key, uid string, r *spec.TeamRun) error {
	snap, err := w.takeSnapshot(ctx, spec.Key{Project: k.Project, Kind: "Team", Name: r.TeamRef})
	if err != nil {
		return err
	}
	budget, err := runBudget(ctx, w, snap.Hash, r)
	if err != nil {
		return err
	}
	p, err := loadSnapshot(ctx, w, snap.Hash)
	if err != nil {
		return err
	}
	team, err := pin[spec.Team](p, "Team", r.TeamRef)
	if err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `INSERT INTO runs (uid, snapshot, phase, paused, interactive, budget, created_at) VALUES ($1, $2, 'Pending', $3, $4, $5, now())`,
		uid, snap.Hash, r.Paused, team.Interactive, budget); err != nil {
		return err
	}
	run := Run{UID: uid, Project: k.Project, Name: k.Name, Snapshot: snap.Hash, Interactive: team.Interactive}
	e := run.entry("run.created", "succeeded")
	e.Details = map[string]any{"team": r.TeamRef, "interactive": team.Interactive}
	if err := w.audit(ctx, e); err != nil {
		return err
	}
	if err := w.startBranches(ctx, run, team); err != nil {
		return err
	}
	for _, m := range team.Members {
		for i := range m.Count.Initial {
			if _, err := w.Exec(ctx, `INSERT INTO agents (uid, run_uid, member, idx, state) VALUES ($1, $2, $3, $4, 'Idle')`,
				uuid.NewString(), uid, m.Name, i); err != nil {
				return err
			}
		}
	}
	if err := w.planTasks(ctx, run, r, team); err != nil {
		return err
	}
	return w.advance(ctx, uid, time.Now())
}

func address(run, member string, idx int) string { return fmt.Sprintf("%s/%s-%d", run, member, idx) }

// updateRun accepts the only two changes a run allows.
func (w *write) updateRun(ctx context.Context, k spec.Key, uid string, next *spec.TeamRun) error {
	run, err := w.lockRun(ctx, uid)
	if err != nil {
		return err
	}
	s, err := get(ctx, w, k)
	if err != nil {
		return err
	}
	before := *s.Object.Spec.(*spec.TeamRun)
	compare := before
	compare.Paused, compare.Budget = next.Paused, next.Budget
	if !sameJSON(compare, *next) {
		return refuse("ValidationFailed", "%s: only paused and budget can change after a run is created. Start a new run instead.", k)
	}
	if ended(run.Phase) {
		return refuse("InvalidRequest", "%s has already ended: %s", k, run.Phase)
	}
	if next.Budget != before.Budget {
		b, err := runBudget(ctx, w, run.Snapshot, next)
		if err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE runs SET budget = $2 WHERE uid = $1`, uid, b); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE agents SET state = 'Pending', reason = '' WHERE run_uid = $1 AND state = 'Paused' AND reason = 'BudgetExceeded'`, uid); err != nil {
			return err
		}
		e := run.entry("run.budgetChanged", "succeeded")
		e.Details = map[string]any{"before": run.Budget, "after": b}
		if err := w.audit(ctx, e); err != nil {
			return err
		}
	}
	w.changed = true
	if next.Paused == before.Paused {
		return nil
	}
	if _, err := w.Exec(ctx, `UPDATE runs SET paused = $2 WHERE uid = $1`, uid, next.Paused); err != nil {
		return err
	}
	action, sql := "run.paused", `UPDATE agents SET state = 'Paused', reason = 'RunPaused' WHERE run_uid = $1 AND state IN ('Pending', 'Active')`
	if !next.Paused {
		action, sql = "run.resumed", `UPDATE agents SET state = 'Pending', reason = '' WHERE run_uid = $1 AND state = 'Paused' AND reason = 'RunPaused'`
	}
	if _, err := w.Exec(ctx, sql, uid); err != nil {
		return err
	}
	if !next.Paused { // their time stood still
		if _, err := w.Exec(ctx, `UPDATE agents SET paused_at = now() WHERE run_uid = $1 AND state = 'Paused' AND reason = $2`, uid, failurePolicy); err != nil {
			return err
		}
	}
	if err := w.audit(ctx, run.entry(action, "succeeded")); err != nil {
		return err
	}
	return w.advance(ctx, uid, time.Now())
}

func sameJSON(a, b any) bool {
	var x, y any
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && json.Unmarshal(ab, &x) == nil && json.Unmarshal(bb, &y) == nil && reflect.DeepEqual(x, y)
}

// onRun changes a run on a user's behalf.
func (c *Control) onRun(ctx context.Context, by Caller, k spec.Key, name string, request any, fn func(*write, Stored, Run) error) error {
	_, err := change(ctx, c, by, name, []any{k, request}, false, func(w *write) (struct{}, error) {
		var none struct{}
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
		if ended(run.Phase) {
			return none, refuse("InvalidRequest", "%s has already ended: %s", k, run.Phase)
		}
		return none, fn(w, s, run)
	})
	return err
}

func (w *write) editRun(ctx context.Context, s Stored, edit func(*spec.TeamRun)) error {
	r := *s.Object.Spec.(*spec.TeamRun)
	edit(&r)
	s.Object.Spec = &r
	_, err := w.applyOne(ctx, &s.Object, 0)
	return err
}

func (c *Control) PauseRun(ctx context.Context, by Caller, k spec.Key) error {
	return c.onRun(ctx, by, k, "pause", nil, func(w *write, s Stored, _ Run) error {
		return w.editRun(ctx, s, func(r *spec.TeamRun) { r.Paused = true })
	})
}

// ResumeRun also restarts agents that paused or failed by themselves. Those
// that an operator paused stay so.
func (c *Control) ResumeRun(ctx context.Context, by Caller, k spec.Key) error {
	return c.onRun(ctx, by, k, "resume", nil, func(w *write, s Stored, run Run) error {
		if err := w.editRun(ctx, s, func(r *spec.TeamRun) { r.Paused = false }); err != nil {
			return err
		}
		tag, err := w.Exec(ctx, `UPDATE agents SET state = 'Pending', reason = '' WHERE run_uid = $1 AND state IN ('Paused', 'Failed') AND reason <> $2`, run.UID, byOperator)
		if err != nil {
			return err
		}
		w.changed = true
		if err := w.advance(ctx, run.UID, time.Now()); err != nil || run.Paused {
			return err // resuming a paused run is recorded already
		}
		if tag.RowsAffected() == 0 {
			t, err := getTask(ctx, w, `t.run_uid = $1 AND t.phase = 'Blocked' ORDER BY t.position`, run.UID)
			if err == nil {
				return refuse("InvalidRequest", "task %s is blocked: %s. Use `specter task resume %s/%s` with what it needs", t.Name, t.Why(), run.Name, t.Name)
			}
			if Code(err) == "NotFound" {
				err = nil
			}
			return err
		}
		return w.audit(ctx, run.entry("run.resumed", "succeeded"))
	})
}

// SetRunBudget changes the limits that b names, and keeps the others.
func (c *Control) SetRunBudget(ctx context.Context, by Caller, k spec.Key, b spec.Budget) error {
	return c.onRun(ctx, by, k, "budget", b, func(w *write, s Stored, run Run) error {
		return w.editRun(ctx, s, func(r *spec.TeamRun) {
			r.Budget = run.Budget // which may come from the team
			set := func(to *int64, n int64) {
				if n != 0 {
					*to = n
				}
			}
			set(&r.Budget.Tokens, b.Tokens)
			set(&r.Budget.CachedTokens, b.CachedTokens)
			set(&r.Budget.Turns, b.Turns)
			set((*int64)(&r.Budget.ActiveTime), int64(b.ActiveTime))
		})
	})
}

func (c *Control) CancelRun(ctx context.Context, by Caller, k spec.Key) error {
	return c.onRun(ctx, by, k, "cancel", nil, func(w *write, _ Stored, run Run) error {
		if err := w.audit(ctx, run.entry("run.cancelled", "succeeded")); err != nil {
			return err
		}
		return w.endAll(ctx, run, "Cancelled", "", "")
	})
}

// endAll ends a run with all its tasks. The detail joins the run's reason.
func (w *write) endAll(ctx context.Context, run Run, phase, reason, detail string) error {
	top, err := getTasks(ctx, w, `t.run_uid = $1 AND t.parent_uid IS NULL AND`+unfinished+`ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	rooted := false // then the run ends with that task
	for _, t := range top {
		rooted = rooted || t.Name == spec.RootTask
		if err := w.endTask(ctx, run, t, phase, reason, nil); err != nil {
			return err
		}
	}
	if !rooted {
		if err := w.endRun(ctx, run, phase, reason, nil); err != nil {
			return err
		}
	}
	if detail == "" {
		return nil
	}
	_, err = w.Exec(ctx, `UPDATE runs SET reason = $2 WHERE uid = $1`, run.UID, reason+": "+detail)
	return err
}

func (w *write) checkRunEnded(ctx context.Context, k spec.Key, uid string) error {
	run, err := w.lockRun(ctx, uid)
	if err == nil && !ended(run.Phase) {
		return refuse("InvalidRequest", "%s is still running. Cancel it first.", k)
	}
	return err
}

func (c *Control) runStatus(ctx context.Context, uid string) (*RunStatus, error) {
	var s RunStatus
	// One view of the database, so that the parts agree with each other.
	err := pgx.BeginTxFunc(ctx, c.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) (err error) {
		if s.Run, err = getRun(ctx, tx, uid, ""); err != nil {
			return err
		}
		if s.Agents, err = getAgents(ctx, tx, `a.run_uid = $1 ORDER BY a.member, a.idx`, uid); err != nil {
			return err
		}
		if s.Tasks, err = getTasks(ctx, tx, `t.run_uid = $1 ORDER BY t.position`, uid); err != nil {
			return err
		}
		if s.Activity, err = getActivity(ctx, tx, s.Run); err != nil {
			return err
		}
		if s.Escalations, err = getEscalations(ctx, tx, uid); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT result FROM runs WHERE uid = $1`, uid).Scan(&s.Result)
	})
	return &s, err
}
