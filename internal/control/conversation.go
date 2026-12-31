package control

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
)

// Conversation is one line of an agent's work: a task, a review, or whatever
// belongs to neither.
type Conversation struct {
	UID      string
	Kind     string      // task, review or general
	Task     *Task       // for a review, the task under review
	Resting  bool        // it waits for a message
	Edits    int64       // how many stored turns differ from what the host sent
	Reminder string      // what to tell a model that stops now; empty if it may
	Review   *ReviewWork // only for a review
}

// Unread is a message that no committed turn has read.
type Unread struct {
	ID, Conversation, Text string
}

// Work is all that an agent has open.
type Work struct {
	Conversations []Conversation
	Unread        []Unread
}

// Wanted is an agent that should be running.
type Wanted struct {
	AgentUID, Address, State string
	Epoch                    int64
	Mark                     int64 // rises when there is something new for it
}

const runnable = ` r.phase = 'Running' AND NOT r.paused AND a.state IN ('Pending', 'Active') `

// Wanted lists the agents that should be running.
func (c *Control) Wanted(ctx context.Context) ([]Wanted, error) {
	rows, err := c.db.Query(ctx, `SELECT a.uid, o.name || '/' || a.member || '-' || a.idx, a.state, a.epoch, a.mark
		FROM agents a JOIN runs r ON r.uid = a.run_uid JOIN objects o ON o.uid = r.uid
		WHERE `+runnable+` ORDER BY r.created_at, a.member, a.idx`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Wanted])
}

// wake tells an agent's host that there is something new for it.
func (w *write) wake(ctx context.Context, agent string) error {
	w.changed = true
	_, err := w.Exec(ctx, `UPDATE agents SET mark = mark + 1, state = CASE state WHEN 'Idle' THEN 'Pending' ELSE state END WHERE uid = $1`, agent)
	return err
}

func (w *write) openConversation(ctx context.Context, run Run, agent, kind string, task *string) (string, error) {
	uid := uuid.NewString()
	// A general conversation starts at rest, because it begins with a message.
	_, err := w.Exec(ctx, `INSERT INTO conversations (uid, run_uid, agent_uid, kind, task_uid, resting, created_at)
		VALUES ($1, $2, $3, $4, $5, $4 = 'general', now())`, uid, run.UID, agent, kind, task)
	if err != nil {
		return "", err
	}
	return uid, w.wake(ctx, agent)
}

// talk is an open conversation, as seen by a write.
type talk struct {
	uid, kind string
	task      Task // zero for a general conversation
}

// inConversation makes a change on behalf of one of an agent's open conversations.
func (c *Control) inConversation(ctx context.Context, ref AgentRef, uid string, fn func(*write, Run, talk) error) error {
	return c.asAgent(ctx, ref, func(w *write, run Run) error {
		t := talk{uid: uid}
		var open bool
		var task *string
		err := w.QueryRow(ctx, `SELECT kind, task_uid, open FROM conversations WHERE uid = $1 AND agent_uid = $2`, uid, ref.UID).
			Scan(&t.kind, &task, &open)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such conversation")
		}
		if err != nil {
			return err
		}
		if !open {
			return refuse("ConversationEnded", "this conversation has ended")
		}
		if task != nil {
			if t.task, err = getTask(ctx, w, `t.uid = $1`, *task); err != nil {
				return err
			}
		}
		return fn(w, run, t)
	})
}

// Work returns an agent's open conversations and what they have not read.
func (c *Control) Work(ctx context.Context, ref AgentRef) (Work, error) {
	var out Work
	err := pgx.BeginTxFunc(ctx, c.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var epoch int64
		err := tx.QueryRow(ctx, `SELECT epoch FROM agents WHERE uid = $1`, ref.UID).Scan(&epoch)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such agent")
		}
		if err != nil {
			return err
		}
		if epoch != ref.Epoch {
			return refuse("StaleEpoch", "the agent was started again")
		}
		rows, err := tx.Query(ctx, `SELECT uid, kind, coalesce(task_uid::text, ''), resting, edits FROM conversations
			WHERE agent_uid = $1 AND open ORDER BY created_at, uid`, ref.UID)
		if err != nil {
			return err
		}
		var tasks []string
		out.Conversations, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (v Conversation, err error) {
			var task string
			err = row.Scan(&v.UID, &v.Kind, &task, &v.Resting, &v.Edits)
			tasks = append(tasks, task)
			return v, err
		})
		if err != nil {
			return err
		}
		for i := range out.Conversations {
			v := &out.Conversations[i]
			t := talk{uid: v.UID, kind: v.Kind}
			if tasks[i] != "" {
				if t.task, err = getTask(ctx, tx, `t.uid = $1`, tasks[i]); err != nil {
					return err
				}
				v.Task = &t.task
			}
			if v.Kind == "review" {
				if v.Review, err = reviewOfConversation(ctx, tx, v.UID, t.task); err != nil {
					return err
				}
			}
			if v.Reminder, err = reminder(ctx, tx, t); err != nil {
				return err
			}
			if t.kind == "task" && t.task.Phase != "Running" {
				continue // it reads nothing while it is blocked or under review
			}
			if err := unread(ctx, tx, v.UID, &out.Unread); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

const (
	unreadMessages = 100
	unreadBytes    = 256 << 10
)

// unread adds a conversation's oldest unread messages, up to a size limit.
func unread(ctx context.Context, q queryer, conversation string, all *[]Unread) error {
	// An answer that a tool call waits for is that call's result, not a message.
	rows, err := q.Query(ctx, `SELECT i.id, i.conversation, i.number, coalesce(o.name || '/' || a.member || '-' || a.idx, ''), i.kind, i.type, i.body, i.reason,
			(SELECT number FROM inbox q WHERE q.id = i.reply_to)
		FROM inbox i JOIN conversations v ON v.uid = i.conversation LEFT JOIN agents a ON a.uid = i.from_agent LEFT JOIN objects o ON o.uid = a.run_uid
		WHERE i.conversation = $1 AND i.state = 'accepted' AND NOT coalesce(i.reply_to = ANY(v.waiting_for), false)
		ORDER BY i.number LIMIT $2`, conversation, unreadMessages)
	if err != nil {
		return err
	}
	defer rows.Close()
	size := 0
	for rows.Next() {
		var u Unread
		var m incoming
		if err := rows.Scan(&u.ID, &u.Conversation, &m.number, &m.from, &m.kind, &m.typ, &m.body, &m.reason, &m.asked); err != nil {
			return err
		}
		u.Text = m.String()
		if size += len(u.Text); size > unreadBytes && size > len(u.Text) {
			break
		}
		*all = append(*all, u)
	}
	return rows.Err()
}

// Reminder is sent once when the model stops without ending its task.
const Reminder = "You stopped without finishing. Call task_complete with your result, or task_block with the reason."

const reviewReminder = "You stopped without deciding. Call task_review to approve the result, or to reject it with your reasons."

// reminder says what a model still has to do, or nothing if it may rest,
// because something will wake it.
func reminder(ctx context.Context, q queryer, t talk) (string, error) {
	switch t.kind {
	case "task", "review":
		if t.kind == "task" && t.task.Phase != "Running" {
			return "", nil
		}
		if wake, err := wakesItself(ctx, q, t.uid); err != nil || wake {
			return "", err
		}
		if t.kind == "review" {
			return reviewReminder, nil
		}
		subtasks, err := getTasks(ctx, q, `t.parent_uid = $1 AND`+unfinished+`ORDER BY t.position`, t.task.UID)
		if err != nil {
			return "", err
		}
		open := map[string]bool{}
		for _, s := range subtasks {
			open[s.Name] = true
		}
		var blocked, untaken, behind []string
		for _, s := range subtasks {
			switch s.Phase {
			case "Running", "InReview":
				return "", nil // if its agent is paused, that is for the operator to end
			case "Pending":
				if !slices.ContainsFunc(s.DependsOn, func(d string) bool { return open[d] }) {
					return "", nil
				}
			case "Queued":
				if ok, err := canBeTaken(ctx, q, s, false); err != nil || ok {
					return "", err
				}
				if ok, err := canBeTaken(ctx, q, s, true); err != nil {
					return "", err
				} else if ok {
					behind = append(behind, s.Name)
				}
				untaken = append(untaken, s.Name)
			case "Blocked":
				blocked = append(blocked, s.Name)
			}
		}
		if blocked == nil && behind != nil {
			return "", nil // whoever created the blocked tasks is told, or they have failed
		}
		text := Reminder
		if blocked != nil {
			text += " Blocked subtasks: " + strings.Join(blocked, ", ") + "."
		}
		if untaken != nil {
			text += " Subtasks that no agent can take, because of blocked tasks or failed agents: " + strings.Join(untaken, ", ") + "."
		}
		if text != Reminder {
			text += " Nothing else is in progress, so they will not go on without you."
		}
		return text, nil
	case "general":
		var owed []string
		err := q.QueryRow(ctx, `SELECT coalesce(array_agg('m' || number ORDER BY number), '{}') FROM inbox
			WHERE conversation = $1 AND kind = 'ask' AND state = 'consumed' AND NOT answered`, t.uid).Scan(&owed)
		if err != nil || len(owed) == 0 {
			return "", err
		}
		if wake, err := wakesItself(ctx, q, t.uid); err != nil || wake {
			return "", err
		}
		return "Text outside a tool call is not delivered to anyone. Use reply to answer " + strings.Join(owed, ", ") + ", or to decline.", nil
	}
	return "", nil
}

// wakesItself reports whether something other than a subtask will wake a
// conversation: a timer, an answer or an unread message.
func wakesItself(ctx context.Context, q queryer, conversation string) (yes bool, err error) {
	err = q.QueryRow(ctx, `SELECT`+wakes+`FROM conversations v WHERE v.uid = $1`, conversation).Scan(&yes)
	return yes, err
}

// canBeTaken reports whether an agent can take a queued task, now or once it
// has finished other work. Blocked tasks may keep an agent's places for ever,
// but in a run that is not interactive, other creators' can be ignored: they get
// help, or fail.
func canBeTaken(ctx context.Context, q queryer, t Task, ignore bool) (yes bool, err error) {
	run, err := getRun(ctx, q, t.runUID, "")
	if err != nil {
		return false, err
	}
	if ignore && run.Interactive {
		return false, nil
	}
	p, err := loadSnapshot(ctx, q, run.Snapshot)
	if err != nil {
		return false, err
	}
	role, err := p.role(t.Member)
	if err != nil {
		return false, err
	}
	err = q.QueryRow(ctx, `SELECT EXISTS (SELECT FROM agents a WHERE a.run_uid = $1 AND a.member = $2 AND ($3::uuid IS NULL OR a.uid = $3) AND a.state NOT IN ('Failed', 'Stopped')
		AND (SELECT count(*) FROM tasks b WHERE b.agent_uid = a.uid AND b.phase = 'Blocked' AND NOT ($5 AND b.parent_uid IS DISTINCT FROM $6::uuid)) < $4)`, t.runUID, t.Member, null(t.agentUID), role.MaxConcurrentTasks, ignore, null(t.parentUID)).Scan(&yes)
	return yes, err
}

// Turns returns what the model still sees of a conversation, in order.
func (c *Control) Turns(ctx context.Context, conversation string) ([]model.Message, error) {
	return turnsFrom(ctx, c.db, conversation, `(SELECT view_from FROM conversations WHERE uid = $1)`)
}

// allTurns also returns what summaries have replaced.
func allTurns(ctx context.Context, q queryer, conversation string) ([]model.Message, error) {
	return turnsFrom(ctx, q, conversation, `0`)
}

func turnsFrom(ctx context.Context, q queryer, conversation, first string) ([]model.Message, error) {
	rows, err := q.Query(ctx, `SELECT body FROM turns WHERE conversation_uid = $1 AND seq >= `+first+` ORDER BY seq`, conversation)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[model.Message])
}

// addTurns stores turns without the values of secrets. The conversation's
// edits tell its host that what is stored differs from what it sent.
func (w *write) addTurns(ctx context.Context, ref AgentRef, conversation string, ms ...model.Message) error {
	_, err := w.storeTurns(ctx, ref, conversation, ms)
	return err
}

// storeTurns returns the turns as they are stored.
func (w *write) storeTurns(ctx context.Context, ref AgentRef, conversation string, ms []model.Message) ([]model.Message, error) {
	s, err := w.scrub(ctx, w.project)
	if err != nil {
		return nil, err
	}
	stored := make([]model.Message, len(ms))
	edits := 0
	for i, m := range ms {
		m, edited := scrubMessage(s, m)
		if edited {
			edits++
		}
		stored[i] = m
		var images []string
		for _, r := range m.ToolResults {
			for _, i := range r.Images {
				images = append(images, i.Hash)
			}
		}
		if _, err := w.Exec(ctx, `INSERT INTO turns (conversation_uid, seq, epoch, body, images)
			SELECT $1, coalesce(max(seq), 0) + 1, $2, $3, $4 FROM turns WHERE conversation_uid = $1`, conversation, ref.Epoch, m, images); err != nil {
			return nil, err
		}
	}
	if edits > 0 {
		_, err = w.Exec(ctx, `UPDATE conversations SET edits = edits + $2 WHERE uid = $1`, conversation, edits)
	}
	return stored, err
}

// DropRaw forgets the provider's own form of a conversation's replies, which it
// no longer accepts. Their texts and tool calls stay.
func (c *Control) DropRaw(ctx context.Context, ref AgentRef, conversation string) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, _ Run, _ talk) error {
		rows, err := w.Query(ctx, `SELECT seq, body FROM turns WHERE conversation_uid = $1`, conversation)
		if err != nil {
			return err
		}
		type turn struct {
			Seq  int64
			Body model.Message
		}
		turns, err := pgx.CollectRows(rows, pgx.RowToStructByPos[turn])
		if err != nil {
			return err
		}
		for _, t := range turns {
			if t.Body.Raw == nil {
				continue
			}
			t.Body.Raw = nil
			if _, err := w.Exec(ctx, `UPDATE turns SET body = $3 WHERE conversation_uid = $1 AND seq = $2`, conversation, t.Seq, t.Body); err != nil {
				return err
			}
		}
		_, err = w.Exec(ctx, `UPDATE conversations SET edits = edits + 1 WHERE uid = $1`, conversation)
		return err
	})
}

// CommitResult adds the results of tool calls.
func (c *Control) CommitResult(ctx context.Context, ref AgentRef, conversation string, m model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, _ Run, _ talk) error {
		return w.addTurns(ctx, ref, conversation, m)
	})
}

func (w *write) rest(ctx context.Context, conversation string) error {
	_, err := w.Exec(ctx, `UPDATE conversations SET resting = true WHERE uid = $1`, conversation)
	return err
}
