package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/model"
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
	if state == "Failed" || state == "Stopped" || state == "Paused" { // which has been dealt with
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
	name, err := w.nameOf(ctx, run, f.agent)
	if err != nil {
		return err
	}
	what := trouble(class, failures) + ". The reason: " + f.code + "."
	if failures > 1 {
		what = trouble(class, failures) + " within an hour. The last reason: " + f.code + "."
	}
	e := Escalation{Agent: name, Class: class, Code: f.code, Failures: failures}
	if policy.Action == "pause" {
		return w.pauseForPolicy(ctx, run, team, e, f.agent, what)
	}
	var recent bool
	if err := w.QueryRow(ctx, `SELECT EXISTS (SELECT FROM escalations WHERE agent_uid = $1 AND class = $2 AND created_at > now() - $3::interval)`,
		f.agent, class, tellAgain).Scan(&recent); err != nil || recent {
		return err
	}
	return w.escalate(ctx, run, team, e, f.agent, "", reported, name+" had "+what)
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

// What a policy or a fault did to an agent.
const (
	failed   = "failed"
	halted   = "paused"
	reported = "told"
)

// escalate records trouble with an agent, and tells the agent that supervises
// it. With none, the run's status and the audit log show it.
func (w *write) escalate(ctx context.Context, run Run, team *spec.Team, e Escalation, agent, power, action, text string) error {
	actor := w.actor
	w.actor = systemActor
	defer func() { w.actor = actor }()
	supervisor, err := w.supervisorOf(ctx, run, team, agent, power)
	if err != nil {
		return err
	}
	notice := ""
	if supervisor != "" {
		if e.Told, err = w.nameOf(ctx, run, supervisor); err != nil {
			return err
		}
		// When an agent fails, so does its task, and who created that is told anyway.
		hears := false
		if action == failed {
			if hears, err = w.hearsOfTask(ctx, run, supervisor, agent); err != nil {
				return err
			}
		}
		if !hears {
			if notice, err = w.tellSupervisor(ctx, run, supervisor, agent, text); err != nil {
				return err
			}
		}
	}
	if _, err := w.Exec(ctx, `INSERT INTO escalations (run_uid, agent_uid, told, class, code, failures, paused, notice, created_at) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now())`,
		run.UID, agent, null(supervisor), e.Class, e.Code, e.Failures, e.Paused, null(notice)); err != nil {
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

// givenIn finds the conversation in which a supervisor gave an agent work that
// is not finished, or "". It leaves out those that read nothing now.
func (w *write) givenIn(ctx context.Context, supervisor, agent string) (conversation string, err error) {
	err = w.QueryRow(ctx, `SELECT v.uid FROM tasks t JOIN conversations v ON v.uid = t.creator JOIN tasks c ON c.uid = v.task_uid
		WHERE t.agent_uid = $1 AND v.agent_uid = $2 AND v.open AND NOT (c.phase = 'InReview' OR c.phase = 'Blocked' AND c.reason = 'BudgetExceeded') AND`+unfinished+`
		ORDER BY t.position DESC LIMIT 1`, agent, supervisor).Scan(&conversation)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return conversation, err
}

// hearsOfTask reports whether a supervisor will be told that a task fails or is
// blocked now that its agent has failed. A result under review is not affected.
func (w *write) hearsOfTask(ctx context.Context, run Run, supervisor, agent string) (hears bool, err error) {
	err = w.QueryRow(ctx, `SELECT EXISTS (SELECT FROM tasks t JOIN conversations v ON v.uid = t.creator
		WHERE t.agent_uid = $1 AND v.agent_uid = $2 AND v.open AND (t.phase = 'Running' OR t.phase = 'Blocked' AND NOT $3))`, agent, supervisor, run.Interactive).Scan(&hears)
	return hears, err
}

// tellSupervisor uses the conversation that gave the agent its work, or else the
// supervisor's general one. It returns the notice's ID.
func (w *write) tellSupervisor(ctx context.Context, run Run, supervisor, agent, text string) (string, error) {
	conversation, err := w.givenIn(ctx, supervisor, agent)
	if err == nil && conversation == "" {
		conversation, err = w.general(ctx, run, supervisor)
	}
	if err != nil {
		return "", err
	}
	return w.notice(ctx, run, conversation, text)
}

// reachWaiting brings the notice about a paused agent to a supervisor whose
// conversation waits for an answer, and so would not read it in time. Its
// general conversation gets it. If that is the one that waits for the paused
// agent, the wait ends.
func (w *write) reachWaiting(ctx context.Context, run Run, _ time.Time) error {
	rows, err := w.Query(ctx, `SELECT e.notice, v.uid, v.kind, v.agent_uid, e.agent_uid FROM escalations e JOIN inbox i ON i.id = e.notice
		JOIN conversations v ON v.uid = i.conversation JOIN agents a ON a.uid = e.agent_uid
		WHERE e.run_uid = $1 AND i.state = 'accepted' AND a.state = 'Paused' AND a.reason = $2
			AND EXISTS (SELECT FROM inbox q WHERE q.id = ANY(v.waiting_for) AND NOT q.answered) ORDER BY e.id`, run.UID, failurePolicy)
	if err != nil {
		return err
	}
	type unheard struct{ Notice, Conversation, Kind, Supervisor, Agent string }
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[unheard])
	if err != nil {
		return err
	}
	for _, u := range all {
		if u.Kind != "general" {
			if err := w.move(ctx, run, u.Supervisor, []string{u.Notice}); err != nil {
				return err
			}
			continue
		}
		asks, err := w.asks(ctx, `NOT i.answered AND i.from_conversation = $1 AND i.to_agent = $2`, u.Conversation, u.Agent)
		if err != nil {
			return err
		}
		if err := w.giveUpBlameless(ctx, run, asks); err != nil {
			return err
		}
	}
	return nil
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

// failurePolicy is the reason of a pause that a team's onFailure asked for. An
// agent with the power resume can end it. In a run that is not interactive, the
// agent fails if none does within pauseKept.
const failurePolicy = "FailurePolicy"

const pauseKept = 10 * time.Minute

// pauseForPolicy pauses an agent whose messages keep failing, and tells who may
// let it go on. The count of its failures starts again.
func (w *write) pauseForPolicy(ctx context.Context, run Run, team *spec.Team, e Escalation, agent, what string) error {
	if _, err := w.Exec(ctx, `DELETE FROM message_failures WHERE agent_uid = $1 AND class = $2`, agent, e.Class); err != nil {
		return err
	}
	holder, err := w.supervisorOf(ctx, run, team, agent, "resume")
	if err != nil {
		return err
	}
	if holder == "" && !run.Interactive {
		return w.failForPolicy(ctx, run, team, e, agent, what)
	}
	if _, err := w.Exec(ctx, `UPDATE agents SET state = 'Paused', reason = $2, message = $3, limit_reached = NULL, paused_at = now() WHERE uid = $1`,
		agent, failurePolicy, "It had "+what); err != nil {
		return err
	}
	w.changed = true
	entry := run.agentEntry("agent.paused", AgentStatus{UID: agent, Address: e.Agent})
	entry.Reason = &audit.Reason{Code: failurePolicy}
	if err := w.audit(ctx, entry); err != nil {
		return err
	}
	text, power := e.Agent+" had "+what, "resume"
	switch {
	case holder == "":
		text, power = text+" It is paused until an operator lets it go on.", ""
	case run.Interactive:
		text += " It is paused. Let it go on with agent_resume."
	default:
		text += fmt.Sprintf(" It is paused. Let it go on with agent_resume, or its work fails in %d minutes.", int(pauseKept.Minutes()))
	}
	e.Paused = true
	return w.escalate(ctx, run, team, e, agent, power, halted, text)
}

// failForPolicy fails an agent that nobody would let go on. Its tasks follow.
func (w *write) failForPolicy(ctx context.Context, run Run, team *spec.Team, e Escalation, agent, what string) error {
	if err := w.failAgent(ctx, run, agent, e.Agent, "It had "+what); err != nil {
		return err
	}
	return w.escalate(ctx, run, team, e, agent, "", failed, e.Agent+" had "+what+" It has failed, because no agent may let it go on.")
}

func (w *write) failAgent(ctx context.Context, run Run, agent, name, message string) error {
	var restarts int
	if err := w.QueryRow(ctx, `UPDATE agents SET state = 'Failed', reason = $2, message = $3 WHERE uid = $1 RETURNING restarts`, agent, failurePolicy, message).Scan(&restarts); err != nil {
		return err
	}
	w.changed = true
	entry := run.entry("agent.failed", "failed")
	entry.Target = audit.Target{Kind: "Agent", ID: agent, Name: name}
	entry.Details = map[string]any{"restarts": restarts}
	entry.Reason = &audit.Reason{Code: failurePolicy}
	return w.audit(ctx, entry)
}

// agentBroke tells an agent's supervisor that it failed, or paused for a reason
// that only a person can do something about. What a provider said about it is
// only in the status.
func (w *write) agentBroke(ctx context.Context, run Run, team *spec.Team, agent, name, reason string, paused bool) error {
	action, text := failed, fmt.Sprintf("%s has failed: %s.", name, reason)
	if paused {
		action, text = halted, fmt.Sprintf("%s is paused: %s. Only an operator can let it go on.", name, reason)
	}
	return w.escalate(ctx, run, team, Escalation{Agent: name, Class: AgentClass, Code: reason, Failures: 1, Paused: paused}, agent, "", action, text)
}

// endPauses fails agents that have been paused by their team's policy for too
// long, or that no agent is left to resume.
func (w *write) endPauses(ctx context.Context, run Run, now time.Time) error {
	if run.Interactive || run.Paused {
		return nil
	}
	rows, err := w.Query(ctx, `SELECT uid, message, coalesce(paused_at <= $3, true) FROM agents WHERE run_uid = $1 AND state = 'Paused' AND reason = $2 ORDER BY member, idx`,
		run.UID, failurePolicy, now.Add(-pauseKept))
	if err != nil {
		return err
	}
	type pause struct {
		Agent, Message string
		Over           bool
	}
	pauses, err := pgx.CollectRows(rows, pgx.RowToStructByPos[pause])
	if err != nil || len(pauses) == 0 {
		return err
	}
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return err
	}
	team := p.team()
	for _, a := range pauses {
		holder := ""
		if !a.Over {
			if holder, err = w.supervisorOf(ctx, run, &team, a.Agent, "resume"); err != nil {
				return err
			}
		}
		if holder != "" {
			continue
		}
		name, err := w.nameOf(ctx, run, a.Agent)
		if err != nil {
			return err
		}
		if err := w.failAgent(ctx, run, a.Agent, name, a.Message); err != nil {
			return err
		}
		if err := w.agentBroke(ctx, run, &team, a.Agent, name, failurePolicy, false); err != nil {
			return err
		}
	}
	return nil
}

// ResumeAgentAs lets an agent go on that a policy has paused, on behalf of one
// that holds that power over it. What a person or a limit has paused stays so.
func (c *Control) ResumeAgentAs(ctx context.Context, ref AgentRef, conversation, agent string, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, _ talk) error {
		p, err := loadSnapshot(ctx, w, run.Snapshot)
		if err != nil {
			return err
		}
		team := p.team()
		a, err := findAgent(ctx, w, run, strings.TrimPrefix(agent, run.Name+"/"))
		if err != nil {
			return err
		}
		var by, member string
		if err := w.QueryRow(ctx, `SELECT b.member, a.member FROM agents b, agents a WHERE b.uid = $1 AND a.uid = $2`, ref.UID, a.UID).Scan(&by, &member); err != nil {
			return err
		}
		switch {
		case !team.HasPower(by, member, "resume"):
			return refuse("Denied", "you may not let %s go on", a.Address)
		case a.State != "Paused":
			return refuse("InvalidRequest", "%s is not paused", a.Address)
		case a.Reason != failurePolicy:
			return refuse("InvalidRequest", "%s is paused for another reason, which you cannot change: %s", a.Address, a.Reason)
		}
		if err := w.letGo(ctx, run, a); err != nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record...)
	})
}
