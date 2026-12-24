package host

import (
	"context"
	"encoding/json"
	"strings"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

type builtinTool struct {
	model.Tool
	AuditActions []string // what a successful call records
	Success      string   // what the model is told
	// Run makes the change, and stores the record of the call with it.
	Run func(ctx context.Context, c Control, ref control.AgentRef, task string, args json.RawMessage, record model.Message) error
	// EndsTask means that nothing follows a successful call.
	EndsTask bool
}

var builtinTools = []builtinTool{
	{
		Tool: model.Tool{Name: "task_complete", Description: "Finish your task and hand in the result. This ends your work.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["text"],"properties":{` +
				`"text":{"type":"string","description":"The result, or a summary of it"},` +
				`"data":{"description":"Structured result, if the task asks for one"}}}`)},
		AuditActions: []string{"task.finished", "run.finished"},
		Success:      "The task is complete.",
		EndsTask:     true,
		Run: func(ctx context.Context, c Control, ref control.AgentRef, task string, args json.RawMessage, record model.Message) error {
			var r control.Result
			if err := json.Unmarshal(args, &r); err != nil {
				return err
			}
			return c.FinishTask(ctx, ref, task, r, record)
		},
	},
	{
		Tool: model.Tool{Name: "task_block", Description: "Say that you cannot go on without help, and why. Use it only if nothing else is left to try.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["reason"],"properties":{` +
				`"reason":{"type":"string","minLength":1,"description":"What is missing"}}}`)},
		AuditActions: []string{"task.blocked"},
		Success:      "The task is blocked.",
		EndsTask:     true,
		Run: func(ctx context.Context, c Control, ref control.AgentRef, task string, args json.RawMessage, record model.Message) error {
			var a struct{ Reason string }
			if err := json.Unmarshal(args, &a); err != nil {
				return err
			}
			return c.BlockTask(ctx, ref, task, a.Reason, record)
		},
	},
}

func toolList() []model.Tool {
	var ts []model.Tool
	for _, t := range builtinTools {
		ts = append(ts, t.Tool)
	}
	return ts
}

func toolNames() string {
	var names []string
	for _, t := range builtinTools {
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
	if err == nil {
		err = s.Validate(v)
	}
	if err != nil {
		return "the arguments do not match the tool's schema: " + err.Error()
	}
	return ""
}
