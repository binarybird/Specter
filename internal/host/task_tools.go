package host

import (
	"context"
	"encoding/json"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// over lists the members that an agent has a power over, in the team's order.
func over(a control.Assignment, power string) (members []string) {
	for _, m := range a.Team.Members {
		if a.Team.HasPower(a.Member, m.Name, power) {
			members = append(members, m.Name)
		}
	}
	return members
}

func holds(power string) func(control.Assignment, string) bool {
	return func(a control.Assignment, kind string) bool { return kind == "task" && over(a, power) != nil }
}

var assignTools = []builtinTool{
	{
		Tool: model.Tool{Name: "task_create", Description: "Give a member or agent a subtask of your task. You are told when it ends, and may stop until then.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name","assignee","text"],"properties":{` +
				`"name":{"type":"string","description":"Unique in this run: lowercase letters, digits and hyphens"},` +
				`"assignee":{"type":"string"},"text":{"type":"string","minLength":1,"description":"All that the assignee needs to know; it sees nothing else of your work"},` +
				`"data":{"description":"Structured input, if useful"},` +
				`"dependsOn":{"type":"array","maxItems":100,"items":{"type":"string"},"description":"Your other subtasks that must succeed first; it gets their results"},` +
				`"onDependencyFailure":{"enum":["fail","run"]},` +
				`"review":{"type":"object","additionalProperties":false,"required":["by"],"properties":{"by":{"type":"string"},"maxRounds":{"type":"integer","minimum":1,"maximum":100}},"description":"The member that must approve the result"},` +
				`"resultSchema":{"type":"object","description":"JSON Schema for the data of the result"},` +
				`"deadline":{"type":"string","description":"Such as 30m; that of your task if left out"},` +
				`"budget":{"type":"object","additionalProperties":false,"properties":{"tokens":{"type":"integer","minimum":1},"turns":{"type":"integer","minimum":1}}}}}`)},
		AuditActions: []string{"task.created", "tool.denied"},
		Offered:      holds("assign"),
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct {
				Name, Assignee, Text string
				Data                 json.RawMessage
				DependsOn            []string
				OnDependencyFailure  string
				Review               *spec.Review
				ResultSchema         json.RawMessage
				Deadline             string
				Budget               spec.Budget
			}
			if err := u.args(&in); err != nil {
				return outcome{}, invalid("%v", err)
			}
			n := control.NewTask{Name: in.Name, Assignee: in.Assignee, Text: in.Text, Data: in.Data, DependsOn: in.DependsOn,
				OnDependencyFailure: in.OnDependencyFailure, Review: in.Review, ResultSchema: in.ResultSchema, Budget: in.Budget}
			if in.Deadline != "" {
				var err error
				if n.Deadline, err = duration("deadline", in.Deadline); err != nil {
					return outcome{}, err
				}
			}
			return outcome{}, u.c.CreateTask(ctx, u.ref, u.conv.UID, n, u.result("Task "+in.Name+" was created. You will be told when it ends."))
		},
	},
	{
		Tool: model.Tool{Name: "task_cancel", Description: "Cancel one of your subtasks, and those below it.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["name"],"properties":{"name":{"type":"string"}}}`)},
		AuditActions: []string{"task.finished", "tool.denied"},
		Offered:      holds("cancel"),
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct{ Name string }
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			return outcome{}, u.c.CancelTask(ctx, u.ref, u.conv.UID, in.Name, u.result("Task "+in.Name+" was cancelled."))
		},
	},
	{
		Tool: model.Tool{Name: "agent_resume", Description: "Let an agent go on that Specter has paused because its messages kept failing. If you can, first tell it what to do differently.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["agent"],"properties":{"agent":{"type":"string","description":"Such as writer-0"}}}`)},
		AuditActions: []string{"agent.resumed", "tool.denied"},
		Offered:      func(a control.Assignment, _ string) bool { return over(a, "resume") != nil },
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct{ Agent string }
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			return outcome{}, u.c.ResumeAgentAs(ctx, u.ref, u.conv.UID, in.Agent, u.result(in.Agent+" goes on."))
		},
	},
	{
		Tool: model.Tool{Name: "task_status", Description: "List your task and its subtasks, with their phases.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{}}`)},
		AuditActions: []string{},
		Offered: func(a control.Assignment, kind string) bool {
			return kind != "review" && (over(a, "assign") != nil || over(a, "cancel") != nil)
		},
		Run: func(ctx context.Context, u *use) (outcome, error) {
			all, err := u.c.TaskStatus(ctx, u.ref, u.conv.UID)
			if err != nil {
				return outcome{}, err
			}
			type line struct {
				Name     string `json:"name"`
				Assignee string `json:"assignee"`
				Parent   string `json:"parent,omitempty"`
				Phase    string `json:"phase"`
				Reason   string `json:"reason,omitempty"`
				Note     string `json:"note,omitempty"`
				Deadline string `json:"deadline"`
			}
			lines := []line{}
			for _, t := range all {
				l := line{t.Name, t.Member, t.Parent, t.Phase, t.Reason, t.Note, t.Deadline.UTC().Format("2006-01-02T15:04:05Z")}
				if t.Agent != "" {
					l.Assignee = t.Agent
				}
				lines = append(lines, l)
			}
			b, err := json.Marshal(lines)
			if err != nil {
				return outcome{}, err
			}
			return outcome{}, u.c.CommitResult(ctx, u.ref, u.conv.UID, u.result(string(b)))
		},
	},
}
