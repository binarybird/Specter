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
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

type Task struct {
	UID          string          `json:"uid"`
	Name         string          `json:"name"`
	Member       string          `json:"member"`
	Agent        string          `json:"agent,omitempty"`  // its address, once it has one
	Parent       string          `json:"parent,omitempty"` // the name of the task it belongs to
	Phase        string          `json:"phase"`            // Pending, Queued, Running, InReview, Blocked, Succeeded, Failed or Cancelled
	Reason       string          `json:"reason,omitempty"`
	Note         string          `json:"note,omitempty"`  // what is missing, when the reason is AgentBlocked or ToolUnavailable
	Limit        *Limit          `json:"limit,omitempty"` // set when the reason is BudgetExceeded
	Input        Input           `json:"input"`
	DependsOn    []string        `json:"dependsOn,omitempty"`
	ResultSchema json.RawMessage `json:"resultSchema,omitempty"`
	Result       *Result         `json:"result,omitempty"` // under review or rejected, until the task has succeeded
	Review       *spec.Review    `json:"review,omitempty"`
	Round        int             `json:"round,omitempty"` // reviews asked for so far
	Budget       spec.Budget     `json:"budget,omitzero"`
	Deadline     time.Time       `json:"deadline"`

	runUID, agentUID, parentUID, creator string
	runAnyway                            bool // even if a dependency failed
}

// Why is the reason for a task's phase in one line. It may be the agent's words.
func (t Task) Why() string {
	if t.Note != "" {
		return strings.Join(strings.Fields(t.Note), " ")
	}
	return t.Reason
}

type Input struct {
	Text    string          `json:"text,omitempty"`
	Data    json.RawMessage `json:"data,omitempty"`
	Results []Outcome       `json:"results,omitempty"` // of the tasks it depends on, once they have ended
}

// Outcome is how a task ended.
type Outcome struct {
	Name   string  `json:"name"`
	Phase  string  `json:"phase"`
	Reason string  `json:"reason,omitempty"`
	Result *Result `json:"result,omitempty"`
}

type Result struct {
	Text string          `json:"text,omitempty"`
	Data json.RawMessage `json:"data,omitempty"`
}

// Assignment is what a host needs to run an agent, all of it pinned.
type Assignment struct {
	AgentUID string
	Address  string
	Member   string
	Epoch    int64
	Role     spec.Role
	RuleSets []spec.RuleSet // in the order the model sees them
	Endpoint spec.ModelEndpoint
	Team     spec.Team
	TeamName string
	Run      Run
	Roles    map[string]string // the description of each member
	Contacts []Contact         // whom it may message, without their agents
	Askable  bool              // somebody may ask it

	Workspaces map[string]spec.Workspace // as they were when the run started
	Servers    map[string]Server         // that the role may use
}

// AgentRef identifies one start of an agent. Writes from an older start are refused.
type AgentRef struct {
	UID   string
	Epoch int64
}

const hostName = "local"

// newTask is a task to store. An agent is chosen later.
type newTask struct {
	uid, name, member string
	agent             string // empty for any agent of the member
	parent            string // empty for a top-level task
	creator           string // the conversation to tell about its outcome, if any
	input             Input
	schema            json.RawMessage
	dependsOn         []string // UIDs
	runAnyway         bool
	review            *spec.Review
	budget            spec.Budget
	deadline          time.Time
}

func null(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func (w *write) createTask(ctx context.Context, run Run, t newTask) error {
	phase := "Queued"
	if len(t.dependsOn) > 0 {
		phase = "Pending"
	} else {
		t.dependsOn = []string{}
	}
	// Even planned input may hold a value, put together from parameters.
	if err := errors.Join(w.clean(ctx, run.Project, &t.input.Text), w.cleanJSON(ctx, run.Project, &t.input.Data, &t.schema)); err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `INSERT INTO tasks (uid, run_uid, name, position, member, parent_uid, phase, input, result_schema,
			depends_on, run_anyway, review, budget, deadline, agent_uid, creator, created_at)
		VALUES ($1, $2, $3, (SELECT count(*) FROM tasks WHERE run_uid = $2), $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, now())`,
		t.uid, run.UID, t.name, t.member, null(t.parent), phase, t.input, t.schema,
		t.dependsOn, t.runAnyway, t.review, t.budget, t.deadline, null(t.agent), null(t.creator)); err != nil {
		return err
	}
	w.changed = true
	e := run.taskEntry("task.created", "succeeded", t.uid, t.name)
	e.Details = map[string]any{"assignee": t.member}
	return w.audit(ctx, e)
}

// place gives a queued task to an agent.
func (w *write) place(ctx context.Context, run Run, task, agent string) error {
	if _, err := w.Exec(ctx, `UPDATE tasks SET phase = 'Running', agent_uid = $2 WHERE uid = $1`, task, agent); err != nil {
		return err
	}
	_, err := w.openConversation(ctx, run, agent, "task", &task)
	return err
}

func (r Run) taskEntry(action, outcome, task, name string) audit.Entry {
	e := r.entry(action, outcome)
	e.Target, e.Context.Task = audit.Target{Kind: "Task", ID: task, Name: name}, task
	return e
}

const selectTask = `SELECT t.uid, t.run_uid, coalesce(t.agent_uid::text, ''), coalesce(t.parent_uid::text, ''), coalesce(t.creator::text, ''),
	t.name, t.member, coalesce(o.name || '/' || a.member || '-' || a.idx, ''), coalesce(p.name, ''), t.phase, t.reason,
	CASE WHEN t.phase = 'Failed' OR t.reason IN ('AgentBlocked', 'ToolUnavailable') THEN t.note ELSE '' END,
	CASE WHEN t.reason = 'BudgetExceeded' THEN t.limit_reached END, t.input,
	ARRAY(SELECT d.name FROM tasks d WHERE d.uid = ANY(t.depends_on) ORDER BY d.position),
	t.result_schema, t.result, t.review, t.round, t.budget, t.deadline, t.run_anyway
	FROM tasks t LEFT JOIN agents a ON a.uid = t.agent_uid LEFT JOIN objects o ON o.uid = a.run_uid
	LEFT JOIN tasks p ON p.uid = t.parent_uid WHERE `

func getTasks(ctx context.Context, q queryer, where string, args ...any) ([]Task, error) {
	rows, err := q.Query(ctx, selectTask+where, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (t Task, err error) {
		err = row.Scan(&t.UID, &t.runUID, &t.agentUID, &t.parentUID, &t.creator, &t.Name, &t.Member, &t.Agent, &t.Parent, &t.Phase, &t.Reason,
			&t.Note, &t.Limit, &t.Input, &t.DependsOn, &t.ResultSchema, &t.Result, &t.Review, &t.Round, &t.Budget, &t.Deadline, &t.runAnyway)
		return t, err
	})
}

func getTask(ctx context.Context, q queryer, where string, args ...any) (Task, error) {
	all, err := getTasks(ctx, q, where, args...)
	if err == nil && len(all) == 0 {
		err = refuse("NotFound", "there is no such task")
	}
	if err != nil {
		return Task{}, err
	}
	return all[0], nil
}

// busy is true for an agent with a conversation that is thinking, acting or
// waiting. One at rest in a general conversation is idle.
const busy = `EXISTS (SELECT FROM conversations v LEFT JOIN tasks t ON t.uid = v.task_uid WHERE v.agent_uid = a.uid AND v.open
	AND CASE v.kind WHEN 'general' THEN NOT v.resting WHEN 'task' THEN t.phase = 'Running' ELSE true END)`

// wakes is true for a conversation that something other than a subtask will wake.
const wakes = ` (EXISTS (SELECT FROM timers WHERE conversation_uid = v.uid)
	OR EXISTS (SELECT FROM inbox WHERE from_conversation = v.uid AND kind = 'ask' AND NOT answered)
	OR EXISTS (SELECT FROM inbox WHERE conversation = v.uid AND state = 'accepted')) `

// waiting is true for an agent that is busy only with tasks that rest until
// their subtasks go on.
const waiting = busy + ` AND NOT EXISTS (SELECT FROM conversations v LEFT JOIN tasks t ON t.uid = v.task_uid WHERE v.agent_uid = a.uid AND v.open
	AND CASE v.kind WHEN 'general' THEN NOT v.resting WHEN 'task' THEN t.phase = 'Running' AND (NOT v.resting OR` + wakes + `) ELSE true END)`

func getAgents(ctx context.Context, q queryer, where, uid string) ([]AgentStatus, error) {
	rows, err := q.Query(ctx, `SELECT a.uid, o.name, a.member, a.idx, CASE WHEN a.state = 'Active' AND NOT `+busy+` THEN 'Idle' ELSE a.state END, a.reason, a.epoch, a.restarts,
			CASE WHEN a.state = 'Active' OR a.state IN ('Paused', 'Failed') AND a.reason NOT IN ('RunPaused', 'PausedByOperator') THEN a.message ELSE '' END,
			CASE WHEN a.reason = 'BudgetExceeded' THEN a.limit_reached END, a.state = 'Active' AND `+waiting+`
		FROM agents a JOIN objects o ON o.uid = a.run_uid WHERE `+where, uid)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (AgentStatus, error) {
		var a AgentStatus
		var run, member string
		var idx int
		err := row.Scan(&a.UID, &run, &member, &idx, &a.State, &a.Reason, &a.Epoch, &a.Restarts, &a.Message, &a.Limit, &a.Waiting)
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

func assignment(ctx context.Context, q queryer, agent string) (Assignment, error) {
	var a Assignment
	var idx int
	var runUID string
	err := q.QueryRow(ctx, `SELECT uid, run_uid, member, idx, epoch FROM agents WHERE uid = $1`, agent).Scan(&a.AgentUID, &runUID, &a.Member, &idx, &a.Epoch)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, refuse("NotFound", "there is no such agent")
	}
	if err != nil {
		return a, err
	}
	if a.Run, err = getRun(ctx, q, runUID, ""); err != nil {
		return a, err
	}
	a.Address = address(a.Run.Name, a.Member, idx)
	p, err := loadSnapshot(ctx, q, a.Run.Snapshot)
	if err != nil {
		return a, err
	}
	a.Team, a.TeamName = p.team(), p.teamName()
	if a.Role, err = p.role(a.Member); err != nil {
		return a, err
	}
	a.Contacts = contactList(&a.Team, a.Member, idx, nil, p.describe, "").Contacts
	a.Workspaces = map[string]spec.Workspace{}
	for _, u := range a.Team.Workspaces {
		if a.Workspaces[u.WorkspaceRef], err = pin[spec.Workspace](p, "Workspace", u.WorkspaceRef); err != nil {
			return a, err
		}
	}
	a.Roles = map[string]string{}
	for _, m := range a.Team.Members {
		a.Roles[m.Name] = p.describe(m.Name)
		for _, k := range policy.Permitted(&a.Team, m.Name, []string{a.Member}) {
			a.Askable = a.Askable || k.Kind == "ask" && (m.Name != a.Member || m.Count.Initial > 1)
		}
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
	a.Servers = map[string]Server{}
	for _, u := range a.Role.Tools {
		if a.Servers[u.ServerRef], err = p.server(u.ServerRef); err != nil {
			return a, err
		}
	}
	a.Endpoint, err = pin[spec.ModelEndpoint](p, "ModelEndpoint", a.Role.Model.EndpointRef)
	return a, err
}

// StartAgent begins a new epoch, which cuts off any earlier start of the agent.
func (c *Control) StartAgent(ctx context.Context, agent string) (Assignment, error) {
	var a Assignment
	w := &write{actor: systemActor, operation: uuid.NewString()}
	err := c.transact(ctx, w, func() error {
		var runUID string
		if err := w.QueryRow(ctx, `SELECT run_uid FROM agents WHERE uid = $1`, agent).Scan(&runUID); errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such agent")
		} else if err != nil {
			return err
		}
		run, err := w.lockRun(ctx, runUID)
		if err != nil {
			return err
		}
		tag, err := w.Exec(ctx, `UPDATE agents a SET epoch = epoch + 1, state = 'Active', reason = '', message = '',
			restarts = restarts + CASE WHEN a.state = 'Active' THEN 1 ELSE 0 END
			FROM runs r WHERE a.uid = $1 AND r.uid = a.run_uid AND`+runnable, agent)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return refuse("NotRunnable", "the agent has nothing to run")
		}
		if a, err = assignment(ctx, w, agent); err != nil {
			return err
		}
		e := run.entry("agent.started", "succeeded")
		e.Target = audit.Target{Kind: "Agent", ID: agent, Name: a.Address}
		e.Details = map[string]any{"epoch": a.Epoch}
		return w.audit(ctx, e)
	})
	return a, wrap(err)
}

// Halt explains why an agent paused or failed.
type Halt struct {
	Message string // for people; it holds no secrets
	Limit   *Limit // that it reached
}

// asAgent makes a change on behalf of one start of an agent.
func (c *Control) asAgent(ctx context.Context, ref AgentRef, fn func(*write, Run) error) error {
	var stale error
	w := &write{operation: uuid.NewString()}
	err := c.transact(ctx, w, func() error {
		var runUID, member string
		var idx int
		if err := w.QueryRow(ctx, `SELECT run_uid, member, idx FROM agents WHERE uid = $1`, ref.UID).Scan(&runUID, &member, &idx); errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such agent")
		} else if err != nil {
			return err
		}
		run, err := w.lockRun(ctx, runUID)
		if err != nil {
			return err
		}
		w.project = run.Project
		var epoch int64
		if err := w.QueryRow(ctx, `SELECT epoch FROM agents WHERE uid = $1`, ref.UID).Scan(&epoch); err != nil {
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
func (c *Control) SetAgentState(ctx context.Context, ref AgentRef, state, reason string, why ...Halt) error {
	return c.asAgent(ctx, ref, func(w *write, run Run) error {
		if ended(run.Phase) {
			return nil
		}
		w.changed = true
		var h Halt
		if len(why) > 0 {
			h = why[0]
		}
		limit := h.Limit
		if err := w.clean(ctx, run.Project, &h.Message); err != nil {
			return err
		}
		asked := state
		if state == "Paused" && !run.Interactive && reason != auditUnavailable {
			if limit != nil && limit.Level == "run" {
				if run.Paused {
					return nil // perhaps to raise the budget; it is checked again when the run goes on
				}
				if raised(run.Budget, *limit) {
					_, err := w.Exec(ctx, `UPDATE agents SET state = 'Pending', reason = '' WHERE uid = $1 AND state = 'Active'`, ref.UID)
					return err
				}
				return w.failRun(ctx, run, "BudgetExceeded", limit.String())
			}
			state = "Failed" // nobody would let it go on
		}
		var restarts int
		err := w.QueryRow(ctx, `UPDATE agents SET state = $2, reason = $3, limit_reached = $4, message = $5, paused_at = now() WHERE uid = $1 AND state NOT IN ('Stopped', 'Failed')
			AND NOT (state = 'Paused' AND $6 = 'Paused') RETURNING restarts`, ref.UID, state, reason, limit, h.Message, asked).Scan(&restarts)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // it stopped for another reason first
		}
		if err != nil || reason == auditUnavailable { // which cannot be recorded, by its nature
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
		if err := w.audit(ctx, e); err != nil || limit != nil { // which is the run's, not the agent's
			return err
		}
		p, err := loadSnapshot(ctx, w, run.Snapshot)
		if err != nil {
			return err
		}
		team := p.team()
		return w.agentBroke(ctx, run, &team, ref.UID, w.actor.Name, reason, state == "Paused")
	})
}

// SetAgentMessage tells people what an agent that is running waits for.
func (c *Control) SetAgentMessage(ctx context.Context, ref AgentRef, message string) error {
	return c.asAgent(ctx, ref, func(w *write, run Run) error {
		if err := w.clean(ctx, run.Project, &message); err != nil {
			return err
		}
		_, err := w.Exec(ctx, `UPDATE agents SET message = $2 WHERE uid = $1 AND state = 'Active'`, ref.UID, message)
		return err
	})
}

// handedIn refuses changes to a task that is under review.
func (t talk) handedIn() error {
	if t.kind == "task" && t.task.Phase == "InReview" {
		return refuse("InvalidRequest", "your result is under review. Wait for the decision")
	}
	return nil
}

// FinishTask records a result, which ends the task unless it needs a review. The record of the call joins the
// conversation in the same transaction.
func (c *Control) FinishTask(ctx context.Context, ref AgentRef, conversation string, r Result, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if t.kind != "task" {
			return refuse("InvalidRequest", "this conversation has no task to finish")
		}
		if err := t.handedIn(); err != nil {
			return err
		}
		subtasks, err := getTasks(ctx, w, `t.parent_uid = $1 AND`+unfinished+`ORDER BY t.position`, t.task.UID)
		if err != nil {
			return err
		}
		if len(subtasks) > 0 {
			var names []string
			for _, s := range subtasks {
				names = append(names, s.Name)
			}
			return refuse("SubtasksOpen", "these subtasks have not ended: %s. You will be told when they do. Stop until then, or cancel them", strings.Join(names, ", "))
		}
		if err := errors.Join(w.clean(ctx, run.Project, &r.Text), w.cleanJSON(ctx, run.Project, &r.Data)); err != nil {
			return err
		}
		if t.task.ResultSchema != nil {
			if err := checkResult(t.task.ResultSchema, r.Data); err != nil {
				return refuse("InvalidResult", "data does not match the task's schema: %v", err)
			}
		}
		if err := w.addTurns(ctx, ref, conversation, record...); err != nil {
			return err
		}
		if t.task.Review != nil {
			return w.handIn(ctx, run, conversation, t.task, r)
		}
		return w.endTask(ctx, run, t.task, "Succeeded", "", &r)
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

func outcomeOf(phase string) string {
	if phase == "Succeeded" {
		return "succeeded"
	}
	return "failed" // the phase tells a failure from a cancellation
}

// endTask ends a task and its conversations, unless it has ended already. If
// it did not succeed, its unfinished subtasks end in the same way. The run
// ends with its root task. The caller holds the run's lock.
func (w *write) endTask(ctx context.Context, run Run, t Task, phase, reason string, r *Result) error {
	t.Note = "" // of an earlier trouble
	return w.endNoted(ctx, run, t, phase, reason, r)
}

// endNoted ends a task whose Note says more about the reason.
func (w *write) endNoted(ctx context.Context, run Run, t Task, phase, reason string, r *Result) error {
	tag, err := w.Exec(ctx, `UPDATE tasks t SET phase = $2, reason = $3, result = $4, note = $5 WHERE uid = $1 AND`+unfinished, t.UID, phase, reason, r, t.Note)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	w.changed = true
	if err := w.releaseClaims(ctx, t.UID); err != nil {
		return err
	}
	subtasks, err := getTasks(ctx, w, `t.parent_uid = $1 AND`+unfinished+`ORDER BY t.position`, t.UID)
	if err != nil {
		return err
	}
	for _, s := range subtasks {
		s.creator = "" // which ends here too
		if err := w.endTask(ctx, run, s, phase, reason, nil); err != nil {
			return err
		}
	}
	rows, err := w.Query(ctx, `SELECT uid FROM conversations WHERE task_uid = $1 AND open`, t.UID)
	if err != nil {
		return err
	}
	open, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	before := len(w.failures)
	for _, uid := range open {
		if err := w.closeConversation(ctx, run, uid); err != nil {
			return err
		}
	}
	if phase != "Succeeded" {
		w.failures = w.failures[:before] // who asked about it has done nothing wrong
	}
	e := run.taskEntry("task.finished", outcomeOf(phase), t.UID, t.Name)
	e.Details = map[string]any{"phase": phase}
	if reason != "" {
		e.Reason = &audit.Reason{Code: reason}
	}
	if err := w.audit(ctx, e); err != nil {
		return err
	}
	if err := w.tellCreator(ctx, run, t, phase, reason, r, nil); err != nil {
		return err
	}
	if t.Name == spec.RootTask && t.parentUID == "" {
		return w.endRun(ctx, run, phase, reason, r)
	}
	return nil
}

// endRun ends a run whose tasks have ended, and stops its agents.
func (w *write) endRun(ctx context.Context, run Run, phase, reason string, r *Result) error {
	tag, err := w.Exec(ctx, `UPDATE runs SET phase = $2, reason = $3, result = $4, ended_at = now() WHERE uid = $1 AND ended_at IS NULL`, run.UID, phase, reason, r)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	w.changed = true
	if _, err := w.Exec(ctx, `UPDATE agents SET state = 'Stopped', reason = '' WHERE run_uid = $1`, run.UID); err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `UPDATE conversations SET open = false WHERE run_uid = $1 AND open`, run.UID); err != nil {
		return err
	}
	w.actor = systemActor
	e := run.entry("run.finished", outcomeOf(phase))
	e.Details = map[string]any{"phase": phase}
	if reason != "" {
		e.Reason = &audit.Reason{Code: reason}
	}
	return w.audit(ctx, e)
}

const (
	agentBlocked = "AgentBlocked"
	noProgress   = "NoProgress"
)

// Reasons that a model's calls give for a conversation that cannot go on.
const (
	ModelRefused = "ModelRefused"
	ReplyTooLong = "ReplyTooLong"
	ContextFull  = "ContextFull"

	ToolUnavailable = "ToolUnavailable" // a tool server that the task needs has not started
)

// StopTask is BlockTask for these reasons. Shown are the IDs of new messages
// that the failed call contained.
func (c *Control) StopTask(ctx context.Context, ref AgentRef, conversation, reason string, shown []string, note ...string) error {
	// A message that has just come may help to be brief. In the other cases it may
	// be what the failed call was about.
	return c.stopWork(ctx, ref, conversation, reason, strings.Join(note, " "), nil, shown, reason == ReplyTooLong)
}

// BlockTask records that a conversation's work cannot go on, and the limit it
// reached if that is why. Any other reason than NoProgress is the agent's own
// text, which must never be taken for one of Specter's reasons.
func (c *Control) BlockTask(ctx context.Context, ref AgentRef, conversation, reason string, over *Limit, record ...model.Message) error {
	note := ""
	switch {
	case over != nil:
		reason = "BudgetExceeded"
	case reason != noProgress:
		reason, note = agentBlocked, strings.ReplaceAll(reason, "\x00", "")
	}
	return c.stopWork(ctx, ref, conversation, reason, note, over, nil, over == nil, record...)
}

// stopWork blocks a task, or ends what else the conversation is for. If news is
// set, a message that nobody has read is a reason to go on instead.
func (c *Control) stopWork(ctx context.Context, ref AgentRef, conversation, reason, note string, over *Limit, shown []string, news bool, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if err := t.handedIn(); err != nil {
			return err
		}
		note := note
		if err := w.clean(ctx, run.Project, &note); err != nil {
			return err
		}
		if err := w.addTurns(ctx, ref, conversation, record...); err != nil {
			return err
		}
		if t.kind == "review" {
			if err := w.closeConversation(ctx, run, conversation); err != nil {
				return err
			}
			return w.stallReview(ctx, run, t.task)
		}
		if t.kind == "task" && news {
			var unread bool
			if err := w.QueryRow(ctx, `SELECT EXISTS (SELECT FROM inbox WHERE conversation = $1 AND state = 'accepted')`, conversation).Scan(&unread); err != nil {
				return err
			}
			if unread {
				return w.wake(ctx, ref.UID)
			}
		}
		if t.kind == "task" && t.task.Phase == "Blocked" && t.task.Reason == reason && t.task.Note == note {
			return w.rest(ctx, conversation) // it is known already
		}
		if err := w.rest(ctx, conversation); err != nil {
			return err
		}
		if t.kind == "general" {
			if !run.Interactive && reason != noProgress {
				return w.dropTalk(ctx, run, conversation, shown)
			}
			return w.abandon(ctx, run, conversation)
		}
		t.task.Note = note
		if err := w.block(ctx, run, t.task, reason, over); err != nil || over == nil {
			return err
		}
		if !run.Interactive {
			return nil // the task has ended, and its conversation with it
		}
		// A limit is fixed, so nobody will answer here any more.
		if err := w.abandon(ctx, run, conversation); err != nil {
			return err
		}
		return w.passOn(ctx, run, ref.UID, conversation)
	})
}

// block records that a task cannot go on. It waits for help, or ends if none
// can come. Its Note is stored with the reason AgentBlocked.
func (w *write) block(ctx context.Context, run Run, t Task, reason string, over *Limit) error {
	w.changed = true
	if lost, err := w.hopeless(ctx, run, t, over); err != nil {
		return err
	} else if lost {
		return w.fail(ctx, run, t, reason, over)
	}
	if _, err := w.Exec(ctx, `UPDATE tasks SET phase = 'Blocked', reason = $2, limit_reached = $3, note = $4, blocks = blocks + 1 WHERE uid = $1`, t.UID, reason, over, t.Note); err != nil {
		return err
	}
	e := run.taskEntry("task.blocked", "succeeded", t.UID, t.Name) // what the agent wrote stays out
	if over != nil {
		e.Details = map[string]any{"limit": over}
	}
	if err := w.audit(ctx, e); err != nil {
		return err
	}
	if !run.Interactive {
		if err := w.freeCreator(ctx, run, t); err != nil {
			return err
		}
	}
	return w.tellCreator(ctx, run, t, "Blocked", reason, nil, over)
}

// DenyTool records a tool call that was refused before it ran, and its result.
// Rule is which of the role's rules refused it, from 1, or 0.
func (c *Control) DenyTool(ctx context.Context, ref AgentRef, conversation string, call model.ToolCall, code string, rule int, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if err := w.addTurns(ctx, ref, conversation, record...); err != nil {
			return err
		}
		s, err := w.scrub(ctx, run.Project)
		if err != nil {
			return err
		}
		call.Args, _ = scrubDocument(s, call.Args) // before it is cut
		e := run.entry("tool.denied", "denied")
		e.Target = audit.Target{Kind: "ToolCall", ID: conversation + "/" + call.ID, Name: call.Name}
		e.Context.Task, e.Context.ToolCall = t.task.UID, call.ID
		e.Reason = &audit.Reason{Code: code}
		sum := sha256.Sum256([]byte(call.Args))
		const kept = 4 << 10
		e.Details = map[string]any{"argumentsSize": len(call.Args), "argumentsHash": "sha256:" + hex.EncodeToString(sum[:])}
		if rule > 0 {
			e.Details["rule"] = rule
		}
		if !slices.Contains([]string{"send", "ask", "reply"}, call.Name) { // the log holds no message bodies
			e.Details["arguments"] = call.Args[:min(len(call.Args), kept)]
		}
		return w.audit(ctx, e)
	})
}
