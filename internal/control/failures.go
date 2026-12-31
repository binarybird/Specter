package control

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/spec"
)

// failure is a message that failed for its sender.
type failure struct {
	run, agent   string
	conversation string // that waits for the answer, if the message was a question
	code         string
}

// classOf gives the class that a team's onFailure uses for an error, or "" for
// one that it cannot act on.
func classOf(code string) string {
	switch code {
	case "Denied":
		return "denied"
	case "InvalidMessage", "UnknownRecipient":
		return "invalid"
	case "RateLimited", "InboxFull", "LoopLimit", "WaitCycle", "BudgetExceeded":
		return "limited"
	case "Undeliverable", "RecipientFailed":
		return "undeliverable"
	case "Timeout":
		return "timeout"
	case "Refused":
		return "refused"
	}
	return ""
}

// messageFailed notes a failure. What the team wants done about it is decided
// by settleFailures.
func (w *write) messageFailed(run Run, agent, conversation, code string) {
	w.failures = append(w.failures, failure{run.UID, agent, conversation, code})
}

// settleFailures applies the teams' onFailure at the end of a transaction. Only
// then is it known whether a message failed because its sender's work is over,
// which is no failure.
func (w *write) settleFailures(ctx context.Context) error {
	actor := w.actor
	w.actor = systemActor
	defer func() { w.actor = actor }()
	for _, f := range w.failures {
		run, err := w.lockRun(ctx, f.run)
		if err != nil {
			return err
		}
		if ended(run.Phase) {
			continue
		}
		p, err := loadSnapshot(ctx, w, run.Snapshot)
		if err != nil {
			return err
		}
		team := p.team()
		class := classOf(f.code)
		policy := team.Communication.OnFailure.ByClass()[class]
		if policy.After() == 0 {
			continue
		}
		if f.conversation != "" {
			var open bool
			if err := w.QueryRow(ctx, `SELECT open FROM conversations WHERE uid = $1`, f.conversation).Scan(&open); err != nil {
				return err
			}
			if !open {
				continue
			}
		}
		if err := w.applyPolicy(ctx, run, &team, f, class, policy); err != nil {
			return err
		}
	}
	return nil
}

// tellAgain is how long a supervisor hears nothing more about the same agent
// and class, so that one agent cannot spend another's budget.
const tellAgain = time.Hour

func (w *write) applyPolicy(ctx context.Context, run Run, team *spec.Team, f failure, class string, policy spec.FailurePolicy) error {
	var state string
	if err := w.QueryRow(ctx, `SELECT state FROM agents WHERE uid = $1`, f.agent).Scan(&state); err != nil {
		return err
	}
	if state == "Failed" || state == "Stopped" {
		return nil
	}
	if _, err := w.Exec(ctx, `DELETE FROM message_failures WHERE agent_uid = $1 AND created_at <= now() - $2::interval`, f.agent, tellAgain); err != nil {
		return err
	}
	var failures int
	if err := w.QueryRow(ctx, `WITH added AS (INSERT INTO message_failures (agent_uid, class, created_at) VALUES ($1, $2, now()))
		SELECT count(*) + 1 FROM message_failures WHERE agent_uid = $1 AND class = $2`, f.agent, class).Scan(&failures); err != nil {
		return err
	}
	if failures < policy.After() {
		return nil
	}
	var recent bool
	if err := w.QueryRow(ctx, `SELECT EXISTS (SELECT FROM escalations WHERE agent_uid = $1 AND class = $2 AND created_at > now() - $3::interval)`,
		f.agent, class, tellAgain).Scan(&recent); err != nil || recent {
		return err
	}
	name, err := w.nameOf(ctx, run, f.agent)
	if err != nil {
		return err
	}
	text := name + " had " + trouble(class, failures) + ". The reason: " + f.code + "."
	if failures > 1 {
		text = name + " had " + trouble(class, failures) + " within an hour. The last reason: " + f.code + "."
	}
	return w.escalate(ctx, run, team, Escalation{Agent: name, Class: class, Code: f.code, Failures: failures}, f.agent, "", policy.Action, text)
}

// trouble says what happened to messages, for one that reads about them.
func trouble(class string, n int) string {
	one, many := "a message refused", "%d messages refused"
	switch class {
	case "undeliverable":
		one, many = "a message that was not delivered", "%d messages that were not delivered"
	case "timeout":
		one, many = "a question that nobody answered in time", "%d questions that nobody answered in time"
	case "refused":
		one, many = "a question that was declined", "%d questions that were declined"
	}
	if n == 1 {
		return one
	}
	return fmt.Sprintf(many, n)
}

// Escalation is trouble that an agent's supervisor was told about.
type Escalation struct {
	Agent    string    `json:"agent"`
	Told     string    `json:"told,omitempty"` // empty if there was nobody
	Class    string    `json:"class"`          // of the failed messages, or AgentClass
	Code     string    `json:"code"`           // of the last failure
	Failures int       `json:"failures"`
	Paused   bool      `json:"paused,omitempty"`
	At       time.Time `json:"at"`
}

// AgentClass is the class of an escalation about an agent that broke.
const AgentClass = "agent"

const shownEscalations = 20

func getEscalations(ctx context.Context, q queryer, run string) ([]Escalation, error) {
	rows, err := q.Query(ctx, `SELECT o.name || '/' || a.member || '-' || a.idx, coalesce(o.name || '/' || s.member || '-' || s.idx, ''), e.class, e.code, e.failures, e.paused, e.created_at
		FROM (SELECT * FROM escalations WHERE run_uid = $1 ORDER BY id DESC LIMIT $2) e JOIN objects o ON o.uid = e.run_uid
		JOIN agents a ON a.uid = e.agent_uid LEFT JOIN agents s ON s.uid = e.told ORDER BY e.id`, run, shownEscalations)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Escalation])
}

// escalate records trouble with an agent, and tells the agent that supervises
// it. With none, the run's status and the audit log show it.
func (w *write) escalate(ctx context.Context, run Run, team *spec.Team, e Escalation, agent, power, action, text string) error {
	supervisor, err := w.supervisorOf(ctx, run, team, agent, power)
	if err != nil {
		return err
	}
	if supervisor != "" {
		if e.Told, err = w.nameOf(ctx, run, supervisor); err != nil {
			return err
		}
		if err := w.tellSupervisor(ctx, run, supervisor, agent, text); err != nil {
			return err
		}
	}
	if _, err := w.Exec(ctx, `INSERT INTO escalations (run_uid, agent_uid, told, class, code, failures, paused, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, now())`,
		run.UID, agent, null(supervisor), e.Class, e.Code, e.Failures, e.Paused); err != nil {
		return err
	}
	entry := run.entry("failure.escalated", "succeeded")
	entry.Target = audit.Target{Kind: "Agent", ID: agent, Name: e.Agent}
	entry.Details = map[string]any{"class": e.Class, "failures": e.Failures, "action": action, "told": e.Told}
	entry.Reason = &audit.Reason{Code: e.Code}
	return w.audit(ctx, entry)
}

// supervisorOf finds an agent of the first member in the hierarchy that holds a
// power over another agent, or any power if none is given, and can work. One that
// is paused is only taken if there is no other. It returns "" if there is none.
func (w *write) supervisorOf(ctx context.Context, run Run, team *spec.Team, agent, power string) (string, error) {
	var member string
	if err := w.QueryRow(ctx, `SELECT member FROM agents WHERE uid = $1`, agent).Scan(&member); err != nil {
		return "", err
	}
	// Of several agents, the one that gave this agent its work comes first.
	var uid string
	err := w.QueryRow(ctx, `SELECT a.uid FROM agents a WHERE a.run_uid = $1 AND a.member = ANY($2) AND a.state NOT IN ('Failed', 'Stopped')
		ORDER BY a.state = 'Paused', array_position($2, a.member), NOT EXISTS (SELECT FROM tasks t JOIN conversations v ON v.uid = t.creator
			WHERE t.agent_uid = $3 AND v.agent_uid = a.uid AND v.open AND`+unfinished+`), a.idx LIMIT 1`, run.UID, team.Supervisors(member, power), agent).Scan(&uid)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return uid, err
}

// tellSupervisor tells it where it gave the agent its work, and otherwise in
// its general conversation.
func (w *write) tellSupervisor(ctx context.Context, run Run, supervisor, agent, text string) error {
	var conversation string
	err := w.QueryRow(ctx, `SELECT v.uid FROM tasks t JOIN conversations v ON v.uid = t.creator WHERE t.agent_uid = $1 AND v.agent_uid = $2 AND v.open AND`+unfinished+`
		ORDER BY t.position DESC LIMIT 1`, agent, supervisor).Scan(&conversation)
	if errors.Is(err, pgx.ErrNoRows) {
		var exists bool
		if conversation, exists, err = w.conversationFor(ctx, supervisor, talk{}); err == nil && !exists {
			conversation, err = w.openConversation(ctx, run, supervisor, "general", nil)
		}
	}
	if err != nil {
		return err
	}
	return w.notify(ctx, run, conversation, text)
}

func (w *write) nameOf(ctx context.Context, run Run, agent string) (string, error) {
	var member string
	var idx int
	err := w.QueryRow(ctx, `SELECT member, idx FROM agents WHERE uid = $1`, agent).Scan(&member, &idx)
	return address(run.Name, member, idx), err
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
