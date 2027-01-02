package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter/api"
	"specter/internal/audit"
	"specter/internal/model"
	"specter/internal/spec"
)

const byOperator = "PausedByOperator"

// onAgent changes one agent on a user's behalf. The agent is named without its run.
func (c *Control) onAgent(ctx context.Context, by Caller, k spec.Key, agent, name string, fn func(*write, Run, AgentStatus) error) error {
	return c.onRun(ctx, by, k, name, agent, func(w *write, _ Stored, run Run) error {
		a, err := findAgent(ctx, w, run, agent)
		if err != nil {
			return err
		}
		w.changed = true
		if err := fn(w, run, a); err != nil {
			return err
		}
		return w.advance(ctx, run.UID, time.Now())
	})
}

func findAgent(ctx context.Context, q queryer, run Run, agent string) (AgentStatus, error) {
	all, err := getAgents(ctx, q, `a.run_uid = $1`, run.UID)
	if err != nil {
		return AgentStatus{}, err
	}
	for _, a := range all {
		if a.Address == run.Name+"/"+agent {
			return a, nil
		}
	}
	return AgentStatus{}, refuse("NotFound", "%s has no agent %s", run.Name, agent)
}

func agentEntry(r Run, action string, a AgentStatus) audit.Entry {
	e := runEntry(r, action, "succeeded")
	e.Target = audit.Target{Kind: "Agent", ID: a.UID, Name: a.Address}
	return e
}

// PauseAgent stops an agent after its current step. It keeps its work and
// still gets messages. Only ResumeAgent ends such a pause.
func (c *Control) PauseAgent(ctx context.Context, by Caller, k spec.Key, agent string) error {
	return c.onAgent(ctx, by, k, agent, "pauseAgent", func(w *write, run Run, a AgentStatus) error {
		if a.State == "Failed" || a.Reason == byOperator {
			return refuse("InvalidRequest", "%s is not running: %s", a.Address, strings.TrimSpace(a.State+" "+a.Reason))
		}
		if _, err := w.Exec(ctx, `UPDATE agents SET state = 'Paused', reason = $2, limit_reached = NULL WHERE uid = $1`, a.UID, byOperator); err != nil {
			return err
		}
		e := agentEntry(run, "agent.paused", a)
		e.Reason = &audit.Reason{Code: byOperator}
		return w.audit(ctx, e)
	})
}

// ResumeAgent lets a paused or failed agent go on.
func (c *Control) ResumeAgent(ctx context.Context, by Caller, k spec.Key, agent string) error {
	return c.onAgent(ctx, by, k, agent, "resumeAgent", func(w *write, run Run, a AgentStatus) error {
		if a.State != "Paused" && a.State != "Failed" {
			return refuse("InvalidRequest", "%s is neither paused nor failed", a.Address)
		}
		if a.Reason == "RunPaused" {
			return refuse("InvalidRequest", "the whole run is paused. Use `specter run resume %s`", run.Name)
		}
		return w.letGo(ctx, run, a)
	})
}

// letGo ends an agent's pause, unless the whole run is paused.
func (w *write) letGo(ctx context.Context, run Run, a AgentStatus) error {
	if _, err := w.Exec(ctx, `UPDATE agents a SET limit_reached = NULL, reason = CASE WHEN $2 THEN 'RunPaused' ELSE '' END, state = CASE WHEN $2 THEN 'Paused'
		WHEN EXISTS (SELECT FROM conversations v WHERE v.agent_uid = a.uid AND v.open) THEN 'Pending' ELSE 'Idle' END WHERE uid = $1`, a.UID, run.Paused); err != nil {
		return err
	}
	w.changed = true
	return w.audit(ctx, agentEntry(run, "agent.resumed", a))
}

// onTask changes one unfinished task on a user's behalf.
func (c *Control) onTask(ctx context.Context, by Caller, k spec.Key, task, name, text string, fn func(*write, Run, Task) error) error {
	return c.onRun(ctx, by, k, name, []string{task, text}, func(w *write, _ Stored, run Run) error {
		t, err := getTask(ctx, w, `t.run_uid = $1 AND t.name = $2`, run.UID, task)
		if Code(err) == "NotFound" {
			return refuse("NotFound", "%s has no task %s", run.Name, task)
		}
		if err != nil {
			return err
		}
		if ended(t.Phase) {
			return refuse("InvalidRequest", "task %s has already ended: %s", task, t.Phase)
		}
		w.changed = true
		if err := fn(w, run, t); err != nil {
			return err
		}
		return w.advance(ctx, run.UID, time.Now())
	})
}

// CancelTaskAs cancels a task and its subtasks for a user.
func (c *Control) CancelTaskAs(ctx context.Context, by Caller, k spec.Key, task string) error {
	return c.onTask(ctx, by, k, task, "cancelTask", "", func(w *write, run Run, t Task) error {
		if t.Name == spec.RootTask {
			return refuse("InvalidRequest", "the run ends with its root task. Use `specter run cancel %s`", run.Name)
		}
		return w.endTask(ctx, run, t, "Cancelled", "", nil)
	})
}

// ResumeTask gives a blocked task what it was missing.
func (c *Control) ResumeTask(ctx context.Context, by Caller, k spec.Key, task, text string) error {
	return c.onTask(ctx, by, k, task, "resumeTask", text, func(w *write, run Run, t Task) error {
		switch {
		case t.Phase != "Blocked":
			return refuse("InvalidRequest", "task %s is not blocked: it is %s", task, t.Phase)
		case strings.TrimSpace(text) == "":
			return refuse("InvalidRequest", "say what the task needs to go on")
		case t.Reason == agentFailed:
			return refuse("InvalidRequest", "the agent of task %s has failed. Use `specter agent resume %s`", task, t.Agent)
		case t.Reason == "BudgetExceeded" && t.Limit != nil:
			return refuse("InvalidRequest", "task %s has reached a limit of %s, which is fixed for this run. Cancel it, and start another run with a higher one", task, t.Limit)
		}
		var conversation string
		if err := w.QueryRow(ctx, `SELECT uid FROM conversations WHERE task_uid = $1 AND kind = 'task' AND open`, t.UID).Scan(&conversation); err != nil {
			return err
		}
		if err := w.clean(ctx, run.Project, &text); err != nil {
			return err
		}
		if err := w.notify(ctx, run, conversation, operatorSays+text); err != nil { // which resumes it
			return err
		}
		return w.audit(ctx, taskEntry(run, "task.resumed", "succeeded", t.UID, t.Name))
	})
}

const operatorSays = "The operator says:\n"

// MessageAgent tells an agent something on a user's behalf. It goes to the
// conversation of the task that the agent works on, which goes on if it was
// blocked, and otherwise to the general one. Nothing waits for an answer.
func (c *Control) MessageAgent(ctx context.Context, by Caller, k spec.Key, agent, text string) (api.Sent, error) {
	return change(ctx, c, by, "messageAgent", []any{k, agent, text}, false, func(w *write) (sent api.Sent, err error) {
		if strings.TrimSpace(text) == "" {
			return sent, refuse("InvalidRequest", "say something to the agent")
		}
		if len(text) > maxBody {
			return sent, refuse("InvalidRequest", "a message may have at most %d KiB", maxBody>>10)
		}
		if err := lockProject(ctx, w, k.Project); err != nil {
			return sent, err
		}
		s, err := get(ctx, w, k)
		if err != nil {
			return sent, err
		}
		run, err := w.lockRun(ctx, s.UID)
		if err != nil {
			return sent, err
		}
		if ended(run.Phase) {
			return sent, refuse("RecipientFailed", "%s has already ended: %s", k, run.Phase)
		}
		a, err := findAgent(ctx, w, run, agent)
		if err != nil {
			return sent, err
		}
		if a.State == "Failed" || a.State == "Stopped" {
			return sent, refuse("RecipientFailed", "%s takes no messages: it is %s", a.Address, a.State)
		}
		var conversation string
		err = w.QueryRow(ctx, `SELECT v.uid, t.name FROM conversations v JOIN tasks t ON t.uid = v.task_uid
			WHERE v.agent_uid = $1 AND v.open AND v.kind = 'task' AND NOT (t.phase = 'InReview' OR t.phase = 'Blocked' AND t.reason = 'BudgetExceeded')
			ORDER BY v.created_at DESC LIMIT 1`, a.UID).Scan(&conversation, &sent.Task)
		if errors.Is(err, pgx.ErrNoRows) {
			conversation, err = w.general(ctx, run, a.UID)
		}
		if err != nil {
			return sent, err
		}
		if err := w.clean(ctx, run.Project, &text); err != nil {
			return sent, err
		}
		id := uuid.NewString()
		number, err := w.deliver(ctx, run, letter{id: id, to: a.UID, kind: "notice", typ: spec.TextType, body: body{Text: operatorSays + text}, thread: id, depth: 1, conversation: conversation, byOperator: true})
		if err != nil {
			return sent, err
		}
		sent.ID = fmt.Sprintf("m%d", number)
		e := agentEntry(run, "operator.messaged", a)
		e.Details = map[string]any{"message": sent.ID}
		if err := w.audit(ctx, e); err != nil {
			return sent, err
		}
		return sent, w.advance(ctx, run.UID, time.Now())
	})
}

// Transcript is one conversation of an agent.
type Transcript struct {
	UID   string          `json:"uid"`
	Kind  string          `json:"kind"`
	Task  string          `json:"task,omitempty"`
	Open  bool            `json:"open"`
	Turns []model.Message `json:"turns"`
}

// Transcripts returns an agent's conversations, after recording who read them.
func (c *Control) Transcripts(ctx context.Context, by Caller, k spec.Key, agent string) ([]Transcript, error) {
	run, a, err := c.agentOf(ctx, k, agent)
	if err != nil {
		return nil, err
	}
	if _, err := c.record(ctx, by, agentEntry(run, "transcript.read", a)); err != nil {
		return nil, err
	}
	rows, err := c.db.Query(ctx, `SELECT v.uid, v.kind, coalesce(t.name, ''), v.open FROM conversations v LEFT JOIN tasks t ON t.uid = v.task_uid
		WHERE v.agent_uid = $1 ORDER BY v.created_at, v.uid`, a.UID)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (t Transcript, err error) {
		err = row.Scan(&t.UID, &t.Kind, &t.Task, &t.Open)
		return t, err
	})
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Turns, err = allTurns(ctx, c.db, all[i].UID); err != nil {
			return nil, err
		}
	}
	return all, nil
}

// NumberedTurn is one turn with its place.
type NumberedTurn struct {
	Conversation, Kind, Task string
	Number                   int64
	Turn                     model.Message
}

// OpenTranscript finds an agent whose transcript is to be followed, after
// recording who reads it.
func (c *Control) OpenTranscript(ctx context.Context, by Caller, k spec.Key, agent string) (uid string, err error) {
	run, a, err := c.agentOf(ctx, k, agent)
	if err != nil {
		return "", err
	}
	_, err = c.record(ctx, by, agentEntry(run, "transcript.read", a))
	return a.UID, err
}

// TurnsSince lists an agent's turns that were written since a position, or all
// of them without one, and the position to go on from. Turns are never
// forgotten, so a position stays good. exists is false once the agent is gone.
func (c *Control) TurnsSince(ctx context.Context, agent, position string) (all []NumberedTurn, next string, exists bool, err error) {
	next, err = c.view(ctx, func(tx pgx.Tx, database string) error {
		since := "0"
		if position != "" {
			if since, err = transaction(ctx, tx, database, position); err != nil {
				return err
			}
		}
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM agents WHERE uid = $1)`, agent).Scan(&exists); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT v.uid, v.kind, coalesce(t.name, ''), u.seq, u.body FROM turns u JOIN conversations v ON v.uid = u.conversation_uid
			LEFT JOIN tasks t ON t.uid = v.task_uid WHERE v.agent_uid = $1 AND u.xid >= $2::text::xid8 ORDER BY v.created_at, v.uid, u.seq`, agent, since)
		if err != nil {
			return err
		}
		all, err = pgx.CollectRows(rows, pgx.RowToStructByPos[NumberedTurn])
		return err
	})
	return all, next, exists, err
}

func (c *Control) agentOf(ctx context.Context, k spec.Key, agent string) (Run, AgentStatus, error) {
	s, err := c.Get(ctx, k)
	if err != nil {
		return Run{}, AgentStatus{}, err
	}
	r, ok := s.Status.(*RunStatus)
	if !ok {
		return Run{}, AgentStatus{}, errors.New("the run has no status")
	}
	a, err := findAgent(ctx, c.db, r.RunState, agent)
	return r.RunState, a, err
}

// ContactsOf lists whom an agent, named without its run, may message now.
func (c *Control) ContactsOf(ctx context.Context, k spec.Key, agent, query string) (ContactList, error) {
	_, a, err := c.agentOf(ctx, k, agent)
	if err != nil {
		return ContactList{}, err
	}
	l, err := c.Contacts(ctx, a.UID, query)
	if err != nil {
		return l, fmt.Errorf("contacts of %s: %w", a.Address, err)
	}
	return l, nil
}
