package host

import (
	"fmt"
	"strings"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// opening is the fixed start of every request an agent makes: identity and
// limits, then rule sets, then the role. It must not vary within a
// conversation, or providers cannot reuse cached input.
func opening(a control.Assignment, kind string, tools []builtinTool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "You are %s, an agent run by Specter. Your role: %s\n", a.Address, a.Role.Description)
	fmt.Fprintf(&b, "Your tools: %s. Any other tool is refused.\n", toolNames(tools))
	if l := limits(a.Role.Budget); l != "" {
		fmt.Fprintf(&b, "Your limit for this task: %s.\n", l)
	}
	b.WriteString("Finish by calling task_complete. Text outside a tool call is not delivered to anyone.\n")
	for _, r := range a.RuleSets {
		b.WriteString("\n" + strings.TrimSpace(r.Text) + "\n")
	}
	b.WriteString("\n" + strings.TrimSpace(a.Role.Prompt.Text) + "\n")
	return b.String()
}

func limits(b spec.Budget) string {
	var parts []string
	for _, f := range []struct {
		n    int64
		name string
	}{{b.Tokens, "tokens"}, {b.CachedTokens, "cached tokens"}, {b.Turns, "turns"}} {
		if f.n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", f.n, f.name))
		}
	}
	if b.ActiveTime > 0 {
		parts = append(parts, b.ActiveTime.String()+" of active time")
	}
	return strings.Join(parts, ", ")
}

// firstMessage says what a conversation is about. Like the opening, it must not vary.
func firstMessage(c control.Conversation) model.Message { return taskMessage(*c.Task) }

func taskMessage(t control.Task) model.Message {
	text := "Your task:\n" + t.Input.Text
	if t.Input.Data != nil {
		text += "\n\nInput data:\n" + string(t.Input.Data)
	}
	if len(t.Input.Results) > 0 {
		text += "\n\nThe tasks before this one:"
		for _, r := range t.Input.Results {
			text += "\n\n" + outcomeText(r)
		}
	}
	if l := limits(t.Budget); l != "" {
		text += "\n\nThe limit for this task and its subtasks: " + l + "."
	}
	if t.ResultSchema != nil {
		text += "\n\nPass the result in the data argument of task_complete. It must match this JSON Schema:\n" + string(t.ResultSchema)
	}
	return model.Message{Role: "user", Text: text}
}

func outcomeText(o control.Outcome) string {
	text := "## " + o.Name + "\n"
	if o.Phase != "Succeeded" {
		text += "It did not succeed: " + o.Phase
		if o.Reason != "" {
			text += ", " + o.Reason
		}
		return text + "."
	}
	if o.Result != nil {
		text += o.Result.Text
		if o.Result.Data != nil {
			text += "\n\nData:\n" + string(o.Result.Data)
		}
	}
	return text
}

func warningPrefix(l control.Limit) string {
	return fmt.Sprintf("Budget warning (%s %s)", l.Level, l.Field)
}

func warning(l control.Limit) model.Message {
	used, max := fmt.Sprint(l.Used), fmt.Sprint(l.Max)
	if l.Field == "activeTime" {
		used, max = (time.Duration(l.Used) * time.Millisecond).String(), (time.Duration(l.Max) * time.Millisecond).String()
	}
	return model.Message{Role: "user", Text: fmt.Sprintf("%s: %s of %s used. Finish soon.", warningPrefix(l), used, max)}
}
