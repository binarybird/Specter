package host

import (
	"encoding/json"
	"fmt"
	"slices"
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
	if l := limits(a.Role.Budget); l != "" && kind != "general" {
		fmt.Fprintf(&b, "Your limit for this task: %s.\n", l)
	}
	switch kind {
	case "task":
		b.WriteString("Finish by calling task_complete. ")
	case "review":
		b.WriteString("Finish by calling task_review. ")
	}
	b.WriteString("Text outside a tool call is not delivered to anyone.\n")
	switch {
	case a.Run.Interactive:
	case kind == "task":
		b.WriteString("Nobody watches this run. Do not ask for confirmation or wait for a person. Decide for yourself, or call task_block and say what is missing.\n")
	default:
		b.WriteString("Nobody watches this run. Do not ask for confirmation or wait for a person. Decide for yourself.\n")
	}
	if kind == "task" {
		b.WriteString(powers(a))
	}
	b.WriteString(contacts(a))
	b.WriteString(workspaces(a, kind))
	for _, r := range a.RuleSets {
		b.WriteString("\n" + strings.TrimSpace(r.Text) + "\n")
	}
	b.WriteString("\n" + strings.TrimSpace(a.Role.Prompt.Text) + "\n")
	return b.String()
}

// powers says whom an agent may give tasks to, and whose it may cancel.
func powers(a control.Assignment) string {
	var b strings.Builder
	if members := over(a, "assign"); members != nil {
		b.WriteString("You may give tasks to:\n")
		for _, m := range members {
			fmt.Fprintf(&b, "- %s: %s", m, a.Roles[m])
			var by []string
			for _, r := range a.Team.Members {
				if a.Team.HasPower(r.Name, m, "review") {
					by = append(by, r.Name)
				}
			}
			if by != nil {
				fmt.Fprintf(&b, " Its results may be reviewed by %s.", strings.Join(by, " or "))
			}
			b.WriteString("\n")
		}
	}
	if members := over(a, "cancel"); members != nil {
		fmt.Fprintf(&b, "You may cancel subtasks given to: %s.\n", strings.Join(members, ", "))
	}
	if members := over(a, "resume"); members != nil {
		fmt.Fprintf(&b, "You may let these go on when Specter has paused them: %s (agent_resume).\n", strings.Join(members, ", "))
	}
	return b.String()
}

// contacts says whom an agent may message, when the run started.
func contacts(a control.Assignment) string {
	if len(a.Contacts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("You may message:\n")
	used := map[string]bool{}
	for _, c := range a.Contacts {
		var kinds, types []string
		for _, m := range c.Allowed {
			kinds = append(kinds, m.Kind)
			for _, t := range m.Types {
				if used[t] = true; !slices.Contains(types, t) {
					types = append(types, t)
				}
			}
		}
		fmt.Fprintf(&b, "- %s: %s (%s; types: %s)\n", c.Address, c.Description, strings.Join(kinds, ", "), strings.Join(types, ", "))
	}
	heading := "The data of these message types must match its JSON Schema:\n"
	for _, t := range a.Team.MessageTypes {
		if used[t.Name] {
			var v any
			json.Unmarshal(t.Schema, &v) // it was checked when the team was applied
			schema, _ := json.Marshal(v)
			fmt.Fprintf(&b, "%s- %s: %s\n", heading, t.Name, schema)
			heading = ""
		}
	}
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
func firstMessage(c control.Conversation) model.Message {
	if c.Kind == "general" {
		return model.Message{Role: "user", Text: "This is your general conversation. Messages that concern none of your tasks arrive here. When you have dealt with them, stop."}
	}
	if c.Kind == "review" {
		return reviewMessage(c)
	}
	return taskMessage(*c.Task)
}

func reviewMessage(c control.Conversation) model.Message {
	t := c.Task
	text := fmt.Sprintf("Review the result of task %s by %s (round %d). Approve it only if it does what the task asks.\n\nThe task:\n%s", t.Name, t.Agent, c.Review.Round, inputText(*t))
	if t.ResultSchema != nil {
		text += "\n\nThe data of the result was checked against this JSON Schema:\n" + string(t.ResultSchema)
	}
	text += "\n\nThe result:\n" + c.Review.Result.String()
	if len(c.Review.Earlier) > 0 {
		text += "\n\nEarlier results were rejected for these reasons:"
		for _, r := range c.Review.Earlier {
			text += "\n- " + r
		}
	}
	return model.Message{Role: "user", Text: text}
}

func taskMessage(t control.Task) model.Message {
	text := "Your task:\n" + inputText(t)
	if l := limits(t.Budget); l != "" {
		text += "\n\nThe limit for this task and its subtasks: " + l + "."
	}
	if t.ResultSchema != nil {
		text += "\n\nPass the result in the data argument of task_complete. It must match this JSON Schema:\n" + string(t.ResultSchema)
	}
	return model.Message{Role: "user", Text: text}
}

func inputText(t control.Task) string {
	text := t.Input.Text
	if t.Input.Data != nil {
		text += "\n\nInput data:\n" + string(t.Input.Data)
	}
	if len(t.Input.Results) > 0 {
		text += "\n\nThe tasks before this one:"
		for _, r := range t.Input.Results {
			text += "\n\n" + outcomeText(r)
		}
	}
	return text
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
