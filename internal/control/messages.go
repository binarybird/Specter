package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter/internal/audit"
	"specter/internal/model"
	"specter/internal/policy"
	"specter/internal/spec"
)

const (
	maxBody        = 256 << 10
	askDeadline    = 30 * time.Minute
	maxAskDeadline = 24 * time.Hour
	tellKept       = 24 * time.Hour // unread
	maxTimers      = 10
	maxTimer       = 24 * time.Hour
)

// Outgoing is a message as its sender gives it.
type Outgoing struct {
	ID, To, Kind, Type, Text string
	Data                     json.RawMessage
	Deadline                 time.Duration // for an ask; 0 means 30 minutes
	Wait                     bool          // the conversation waits for the answer
}

// Accepted says where a message went. Busy means that the conversation which
// gets it is in the middle of a step.
type Accepted struct {
	Number int64
	Agent  string
	Busy   bool
}

// Answer is what came of an ask. Error is empty, or says why there is no answer.
type Answer struct {
	ID         string // of the reply
	Number     int64  // of the ask
	From, Text string
	Data       json.RawMessage
	Error      string
}

type body struct {
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// MessageID gives a tool call's message the same ID each time, so that a call
// made again after a crash sends nothing twice.
func MessageID(conversation, callID string) string {
	space, _ := uuid.Parse(conversation)
	return uuid.NewSHA1(space, []byte(callID)).String()
}

// incoming is a message as its recipient reads it.
type incoming struct {
	number          int64
	from, kind, typ string
	body            body
	asked           *int64 // for a reply, the number of the ask
	reason          string // why there is no answer
}

func (m incoming) String() string {
	text := m.body.String()
	switch {
	case m.kind == "notice":
		return "Notice from Specter:\n" + text
	case m.kind == "reply" && m.reason == "Refused":
		return fmt.Sprintf("%s declined to answer m%d:\n%s", m.from, *m.asked, text)
	case m.kind == "reply" && m.reason != "":
		return fmt.Sprintf("Notice from Specter:\nThere will be no answer to m%d: %s.", *m.asked, m.reason)
	case m.kind == "reply":
		return fmt.Sprintf("Answer to m%d from %s:\n%s", *m.asked, m.from, text)
	}
	kind := m.kind
	if m.typ != spec.TextType {
		kind += ", " + m.typ
	}
	how := ""
	if m.kind == "ask" {
		how = " Answer with reply."
	}
	return fmt.Sprintf("Message m%d from %s (%s).%s\n%s", m.number, m.from, kind, how, text)
}

// checkBody checks a message's type and content.
func checkBody(team *spec.Team, m Outgoing) error {
	if m.Text == "" && m.Data == nil {
		return refuse("InvalidMessage", "the message is empty")
	}
	if b, err := json.Marshal(body{m.Text, m.Data}); err != nil || len(b) > maxBody {
		return refuse("InvalidMessage", "the message is larger than %d KiB, or its data is not JSON", maxBody>>10)
	}
	if m.Type == spec.TextType {
		return nil
	}
	i := slices.IndexFunc(team.MessageTypes, func(t spec.MessageType) bool { return t.Name == m.Type })
	if i < 0 {
		return refuse("InvalidMessage", "the team has no message type of that name")
	}
	if err := checkResult(team.MessageTypes[i].Schema, m.Data); err != nil {
		return refuse("InvalidMessage", "data does not match the message type's schema: %v", err)
	}
	return nil
}

// Record gives the tool result to store with a message, or nil for none yet.
type Record func(Accepted, error) *model.Message

// recordRefusal stores a refused message's tool result and an entry about it,
// without its content. The caller then commits, though nothing was sent.
func (w *write) recordRefusal(ctx context.Context, run Run, ref AgentRef, t talk, id string, details map[string]any, cause error, record Record) error {
	var err *Error
	errors.As(cause, &err)
	if record != nil {
		if m := record(Accepted{}, err); m != nil {
			if err := w.addTurns(ctx, ref, t.uid, *m); err != nil {
				return err
			}
		}
	}
	if id == "" { // a reply needs none
		id = uuid.NewString()
	}
	e := runEntry(run, "message.denied", "denied")
	e.Target = audit.Target{Kind: "Message", ID: id}
	e.Context.Task = t.task.UID
	e.Details = details
	e.Reason = &audit.Reason{Code: err.Code}
	if !errors.As(cause, new(blameless)) {
		w.messageFailed(run, ref.UID, "", err.Code)
	}
	return w.audit(ctx, e)
}

// SendMessage accepts a tell or an ask, or refuses it. Repeating it with the
// same ID returns the first outcome.
func (c *Control) SendMessage(ctx context.Context, ref AgentRef, conversation string, m Outgoing, record Record) (out Accepted, err error) {
	var refused *Error
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if err := w.cleanOutgoing(ctx, run, &m); err != nil {
			return err
		}
		details := map[string]any{"kind": m.Kind}
		var err error
		if out, err = w.send(ctx, run, ref, t, m, details); errors.As(err, &refused) {
			return w.recordRefusal(ctx, run, ref, t, m.ID, details, err, record)
		}
		if err != nil || record == nil {
			return err
		}
		if r := record(out, nil); r != nil {
			return w.addTurns(ctx, ref, t.uid, *r)
		}
		return nil
	})
	if err == nil && refused != nil {
		err = refused
	}
	return out, err
}

func (w *write) cleanOutgoing(ctx context.Context, run Run, m *Outgoing) error {
	return errors.Join(w.clean(ctx, run.Project, &m.Text), w.cleanJSON(ctx, run.Project, &m.Data))
}

// send makes every check before it changes anything.
func (w *write) send(ctx context.Context, run Run, ref AgentRef, t talk, m Outgoing, details map[string]any) (Accepted, error) {
	var out Accepted
	err := w.QueryRow(ctx, `SELECT i.number, o.name || '/' || a.member || '-' || a.idx FROM inbox i JOIN agents a ON a.uid = i.to_agent
		JOIN objects o ON o.uid = a.run_uid WHERE i.id = $1`, m.ID).Scan(&out.Number, &out.Agent)
	if !errors.Is(err, pgx.ErrNoRows) {
		return out, err // sent before, or a failure
	}
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return out, err
	}
	team := p.team()
	if !slices.Contains(spec.MessageKinds, m.Kind) {
		return out, refuse("InvalidMessage", "there is no message kind of that name")
	}
	if err := checkBody(&team, m); err != nil {
		return out, err
	}
	keep := tellKept
	if m.Kind == "ask" {
		if keep = m.Deadline; keep == 0 {
			keep = askDeadline
		}
		if keep < time.Second || keep > maxAskDeadline {
			return out, refuse("InvalidMessage", "a deadline is between 1 second and 24 hours")
		}
	}
	var member string
	var idx int
	if err := w.QueryRow(ctx, `SELECT member, idx FROM agents WHERE uid = $1`, ref.UID).Scan(&member, &idx); err != nil {
		return out, err
	}
	to, known := findTarget(&team, run.Name, m.To)
	if !known {
		return out, refuse("UnknownRecipient", "this team has no agent, member or group of that name")
	}
	details["to"], details["type"] = to.name, m.Type
	if !hasOthers(&team, member, idx, to) {
		return out, refuse("UnknownRecipient", "there is nobody else at %s", to.name)
	}
	if d := mayReach(&team, member, idx, to, m.Kind, m.Type); !d.Allowed {
		return out, refuse("Denied", "you may not send this kind and type of message to %s: %s", to.name, d.Rule)
	}
	thread, depth, err := w.cause(ctx, t.uid, m.ID)
	if err != nil {
		return out, err
	}
	limits := team.Communication.Limits
	var length int
	if err := w.QueryRow(ctx, `SELECT count(*) FROM inbox WHERE thread = $1`, thread).Scan(&length); err != nil {
		return out, err
	}
	if depth > limits.Depth || length >= limits.ThreadMessages {
		return out, refuse("LoopLimit", "this exchange has gone on for too long: at most %d messages, each caused by the one before, and %d in all", limits.Depth, limits.ThreadMessages)
	}
	agent, err := w.recipient(ctx, run, ref, to, limits.Inbox)
	if err != nil {
		return out, err
	}
	rule := policy.Message(&team, member, agent.member, m.Kind, m.Type)
	if err := w.checkRate(ctx, ref, rule); err != nil {
		return out, err
	}
	target, exists, err := w.conversationFor(ctx, agent.uid, t)
	if err != nil {
		return out, err
	}
	if m.Wait && exists {
		if err := w.checkCycle(ctx, t.uid, []string{target}); err != nil {
			return out, err
		}
	}
	if !exists {
		if target, err = w.openConversation(ctx, run, agent.uid, "general", nil); err != nil {
			return out, err
		}
	} else if err := w.QueryRow(ctx, `SELECT NOT resting FROM conversations WHERE uid = $1`, target).Scan(&out.Busy); err != nil {
		return out, err
	}
	out.Agent = agent.address
	if out.Number, err = w.deliver(ctx, run, letter{id: m.ID, to: agent.uid, from: &ref.UID, kind: m.Kind, typ: m.Type, body: body{m.Text, m.Data},
		thread: thread, depth: depth, source: &t.uid, conversation: target, keep: keep, rule: &rule.Index}); err != nil {
		return out, err
	}
	if m.Wait {
		_, err = w.Exec(ctx, `UPDATE conversations SET waiting_for = $2 WHERE uid = $1`, t.uid, []string{m.ID})
	}
	return out, err
}

// cause finds the thread and depth for what a conversation sends next. What
// it sends is taken to be caused by the last message it read. Answers to its
// own questions do not count, or a long task would run into the limit.
func (w *write) cause(ctx context.Context, conversation, id string) (thread string, depth int, err error) {
	err = w.QueryRow(ctx, `SELECT thread, depth + 1 FROM inbox WHERE conversation = $1 AND state = 'consumed' AND kind IN ('tell', 'ask')
		ORDER BY number DESC LIMIT 1`, conversation).Scan(&thread, &depth)
	if errors.Is(err, pgx.ErrNoRows) {
		return id, 1, nil
	}
	return thread, depth, err
}

type recipient struct{ uid, address, member string }

// recipient chooses one agent: idle first, then the shortest inbox.
func (w *write) recipient(ctx context.Context, run Run, ref AgentRef, to target, limit int) (recipient, error) {
	rows, err := w.Query(ctx, `SELECT a.uid, a.member, a.idx, a.state,
			(SELECT count(*) FROM inbox i WHERE i.to_agent = a.uid AND i.state = 'accepted') AS waiting
		FROM agents a WHERE a.run_uid = $1 AND a.member = ANY($2) AND ($3 < 0 OR a.idx = $3) AND a.uid <> $4
		ORDER BY a.state = 'Paused', `+busy+`, waiting, a.member, a.idx`, run.UID, to.members, to.idx, ref.UID)
	if err != nil {
		return recipient{}, err
	}
	defer rows.Close()
	var best recipient
	failed := true
	for rows.Next() {
		var uid, member, state string
		var idx, waiting int
		if err := rows.Scan(&uid, &member, &idx, &state, &waiting); err != nil {
			return best, err
		}
		if state == "Failed" || state == "Stopped" {
			continue
		}
		failed = false
		if best.uid == "" && waiting < limit {
			best = recipient{uid, address(run.Name, member, idx), member}
		}
	}
	switch {
	case rows.Err() != nil:
		return best, rows.Err()
	case failed:
		return best, refuse("RecipientFailed", "%s has failed and cannot take messages", to.name)
	case best.uid == "":
		return best, refuse("InboxFull", "%s has %d unread messages already", to.name, limit)
	}
	return best, nil
}

// checkRate holds an agent to how often a rule lets it send. What was refused
// does not count.
func (w *write) checkRate(ctx context.Context, ref AgentRef, d policy.Decision) error {
	if d.Rate == "" {
		return nil
	}
	n, per, err := spec.ParseRate(d.Rate)
	if err != nil {
		return err
	}
	// The oldest of the last n says when there is room again.
	var wait float64
	err = w.QueryRow(ctx, `SELECT extract(epoch FROM created_at + $3::interval - now()) FROM inbox
		WHERE from_agent = $1 AND rule = $2 AND created_at > now() - $3::interval ORDER BY created_at DESC OFFSET $4 LIMIT 1`, ref.UID, d.Index, per, n-1).Scan(&wait)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	such := "messages"
	if n == 1 {
		such = "message"
	}
	unit := map[time.Duration]string{time.Second: "a second", time.Minute: "a minute", time.Hour: "an hour"}[per]
	again := fmt.Sprintf("%d seconds", max(1, int(math.Ceil(wait))))
	if wait > 120 {
		again = fmt.Sprintf("%d minutes", int(math.Ceil(wait/60)))
	}
	return refuse("RateLimited", "you may send at most %d such %s %s. Try again in %s, for example after set_timer", n, such, unit, again)
}

// conversationFor finds where an agent gets a message: with its newest open
// task that is the sender's, its parent or a subtask of it, and otherwise in
// its general conversation, which may not exist yet.
func (w *write) conversationFor(ctx context.Context, agent string, from talk) (uid string, exists bool, err error) {
	err = w.QueryRow(ctx, `SELECT v.uid FROM conversations v LEFT JOIN tasks t ON t.uid = v.task_uid
		WHERE v.agent_uid = $1 AND v.open AND (v.kind = 'general' OR v.kind = 'task' AND NOT (t.phase = 'InReview' OR t.phase = 'Blocked' AND t.reason = 'BudgetExceeded')
			AND (t.uid = $2 OR t.uid = $3 OR t.parent_uid = $2))
		ORDER BY v.kind = 'general', v.created_at DESC LIMIT 1`, agent, null(from.task.UID), null(from.task.parentUID)).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return uid, err == nil, err
}

// general returns an agent's general conversation, and opens one if there is none.
func (w *write) general(ctx context.Context, run Run, agent string) (string, error) {
	uid, exists, err := w.conversationFor(ctx, agent, talk{})
	if err == nil && !exists {
		uid, err = w.openConversation(ctx, run, agent, "general", nil)
	}
	return uid, err
}

// letter is a message to store.
type letter struct {
	id, to       string
	from         *string // nil for Specter
	kind, typ    string
	body         body
	thread       string
	depth        int
	replyTo      *string
	source       *string // the sender's conversation
	conversation string
	keep         time.Duration // 0 for as long as the run
	reason       string
	rule         *int    // the allow entry that permits it
	resendOf     *string // the dead letter that it repeats
	byOperator   bool
}

// deliver puts a message in a conversation, which also takes up its task again
// if that was blocked. A limit is fixed, so a message does not help there.
func (w *write) deliver(ctx context.Context, run Run, l letter) (number int64, err error) {
	var deadline *time.Time
	if l.keep > 0 {
		at := time.Now().Add(l.keep)
		deadline = &at
	}
	err = w.QueryRow(ctx, `INSERT INTO inbox (id, run_uid, number, to_agent, from_agent, kind, type, body, thread, depth, reply_to,
			from_conversation, conversation, deadline, state, reason, rule, resend_of, by_operator, created_at)
		VALUES ($1, $2, (SELECT coalesce(max(number), 0) + 1 FROM inbox WHERE run_uid = $2), $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, 'accepted', $14, $15, $16, $17, now())
		RETURNING number`, l.id, run.UID, l.to, l.from, l.kind, l.typ, l.body, l.thread, l.depth, l.replyTo,
		l.source, l.conversation, deadline, l.reason, l.rule, l.resendOf, l.byOperator).Scan(&number)
	if err != nil {
		return 0, err
	}
	if _, err := w.Exec(ctx, `UPDATE tasks t SET phase = 'Running', reason = '', note = '' FROM conversations v
		WHERE v.uid = $1 AND v.kind = 'task' AND t.uid = v.task_uid AND t.phase = 'Blocked' AND t.reason <> ALL($2)`,
		l.conversation, []string{agentFailed, "BudgetExceeded"}); err != nil {
		return 0, err
	}
	return number, w.wake(ctx, l.to)
}

// notify tells a conversation something on Specter's behalf.
func (w *write) notify(ctx context.Context, run Run, conversation, text string) error {
	_, err := w.notice(ctx, run, conversation, text)
	return err
}

// notice is notify that returns the ID of what it sent, or "".
func (w *write) notice(ctx context.Context, run Run, conversation, text string) (string, error) {
	var agent string
	err := w.QueryRow(ctx, `SELECT agent_uid FROM conversations WHERE uid = $1 AND open`, conversation).Scan(&agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil // nobody is left to tell
	}
	if err != nil {
		return "", err
	}
	id := uuid.NewString()
	_, err = w.deliver(ctx, run, letter{id: id, to: agent, kind: "notice", typ: spec.TextType, body: body{Text: text}, thread: id, depth: 1, conversation: conversation})
	return id, err
}

// checkCycle refuses a wait that could never end, because the conversation
// that would answer is itself waiting, directly or through others, for this one.
func (w *write) checkCycle(ctx context.Context, conversation string, targets []string) error {
	var cycle bool
	err := w.QueryRow(ctx, `WITH RECURSIVE reached(uid) AS (
			SELECT unnest($2::uuid[])
			UNION SELECT i.conversation FROM reached r JOIN conversations v ON v.uid = r.uid
				JOIN inbox i ON i.id = ANY(v.waiting_for) AND NOT i.answered)
		SELECT EXISTS (SELECT FROM reached WHERE uid = $1)`, conversation, targets).Scan(&cycle)
	if err == nil && cycle {
		return refuse("WaitCycle", "the recipient is waiting for you, directly or through others, so neither would go on. Do not wait for this answer")
	}
	return err
}

// ask is a question that was accepted.
type ask struct {
	id, thread, conversation string
	depth                    int
	number                   int64
	from, to                 string
	source                   string
	answered                 bool
	reason, state            string
	again                    bool // sent once more by a user
}

func (w *write) asks(ctx context.Context, where string, args ...any) ([]ask, error) {
	rows, err := w.Query(ctx, `SELECT i.id, i.thread, i.conversation, i.depth, i.number, i.from_agent, i.to_agent, i.from_conversation, i.answered, i.reason, i.state, i.resend_of IS NOT NULL
		FROM inbox i JOIN agents a ON a.uid = i.to_agent WHERE i.kind = 'ask' AND `+where+` ORDER BY i.number`, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (a ask, err error) {
		err = row.Scan(&a.id, &a.thread, &a.conversation, &a.depth, &a.number, &a.from, &a.to, &a.source, &a.answered, &a.reason, &a.state, &a.again)
		return a, err
	})
}

// answer ends an ask with a reply, or with the reason why there is none.
func (w *write) answer(ctx context.Context, run Run, a ask, from *string, typ string, b body, reason string) error {
	if _, err := w.Exec(ctx, `UPDATE inbox SET answered = true, state = CASE state WHEN 'accepted' THEN 'consumed' ELSE state END WHERE id = $1`, a.id); err != nil {
		return err
	}
	_, err := w.deliver(ctx, run, letter{id: uuid.NewString(), to: a.from, from: from, kind: "reply", typ: typ, body: b, thread: a.thread, depth: a.depth + 1,
		replyTo: &a.id, conversation: a.source, reason: reason})
	return err
}

// giveUp puts an ask on the dead-letter list, and tells the asker.
func (w *write) giveUp(ctx context.Context, run Run, a ask, code string) error {
	if err := w.answer(ctx, run, a, nil, spec.TextType, body{}, code); err != nil {
		return err
	}
	return w.bury(ctx, run, a.id, "ask", code)
}

func (w *write) bury(ctx context.Context, run Run, id, kind, code string) error {
	var from, asker *string
	var again bool
	if err := w.QueryRow(ctx, `UPDATE inbox SET state = 'dead', reason = $2, dead_at = now() WHERE id = $1
		RETURNING from_agent, CASE kind WHEN 'ask' THEN from_conversation END, resend_of IS NOT NULL`, id, code).Scan(&from, &asker, &again); err != nil {
		return err
	}
	if from != nil && !again { // which a user sent
		w.messageFailed(run, *from, value(asker), code)
	}
	e := runEntry(run, "message.deadLettered", "failed")
	e.Target = audit.Target{Kind: "Message", ID: id}
	e.Details = map[string]any{"kind": kind}
	e.Reason = &audit.Reason{Code: code}
	return w.audit(ctx, e)
}

// Reply answers an ask, once, or declines to.
func (c *Control) Reply(ctx context.Context, ref AgentRef, conversation string, number int64, m Outgoing, decline bool, record Record) error {
	var refused *Error
	err := c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if err := w.cleanOutgoing(ctx, run, &m); err != nil {
			return err
		}
		err := w.reply(ctx, run, ref, number, m, decline)
		if errors.As(err, &refused) {
			return w.recordRefusal(ctx, run, ref, t, m.ID, map[string]any{"kind": "reply"}, err, record)
		}
		if err != nil || record == nil {
			return err
		}
		if r := record(Accepted{Number: number}, nil); r != nil {
			return w.addTurns(ctx, ref, t.uid, *r)
		}
		return nil
	})
	if err == nil && refused != nil {
		return refused
	}
	return err
}

func (w *write) reply(ctx context.Context, run Run, ref AgentRef, number int64, m Outgoing, decline bool) error {
	found, err := w.asks(ctx, `i.run_uid = $1 AND i.number = $2 AND i.to_agent = $3`, run.UID, number, ref.UID)
	switch {
	case err != nil:
		return err
	case len(found) == 0:
		return refuse("InvalidMessage", "m%d is not a question to you", number)
	case found[0].answered && found[0].reason != "":
		return blameless{refuse("InvalidMessage", "m%d needs no answer any more: %s", number, found[0].reason)}
	case found[0].answered:
		return refuse("InvalidMessage", "m%d has been answered already", number)
	}
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return err
	}
	team := p.team()
	if err := checkBody(&team, m); err != nil {
		return err
	}
	reason := ""
	if decline {
		reason = "Refused"
		if !found[0].again {
			w.messageFailed(run, found[0].from, found[0].source, reason)
		}
	}
	return w.answer(ctx, run, found[0], &ref.UID, m.Type, body{m.Text, m.Data}, reason)
}

// Answers returns what came of a conversation's own asks, once all of them
// have ended. Until then the conversation waits, and the caller tries again
// after the next change.
func (c *Control) Answers(ctx context.Context, ref AgentRef, conversation string, numbers []int64, record func([]Answer) model.Message) (done bool, err error) {
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		numbers := slices.Compact(slices.Sorted(slices.Values(numbers)))
		asked, err := w.asks(ctx, `i.run_uid = $1 AND i.number = ANY($2) AND i.from_conversation = $3`, run.UID, numbers, conversation)
		if err != nil {
			return err
		}
		if len(asked) == 0 || len(asked) != len(numbers) {
			return refuse("InvalidMessage", "name only questions that you asked in this conversation, such as m12")
		}
		var ids, open, targets []string
		number := map[string]int64{}
		for _, a := range asked {
			ids = append(ids, a.id)
			number[a.id] = a.number
			if !a.answered {
				open, targets = append(open, a.id), append(targets, a.conversation)
			}
		}
		if len(open) > 0 {
			if err := w.checkCycle(ctx, conversation, targets); err != nil {
				return err
			}
			_, err := w.Exec(ctx, `UPDATE conversations SET waiting_for = $2 WHERE uid = $1 AND waiting_for <> $2`, conversation, ids)
			return err
		}
		rows, err := w.Query(ctx, `UPDATE inbox i SET state = 'consumed' WHERE i.reply_to = ANY($1) RETURNING i.id, i.reply_to, i.body, i.reason,
			coalesce((SELECT o.name || '/' || a.member || '-' || a.idx FROM agents a JOIN objects o ON o.uid = a.run_uid WHERE a.uid = i.from_agent), '')`, ids)
		if err != nil {
			return err
		}
		all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (Answer, error) {
			var a Answer
			var to string
			var b body
			err := row.Scan(&a.ID, &to, &b, &a.Error, &a.From)
			a.Number, a.Text, a.Data = number[to], b.Text, b.Data
			return a, err
		})
		if err != nil {
			return err
		}
		slices.SortFunc(all, func(a, b Answer) int { return int(a.Number - b.Number) })
		if _, err := w.Exec(ctx, `UPDATE conversations SET waiting_for = '{}' WHERE uid = $1`, conversation); err != nil {
			return err
		}
		done = true
		return w.addTurns(ctx, ref, conversation, record(all))
	})
	return done && err == nil, err
}

// SetTimer has a conversation told something later.
func (c *Control) SetTimer(ctx context.Context, ref AgentRef, conversation string, after time.Duration, note string, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, _ talk) error {
		if err := w.clean(ctx, run.Project, &note); err != nil {
			return err
		}
		if after < time.Second || after > maxTimer {
			return refuse("InvalidRequest", "a timer is between 1 second and 24 hours")
		}
		var n int
		if err := w.QueryRow(ctx, `SELECT count(*) FROM timers WHERE conversation_uid = $1`, conversation).Scan(&n); err != nil {
			return err
		}
		if n >= maxTimers {
			return refuse("InvalidRequest", "you have %d timers already", n)
		}
		if _, err := w.Exec(ctx, `INSERT INTO timers (uid, conversation_uid, fire_at, note) VALUES ($1, $2, $3, $4)`,
			uuid.NewString(), conversation, time.Now().Add(after), strings.ReplaceAll(note, "\x00", "")); err != nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record...)
	})
}

// settleMessages gives up on messages that are too old or whose recipient has
// failed, and fires timers.
func (w *write) settleMessages(ctx context.Context, run Run, now time.Time) error {
	asks, err := w.asks(ctx, `i.run_uid = $1 AND NOT i.answered AND (i.deadline <= $2 OR a.state = 'Failed')`, run.UID, now)
	if err != nil {
		return err
	}
	var failed bool
	for _, a := range asks {
		if err := w.QueryRow(ctx, `SELECT state = 'Failed' FROM agents WHERE uid = $1`, a.to).Scan(&failed); err != nil {
			return err
		}
		code := "Timeout"
		if failed {
			code = "RecipientFailed"
		}
		if err := w.giveUp(ctx, run, a, code); err != nil {
			return err
		}
	}
	rows, err := w.Query(ctx, `SELECT i.id, CASE a.state WHEN 'Failed' THEN 'RecipientFailed' ELSE 'Undeliverable' END FROM inbox i JOIN agents a ON a.uid = i.to_agent
		WHERE i.run_uid = $1 AND i.kind = 'tell' AND i.state = 'accepted' AND (i.deadline <= $2 OR a.state = 'Failed') ORDER BY i.number`, run.UID, now)
	if err != nil {
		return err
	}
	type tell struct{ ID, Code string }
	tells, err := pgx.CollectRows(rows, pgx.RowToStructByPos[tell])
	if err != nil {
		return err
	}
	for _, t := range tells {
		if err := w.bury(ctx, run, t.ID, "tell", t.Code); err != nil {
			return err
		}
	}
	rows, err = w.Query(ctx, `DELETE FROM timers t USING conversations v WHERE v.uid = t.conversation_uid AND v.run_uid = $1 AND t.fire_at <= $2
		RETURNING t.conversation_uid, t.note`, run.UID, now)
	if err != nil {
		return err
	}
	type timer struct{ Conversation, Note string }
	timers, err := pgx.CollectRows(rows, pgx.RowToStructByPos[timer])
	if err != nil {
		return err
	}
	for _, t := range timers {
		if err := w.notify(ctx, run, t.Conversation, "Your timer: "+t.Note); err != nil {
			return err
		}
	}
	return nil
}

// abandon fails the asks that a conversation has read and not answered.
func (w *write) abandon(ctx context.Context, run Run, conversation string) error {
	owed, err := w.asks(ctx, `i.conversation = $1 AND i.state = 'consumed' AND NOT i.answered`, conversation)
	if err != nil {
		return err
	}
	for _, a := range owed {
		if err := w.giveUp(ctx, run, a, "RecipientFailed"); err != nil {
			return err
		}
	}
	return nil
}

// closeConversation ends a conversation. What others sent it and it has not
// read goes to its agent's general conversation. Its own asks and timers are
// dropped.
func (w *write) closeConversation(ctx context.Context, run Run, uid string) error {
	var agent string
	err := w.QueryRow(ctx, `UPDATE conversations SET open = false, resting = true, waiting_for = '{}' WHERE uid = $1 AND open RETURNING agent_uid`, uid).Scan(&agent)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := w.abandon(ctx, run, uid); err != nil {
		return err
	}
	for _, sql := range []string{
		`UPDATE inbox SET answered = true, reason = 'the asker has moved on', state = CASE state WHEN 'accepted' THEN 'withdrawn' ELSE state END
			WHERE from_conversation = $1 AND kind = 'ask' AND NOT answered`,
		`UPDATE inbox SET state = 'withdrawn' WHERE conversation = $1 AND state = 'accepted' AND kind IN ('reply', 'notice') AND NOT by_operator`,
		`DELETE FROM timers WHERE conversation_uid = $1`,
	} {
		if _, err := w.Exec(ctx, sql, uid); err != nil {
			return err
		}
	}
	return w.passOn(ctx, run, agent, uid)
}

// passOn moves what others sent a conversation, and it has not read, to its
// agent's general conversation.
func (w *write) passOn(ctx context.Context, run Run, agent, uid string) error {
	var unread bool
	if err := w.QueryRow(ctx, `SELECT EXISTS (SELECT FROM inbox WHERE conversation = $1 AND state = 'accepted' AND (kind IN ('tell', 'ask') OR by_operator))`, uid).Scan(&unread); err != nil {
		return err
	}
	if unread {
		general, err := w.general(ctx, run, agent)
		if err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE inbox SET conversation = $2 WHERE conversation = $1 AND state = 'accepted' AND (kind IN ('tell', 'ask') OR by_operator)`, uid, general); err != nil {
			return err
		}
	}
	return w.wake(ctx, agent)
}
