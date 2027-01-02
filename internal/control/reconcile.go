package control

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter/internal/spec"
)

// ActiveRuns lists the runs that have not ended.
func (c *Control) ActiveRuns(ctx context.Context) ([]string, error) {
	rows, err := c.db.Query(ctx, `SELECT uid FROM runs WHERE phase IN ('Pending', 'Running') ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

// Reconcile moves a run forward as far as what is stored allows. It is one
// transaction, and repeating it changes nothing.
func (c *Control) Reconcile(ctx context.Context, runUID string, now time.Time) error {
	w := &write{actor: systemActor, operation: uuid.NewString()}
	err := c.transact(ctx, w, func() error { return w.advance(ctx, runUID, now) })
	if Code(err) == "NotFound" {
		return nil // deleted meanwhile
	}
	return wrap(err)
}

// DeleteOldOperations forgets operation keys that nobody will repeat any more,
// and changes that are too old to go on from.
func (c *Control) DeleteOldOperations(ctx context.Context, now time.Time) error {
	_, err := c.db.Exec(ctx, `DELETE FROM operations WHERE created_at < $1`, now.Add(-operationsKept))
	return errors.Join(err, c.forgetChanges(ctx, now.Add(-changesKept)))
}

const unfinished = ` t.phase NOT IN ('Succeeded', 'Failed', 'Cancelled') `

// advance is Reconcile inside a transaction.
func (w *write) advance(ctx context.Context, runUID string, now time.Time) error {
	actor := w.actor
	w.actor = systemActor
	defer func() { w.actor = actor }()
	for _, step := range []func(context.Context, Run, time.Time) error{w.expire, w.start, w.release, w.retryAudit, w.endPauses, w.reachWaiting, w.followAgents, w.failUntaken, w.settleMessages, w.placeReviews, w.placeTasks, w.wakeStuck, w.finishPlan} {
		run, err := w.lockRun(ctx, runUID)
		if err != nil || ended(run.Phase) {
			return err
		}
		if err := step(ctx, run, now); err != nil {
			return err
		}
	}
	return nil
}

// expire fails tasks past their deadline.
func (w *write) expire(ctx context.Context, run Run, now time.Time) error {
	due, err := getTasks(ctx, w, `t.run_uid = $1 AND t.deadline <= $2 AND`+unfinished+`ORDER BY t.position`, run.UID, now)
	if err != nil {
		return err
	}
	for _, t := range due {
		if err := w.endTask(ctx, run, t, "Failed", "DeadlineExceeded", nil); err != nil {
			return err
		}
	}
	return nil
}

// start lets a run begin once the keys for its models are set.
func (w *write) start(ctx context.Context, run Run, _ time.Time) error {
	if run.Phase != "Pending" {
		return nil
	}
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return err
	}
	unset, err := w.unsetKeys(ctx, run.Project, p)
	if err != nil {
		return err
	}
	phase, reason := "Running", ""
	if unset != "" && !run.Interactive {
		return w.failRun(ctx, run, "SecretNotSet", unset)
	}
	if unset != "" {
		phase, reason = "Pending", "SecretNotSet: "+unset
	}
	if phase == run.Phase && reason == run.Reason {
		return nil
	}
	w.changed = true
	_, err = w.Exec(ctx, `UPDATE runs SET phase = $2, reason = $3 WHERE uid = $1`, run.UID, phase, reason)
	return err
}

// release decides about tasks whose dependencies have ended.
func (w *write) release(ctx context.Context, run Run, _ time.Time) error {
	all, err := getTasks(ctx, w, `t.run_uid = $1 ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	byName := map[string]*Task{}
	for i := range all {
		byName[all[i].Name] = &all[i]
	}
	for changed := true; changed; { // one failure may lead to another
		changed = false
		for i := range all {
			t := &all[i]
			if t.Phase != "Pending" {
				continue
			}
			over, failed := true, false
			for _, name := range t.DependsOn {
				phase := byName[name].Phase
				over = over && ended(phase)
				failed = failed || ended(phase) && phase != "Succeeded"
			}
			switch {
			case failed && !t.runAnyway && (over || t.Name != spec.RootTask): // root contains the others, which may finish first
				if err := w.endTask(ctx, run, *t, "Failed", "DependencyFailed", nil); err != nil {
					return err
				}
				t.Phase, changed = "Failed", true
			case over:
				for _, name := range t.DependsOn {
					d := byName[name]
					t.Input.Results = append(t.Input.Results, Outcome{Name: d.Name, Phase: d.Phase, Reason: d.Reason, Result: d.Result})
				}
				if _, err := w.Exec(ctx, `UPDATE tasks SET phase = 'Queued', input = $2 WHERE uid = $1`, t.UID, t.Input); err != nil {
					return err
				}
				t.Phase, w.changed = "Queued", true
			}
		}
	}
	return nil
}

const agentFailed = "AgentFailed"

// followAgents blocks the tasks of failed agents, until those are resumed.
func (w *write) followAgents(ctx context.Context, run Run, _ time.Time) error {
	if !run.Interactive {
		return w.failWithAgents(ctx, run)
	}
	stuck, err := getTasks(ctx, w, `t.run_uid = $1 AND t.phase = 'Running' AND a.state = 'Failed' ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	for _, t := range stuck {
		if err := w.block(ctx, run, t, agentFailed, nil); err != nil {
			return err
		}
	}
	back, err := getTasks(ctx, w, `t.run_uid = $1 AND t.phase = 'Blocked' AND t.reason = $2 AND a.state <> 'Failed' ORDER BY t.position`, run.UID, agentFailed)
	if err != nil {
		return err
	}
	for _, t := range back {
		if _, err := w.Exec(ctx, `UPDATE tasks SET phase = 'Running', reason = '', note = '' WHERE uid = $1`, t.UID); err != nil {
			return err
		}
		if err := w.wake(ctx, t.agentUID); err != nil {
			return err
		}
	}
	return nil
}

// seat is an agent that can be given work.
type seat struct {
	uid, member string
	open        int // unfinished tasks it has
	busy        int // those that use its capacity
}

// seats lists the agents that can take work. A task that waits only for its
// own subtasks uses no capacity, or a lead would be locked up by the work it
// gave to others.
func (w *write) seats(ctx context.Context, run Run) ([]*seat, error) {
	rows, err := w.Query(ctx, `SELECT a.uid, a.member, count(t.uid), count(t.uid) FILTER (WHERE NOT (t.phase = 'Running'
			AND EXISTS (SELECT FROM conversations v WHERE v.task_uid = t.uid AND v.kind = 'task' AND v.resting)
			AND EXISTS (SELECT FROM tasks s WHERE s.parent_uid = t.uid AND s.phase NOT IN ('Succeeded', 'Failed', 'Cancelled'))))
		FROM agents a LEFT JOIN tasks t ON t.agent_uid = a.uid AND t.phase IN ('Running', 'InReview', 'Blocked')
		WHERE a.run_uid = $1 AND a.state NOT IN ('Paused', 'Failed', 'Stopped') GROUP BY a.uid ORDER BY a.member, a.idx`, run.UID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*seat, error) {
		var s seat
		return &s, row.Scan(&s.uid, &s.member, &s.open, &s.busy)
	})
}

// placeTasks gives queued tasks to agents with capacity, oldest first.
func (w *write) placeTasks(ctx context.Context, run Run, _ time.Time) error {
	if run.Paused || run.Phase == "Pending" {
		return nil
	}
	queued, err := getTasks(ctx, w, `t.run_uid = $1 AND t.phase = 'Queued' ORDER BY t.position`, run.UID)
	if err != nil || len(queued) == 0 {
		return err
	}
	seats, err := w.seats(ctx, run)
	if err != nil {
		return err
	}
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return err
	}
	for _, t := range queued {
		role, err := p.role(t.Member)
		if err != nil {
			return err
		}
		var best *seat
		for _, s := range seats {
			if s.member == t.Member && (t.agentUID == "" || t.agentUID == s.uid) && s.busy < role.MaxConcurrentTasks && (best == nil || s.open < best.open) {
				best = s
			}
		}
		if best == nil {
			continue
		}
		best.open++
		best.busy++
		if err := w.place(ctx, run, t.UID, best.uid); err != nil {
			return err
		}
	}
	return nil
}

// wakeStuck tells conversations that rest until a subtask goes on when none can
// any more. Often nothing else tells them, for example if another's blocked
// task keeps the only agent.
func (w *write) wakeStuck(ctx context.Context, run Run, _ time.Time) error {
	rows, err := w.Query(ctx, `SELECT v.uid, t.uid FROM conversations v JOIN tasks t ON t.uid = v.task_uid
		WHERE v.run_uid = $1 AND v.open AND v.resting AND v.kind = 'task' AND t.phase = 'Running' ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	type pair struct{ Conversation, Task string }
	resting, err := pgx.CollectRows(rows, pgx.RowToStructByPos[pair])
	if err != nil {
		return err
	}
	for _, r := range resting {
		t, err := getTask(ctx, w, `t.uid = $1`, r.Task)
		if err != nil {
			return err
		}
		text, err := reminder(ctx, w, talk{uid: r.Conversation, kind: "task", task: t})
		if err != nil {
			return err
		}
		if text != "" {
			if err := w.notify(ctx, run, r.Conversation, text); err != nil {
				return err
			}
		}
	}
	return nil
}

// finishPlan ends a run without an entrypoint once its tasks have ended. A
// run with one ends together with its root task.
func (w *write) finishPlan(ctx context.Context, run Run, _ time.Time) error {
	top, err := getTasks(ctx, w, `t.run_uid = $1 AND t.parent_uid IS NULL ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	succeeded := true
	for _, t := range top {
		if !ended(t.Phase) {
			return nil
		}
		succeeded = succeeded && t.Phase == "Succeeded"
	}
	if !succeeded {
		return w.endRun(ctx, run, "Failed", "TaskFailed", nil)
	}
	r, err := planResult(top)
	if err != nil {
		return err
	}
	return w.endRun(ctx, run, "Succeeded", "", r)
}
