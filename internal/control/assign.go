package control

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"specter/internal/model"
	"specter/internal/spec"
)

// NewTask is a task as an agent asks for it.
type NewTask struct {
	Name, Assignee, Text string // Assignee is a member or an agent
	Data                 json.RawMessage
	DependsOn            []string // other subtasks of the same task
	OnDependencyFailure  string   // fail, the default, or run
	Review               *spec.Review
	ResultSchema         json.RawMessage
	Deadline             time.Duration // 0 for the parent's
	Budget               spec.Budget
}

// CreateTask adds a subtask to the caller's own task.
func (c *Control) CreateTask(ctx context.Context, ref AgentRef, conversation string, n NewTask, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if t.kind != "task" {
			return refuse("InvalidRequest", "tasks can be created only while working on a task")
		}
		if err := t.handedIn(); err != nil {
			return err
		}
		p, err := loadSnapshot(ctx, w, run.Snapshot)
		if err != nil {
			return err
		}
		team := p.team()
		to, ok := findTarget(&team, run.Name, n.Assignee)
		if !ok || len(to.members) != 1 {
			return refuse("NotFound", "this team has no member or agent named %q", n.Assignee)
		}
		member := to.members[0]
		if !team.HasPower(t.task.Member, member, "assign") {
			return refuse("Denied", "you may not give tasks to %s", member)
		}
		if n.Name == spec.RootTask {
			return refuse("InvalidRequest", "%s is the name of a run's own task. Choose another", n.Name)
		}
		if !spec.ValidName(n.Name) {
			return refuse("InvalidRequest", "a task's name has lowercase letters, digits and hyphens, 63 characters at most")
		}
		if n.Review != nil {
			if !team.HasPower(n.Review.By, member, "review") {
				return refuse("InvalidRequest", "%q may not review %s", n.Review.By, member)
			}
			if n.Review.MaxRounds == 0 {
				n.Review.MaxRounds = spec.DefaultMaxRounds
			}
			if n.Review.MaxRounds < 0 {
				return refuse("InvalidRequest", "maxRounds must be at least 1")
			}
		}
		if err := w.cleanJSON(ctx, run.Project, &n.ResultSchema); err != nil {
			return err
		}
		if n.ResultSchema != nil {
			if _, err := spec.ResolveSchema(n.ResultSchema); err != nil {
				return refuse("InvalidRequest", "resultSchema: %v", err)
			}
		}
		for _, v := range fields(n.Budget) {
			if v < 0 {
				return refuse("InvalidRequest", "a budget cannot be negative")
			}
		}
		siblings, err := getTasks(ctx, w, `t.run_uid = $1 AND (t.name = $2 OR t.parent_uid = $3)`, run.UID, n.Name, t.task.UID)
		if err != nil {
			return err
		}
		uids := map[string]string{}
		for _, s := range siblings {
			if s.Name == n.Name {
				return refuse("InvalidRequest", "there is a task named %s already", n.Name)
			}
			uids[s.Name] = s.UID
		}
		task := newTask{uid: uuid.NewString(), name: n.Name, member: member, parent: t.task.UID, creator: conversation, input: Input{Text: n.Text, Data: n.Data},
			schema: n.ResultSchema, runAnyway: n.OnDependencyFailure == "run", review: n.Review, budget: n.Budget, deadline: t.task.Deadline}
		for _, d := range n.DependsOn {
			// Any other dependency could be on something that waits for this task.
			if uids[d] == "" {
				return refuse("NotFound", "your task has no subtask named %q to depend on", d)
			}
			task.dependsOn = append(task.dependsOn, uids[d])
		}
		if n.Deadline != 0 {
			if task.deadline = time.Now().Add(n.Deadline); n.Deadline < time.Second || task.deadline.After(t.task.Deadline) {
				return refuse("InvalidRequest", "the deadline must come before that of your own task, which is in %s", time.Until(t.task.Deadline).Round(time.Second))
			}
		}
		if to.idx >= 0 {
			var state string
			if err := w.QueryRow(ctx, `SELECT uid, state FROM agents WHERE run_uid = $1 AND member = $2 AND idx = $3`, run.UID, member, to.idx).Scan(&task.agent, &state); err != nil {
				return err
			}
			if state == "Failed" {
				return refuse("InvalidRequest", "%s has failed. Name the member %s, or another agent", to.name, member)
			}
		}
		if err := w.checkShare(ctx, run, t.task, n.Budget); err != nil {
			return err
		}
		if err := w.createTask(ctx, run, task); err != nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record...)
	})
}

// checkShare checks that a subtask's budget can be taken from the tasks that
// contain it.
func (w *write) checkShare(ctx context.Context, run Run, parent Task, share spec.Budget) error {
	if share == (spec.Budget{}) {
		return nil
	}
	tree, err := budgetTree(ctx, w, run.UID)
	if err != nil {
		return err
	}
	before := map[string][4]int64{}
	for uid := parent.UID; uid != ""; uid = tree[uid].parent {
		before[uid] = tree[uid].total()
	}
	tree[parent.UID].children = append(tree[parent.UID].children, &node{open: true, limit: fields(share)})
	for uid := parent.UID; uid != ""; uid = tree[uid].parent {
		n := tree[uid]
		after := n.total()
		for i, l := range n.limit {
			if l > 0 && after[i] > l && after[i] > before[uid][i] {
				left := Limit{Level: "task", Field: fieldNames[i], Max: max(l-before[uid][i], 0)}
				return refuse("BudgetExceeded", "task %s has only %s left", n.name, left)
			}
		}
	}
	return nil
}

// CancelTask cancels a subtask of the caller's own task, and all below it.
func (c *Control) CancelTask(ctx context.Context, ref AgentRef, conversation, name string, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if t.kind != "task" {
			return refuse("InvalidRequest", "tasks can be cancelled only while working on the task they belong to")
		}
		s, err := getTask(ctx, w, `t.parent_uid = $1 AND t.name = $2`, t.task.UID, name)
		if Code(err) == "NotFound" {
			return refuse("NotFound", "your task has no subtask named %q", name)
		}
		if err != nil {
			return err
		}
		p, err := loadSnapshot(ctx, w, run.Snapshot)
		if err != nil {
			return err
		}
		if team := p.team(); !team.HasPower(t.task.Member, s.Member, "cancel") {
			return refuse("Denied", "you may not cancel tasks of %s", s.Member)
		}
		if ended(s.Phase) {
			return refuse("InvalidRequest", "%s has ended already: %s", name, s.Phase)
		}
		s.creator = "" // which is the caller, who knows
		if err := w.endTask(ctx, run, s, "Cancelled", "", nil); err != nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record...)
	})
}

// TaskStatus lists a conversation's own task and its subtasks. In a general
// conversation it lists all unfinished tasks of the agent, with theirs.
func (c *Control) TaskStatus(ctx context.Context, ref AgentRef, conversation string) (all []Task, err error) {
	err = c.inConversation(ctx, ref, conversation, func(w *write, _ Run, t talk) error {
		if t.kind == "general" {
			all, err = getTasks(ctx, w, `(t.agent_uid = $1 AND`+unfinished+`) OR p.agent_uid = $1 AND p.phase NOT IN ('Succeeded', 'Failed', 'Cancelled') ORDER BY t.position`, ref.UID)
		} else {
			all, err = getTasks(ctx, w, `t.uid = $1 OR t.parent_uid = $1 ORDER BY t.position`, t.task.UID)
		}
		return err
	})
	return all, err
}

// tellCreator tells the conversation that created a task what became of it.
func (w *write) tellCreator(ctx context.Context, run Run, t Task, phase, reason string, r *Result, over *Limit) error {
	if t.creator == "" {
		return nil
	}
	text := fmt.Sprintf("Task %s ", t.Name)
	switch phase {
	case "Succeeded":
		text += "has succeeded. Its result:\n" + ResultText(r)
	case "Blocked":
		switch {
		case over != nil:
			text += fmt.Sprintf("is blocked: it reached the %s's limit of %s, which is fixed. Cancel it, or do without it.", over.Level, over)
		case reason == reviewStalled:
			text += "is blocked: nobody decided about its result. A message to its agent lets it hand in the result again."
		case reason == reviewRejected:
			reasons, err := w.lastReasons(ctx, t)
			if err != nil {
				return err
			}
			text += fmt.Sprintf("is blocked: its result was rejected %d times. It goes on when its agent gets a message about it. The last reasons:\n%s", t.Round, reasons)
		case reason == agentFailed:
			text += "is blocked: its agent has failed, and only an operator can restart it. Cancel it, or wait."
		default:
			if reason == agentBlocked {
				reason = t.Note
			}
			text += "is blocked: " + reason + "\nIt goes on when its agent gets a message about it."
		}
	default:
		text += "has " + strings.ToLower(phase)
		if phase == "Cancelled" {
			text = fmt.Sprintf("Task %s was cancelled", t.Name)
		}
		switch {
		case phase == "Failed" && reason == reviewRejected:
			reasons, err := w.lastReasons(ctx, t)
			if err != nil {
				return err
			}
			text += fmt.Sprintf(": its result was rejected %d times. The last reasons:\n%s", t.Round, reasons)
		case phase == "Failed" && reason == "BudgetExceeded" && t.Limit != nil:
			text += fmt.Sprintf(": it reached the %s's limit of %s, which is fixed.", t.Limit.Level, t.Limit)
		case phase == "Failed" && (reason == agentBlocked || reason == ToolUnavailable) && t.Note != "":
			text += ": " + t.Note
		case phase == "Failed" && reason != "" && t.Note != "":
			text += ": " + reason + ". " + t.Note
		case reason != "":
			text += ": " + reason + "."
		default:
			text += "."
		}
	}
	return w.notify(ctx, run, t.creator, text)
}

func (w *write) lastReasons(ctx context.Context, t Task) (reasons string, err error) {
	err = w.QueryRow(ctx, `SELECT reasons FROM reviews WHERE task_uid = $1 AND decision = 'rejected' ORDER BY round DESC LIMIT 1`, t.UID).Scan(&reasons)
	return reasons, err
}

// ResultText is a result as an agent reads it.
func ResultText(r *Result) string { return body{r.Text, r.Data}.String() }

func (b body) String() string {
	if b.Data == nil {
		return b.Text
	}
	return strings.TrimSpace(b.Text + "\n\nData:\n" + string(b.Data))
}
