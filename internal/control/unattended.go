package control

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"specter/internal/spec"
)

// In a run that is not interactive, nothing waits for a person. What cannot go
// on is told to the agent that asked for it if that agent can help, and fails
// otherwise.

// maxBlocks is how often such a task may be blocked, so that a creator and its
// helper cannot go round until the deadline.
const maxBlocks = 3

// hopeless reports whether a task that cannot go on has to fail, rather than wait for help.
func (w *write) hopeless(ctx context.Context, run Run, t Task, over *Limit) (bool, error) {
	if run.Interactive {
		return false, nil
	}
	if over != nil { // which is fixed
		return true, nil
	}
	var blocks int
	if err := w.QueryRow(ctx, `SELECT blocks FROM tasks WHERE uid = $1`, t.UID).Scan(&blocks); err != nil {
		return false, err
	}
	if blocks >= maxBlocks {
		return true, nil
	}
	able, err := w.canHelp(ctx, run, t)
	return !able, err
}

// fail ends a task that cannot go on. Its status says why, as if it were blocked.
func (w *write) fail(ctx context.Context, run Run, t Task, reason string, over *Limit) error {
	if _, err := w.Exec(ctx, `UPDATE tasks t SET limit_reached = $2 WHERE uid = $1 AND`+unfinished, t.UID, over); err != nil {
		return err
	}
	t.Limit = over
	if reason == reviewRejected {
		var err error
		if t.Note, err = w.lastReasons(ctx, t); err != nil {
			return err
		}
	}
	return w.endNoted(ctx, run, t, "Failed", reason, nil)
}

// canHelp reports whether the agent that created a task can still help it on,
// which takes a message.
func (w *write) canHelp(ctx context.Context, run Run, t Task) (bool, error) {
	if t.creator == "" || t.agentUID == "" {
		return false, nil
	}
	rows, err := w.Query(ctx, `SELECT f.member, f.idx, a.member, a.idx FROM conversations v JOIN agents f ON f.uid = v.agent_uid, agents a
		WHERE v.uid = $1 AND v.open AND f.state NOT IN ('Failed', 'Stopped') AND a.uid = $2`, t.creator, t.agentUID)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return false, rows.Err()
	}
	var from, to string
	var fromIdx, toIdx int
	if err := rows.Scan(&from, &fromIdx, &to, &toIdx); err != nil {
		return false, err
	}
	rows.Close()
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return false, err
	}
	team := p.team()
	agent := target{agentName(to, toIdx), []string{to}, toIdx}
	for _, kind := range []string{"tell", "ask"} {
		for _, typ := range messageTypes(&team) {
			if mayReach(&team, from, fromIdx, agent, kind, typ).Allowed {
				return true, nil
			}
		}
	}
	return false, nil
}

func messageTypes(team *spec.Team) []string {
	types := []string{"text"}
	for _, m := range team.MessageTypes {
		types = append(types, m.Name)
	}
	return types
}

// freeCreator gives up what the creator of a blocked task has asked in it. It
// cannot help while it waits for that answer.
func (w *write) freeCreator(ctx context.Context, run Run, t Task) error {
	asks, err := w.asks(ctx, `NOT i.answered AND i.from_conversation = $1 AND i.conversation IN (SELECT uid FROM conversations WHERE task_uid = $2)`, null(t.creator), t.UID)
	if err != nil {
		return err
	}
	return w.giveUpBlameless(ctx, run, asks)
}

// giveUpBlameless ends questions so that the asker can go on. It has done
// nothing wrong, so they do not count as its failures.
func (w *write) giveUpBlameless(ctx context.Context, run Run, asks []ask) error {
	before := len(w.failures)
	for _, a := range asks {
		if err := w.giveUp(ctx, run, a, "RecipientFailed"); err != nil {
			return err
		}
	}
	w.failures = w.failures[:before]
	return nil
}

const auditUnavailable = "AuditUnavailable"

// failRun ends a run for a reason that no task or agent can do anything about.
func (w *write) failRun(ctx context.Context, run Run, reason, detail string) error {
	return w.endAll(ctx, run, "Failed", reason, detail)
}

// failWithAgents fails the tasks of failed agents, for the agent's own reason.
// They are not given to others: half of their work may be done.
func (w *write) failWithAgents(ctx context.Context, run Run) error {
	lost, err := getTasks(ctx, w, `t.run_uid = $1 AND t.phase IN ('Running', 'Blocked') AND a.state = 'Failed' ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	for _, t := range lost {
		var reason string
		if err := w.QueryRow(ctx, `SELECT reason, message FROM agents WHERE uid = $1`, t.agentUID).Scan(&reason, &t.Note); err != nil {
			return err
		}
		if err := w.endNoted(ctx, run, t, "Failed", reason, nil); err != nil {
			return err
		}
	}
	return nil
}

// failUntaken fails queued tasks for which no agent is left. One that an
// operator has paused still counts.
func (w *write) failUntaken(ctx context.Context, run Run, _ time.Time) error {
	if run.Interactive {
		return nil
	}
	lost, err := getTasks(ctx, w, `t.run_uid = $1 AND t.phase = 'Queued' AND NOT EXISTS (SELECT FROM agents o WHERE o.run_uid = t.run_uid AND o.member = t.member
		AND (t.agent_uid IS NULL OR o.uid = t.agent_uid) AND o.state NOT IN ('Failed', 'Stopped')) ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	for _, t := range lost {
		if err := w.endTask(ctx, run, t, "Failed", agentFailed, nil); err != nil {
			return err
		}
	}
	return nil
}

const auditRetry = time.Minute

// retryAudit lets agents go on that stopped because audit entries could not be
// written. Failing them could not be recorded either.
func (w *write) retryAudit(ctx context.Context, run Run, now time.Time) error {
	if run.Interactive || run.Paused {
		return nil
	}
	tag, err := w.Exec(ctx, `UPDATE agents SET state = 'Pending', reason = '' WHERE run_uid = $1 AND state = 'Paused' AND reason = $2 AND paused_at <= $3`,
		run.UID, auditUnavailable, now.Add(-auditRetry))
	w.changed = w.changed || err == nil && tag.RowsAffected() > 0
	return err
}

// dropTalk ends a general conversation that its model cannot go on with, and
// what others want from it. That includes the messages shown in the failed
// call, or the next conversation would fail on them too. What came later is
// passed on, and so is what Specter told it. The agent and its tasks go on.
func (w *write) dropTalk(ctx context.Context, run Run, conversation string, shown []string) error {
	asks, err := w.asks(ctx, `i.conversation = $1 AND NOT i.answered AND (i.state <> 'accepted' OR i.id = ANY($2))`, conversation, shown)
	if err != nil {
		return err
	}
	for _, a := range asks {
		if err := w.giveUp(ctx, run, a, "RecipientFailed"); err != nil {
			return err
		}
	}
	rows, err := w.Query(ctx, `SELECT id FROM inbox WHERE conversation = $1 AND state = 'accepted' AND kind = 'tell' AND id = ANY($2) ORDER BY number`, conversation, shown)
	if err != nil {
		return err
	}
	tells, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range tells {
		if err := w.bury(ctx, run, id, "tell", "RecipientFailed"); err != nil {
			return err
		}
	}
	// What the operator said may be the cause too, and is not tried again.
	if _, err := w.Exec(ctx, `UPDATE inbox SET state = 'withdrawn' WHERE conversation = $1 AND state = 'accepted' AND by_operator AND id = ANY($2)`, conversation, shown); err != nil {
		return err
	}
	rows, err = w.Query(ctx, `SELECT id FROM inbox WHERE conversation = $1 AND state = 'accepted' AND kind = 'notice' AND id <> ALL(coalesce($2, '{}'::uuid[]))`, conversation, shown)
	if err != nil {
		return err
	}
	notices, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var agent string
	if err := w.QueryRow(ctx, `SELECT agent_uid FROM conversations WHERE uid = $1`, conversation).Scan(&agent); err != nil {
		return err
	}
	if err := w.closeConversation(ctx, run, conversation); err != nil || len(notices) == 0 {
		return err
	}
	return w.move(ctx, run, agent, notices)
}

// move puts messages that an agent has not read into its general conversation.
func (w *write) move(ctx context.Context, run Run, agent string, ids []string) error {
	general, err := w.general(ctx, run, agent)
	if err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `UPDATE inbox SET conversation = $2, state = 'accepted' WHERE id = ANY($1)`, ids, general); err != nil {
		return err
	}
	return w.wake(ctx, agent)
}
