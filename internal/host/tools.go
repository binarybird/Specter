package host

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

type builtinTool struct {
	model.Tool
	server, tool, hash string   // of a tool server; the others have none
	AuditActions       []string // what a call may record
	Run                func(ctx context.Context, u *use) (outcome, error)
	// Offered says whether an agent has the tool in a kind of conversation.
	Offered func(a control.Assignment, kind string) bool
}

// use is one checked call of a tool.
type use struct {
	c     Control
	ref   control.AgentRef
	conv  control.Conversation
	call  model.ToolCall
	agent control.Assignment

	kept     *model.ToolResult // the result, if it was stored with the effect
	refused  bool              // the kept result says that nothing was sent
	consumed []string          // messages that the result contains
}

// args reads the call's arguments, which fit the tool's schema.
func (u *use) args(into any) error { return json.Unmarshal([]byte(u.call.Args), into) }

// result is the record of the call, stored together with its effect.
func (u *use) result(text string) model.Message { return u.keep(model.ToolResult{Text: text}) }

// outcome is what follows from a call.
type outcome struct {
	Ends     bool // the conversation is over
	Rest     bool // nothing to do until something is delivered
	HandedIn bool // the result is under review, so nothing may happen until there is a decision
	Pending  bool // no result yet; run the call again after the next change
}

func inTask(_ control.Assignment, kind string) bool { return kind == "task" }

var taskTools = []builtinTool{
	{
		Tool: model.Tool{Name: "task_complete", Description: "Finish your task and hand in the result. This ends your work.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["text"],"properties":{` +
				`"text":{"type":"string","description":"The result, or a summary of it"},` +
				`"data":{"description":"Structured result, if the task asks for one"}}}`)},
		AuditActions: []string{"task.finished", "run.finished", "review.requested"},
		Offered:      inTask,
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var r control.Result
			if err := u.args(&r); err != nil {
				return outcome{}, err
			}
			if u.conv.Task.Review != nil {
				return outcome{Rest: true, HandedIn: true}, u.c.FinishTask(ctx, u.ref, u.conv.UID, r, u.result("Your result is under review. You will be told if it is rejected."))
			}
			return outcome{Ends: true}, u.c.FinishTask(ctx, u.ref, u.conv.UID, r, u.result("The task is complete."))
		},
	},
	{
		Tool: model.Tool{Name: "task_block", Description: "Say that you cannot go on without help, and why. Use it only if nothing else is left to try.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["reason"],"properties":{` +
				`"reason":{"type":"string","minLength":1,"description":"What is missing"}}}`)},
		AuditActions: []string{"task.blocked", "task.finished", "run.finished"},
		Offered:      inTask,
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct{ Reason string }
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			return outcome{Rest: true}, u.c.BlockTask(ctx, u.ref, u.conv.UID, in.Reason, nil, u.result("The task is blocked."))
		},
	},
	{
		Tool: model.Tool{Name: "task_review", Description: "Approve or reject the result you are reviewing. This ends the review.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["decision"],"properties":{` +
				`"decision":{"enum":["approve","reject"]},` +
				`"reasons":{"type":"string","description":"What is wrong and what would be right; needed to reject"}}}`)},
		AuditActions: []string{"review.decided", "task.finished", "run.finished", "task.blocked"},
		Offered:      func(_ control.Assignment, kind string) bool { return kind == "review" },
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct{ Decision, Reasons string }
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			return outcome{Ends: true}, u.c.DecideReview(ctx, u.ref, u.conv.UID, in.Decision == "approve", in.Reasons, u.result("Your decision was recorded."))
		},
	},
}

var allTools = slices.Concat(taskTools, assignTools, messageTools, fileAccessTools, artifactTools, recordTools, workLogTools)

// toolsFor lists what an agent may call in a kind of conversation. It depends
// only on what the run is pinned to, so it never changes.
func toolsFor(a control.Assignment, kind string) []builtinTool {
	var ts []builtinTool
	for _, t := range allTools {
		if t.Offered(a, kind) {
			ts = append(ts, t)
		}
	}
	return ts
}

func toolList(all []builtinTool) []model.Tool {
	var ts []model.Tool
	for _, t := range all {
		ts = append(ts, t.Tool)
	}
	return ts
}

func toolNames(all []builtinTool) string {
	var names []string
	for _, t := range all {
		names = append(names, t.Name)
	}
	return strings.Join(names, ", ")
}

// checkArgs returns a message for the model if the arguments do not fit.
func checkArgs(t builtinTool, args string) string {
	var v any
	if err := json.Unmarshal([]byte(args), &v); err != nil {
		return "the arguments are not valid JSON: " + err.Error()
	}
	s, err := spec.ResolveSchema(t.Schema)
	if t.server != "" {
		if _, ok := v.(map[string]any); !ok {
			return "the arguments must be a JSON object"
		}
		if err != nil {
			return "" // the server uses a schema that is not known here, and checks its arguments itself
		}
	}
	if err == nil {
		err = s.Validate(v)
	}
	if err != nil {
		return "the arguments do not match the tool's schema: " + err.Error()
	}
	return ""
}
