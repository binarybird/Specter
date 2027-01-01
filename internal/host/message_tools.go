package host

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

func always(control.Assignment, string) bool { return true }

// maySend is true for an agent that some rule lets send a kind of message.
func maySend(kind string) func(control.Assignment, string) bool {
	return func(a control.Assignment, _ string) bool {
		for _, c := range a.Contacts {
			for _, m := range c.Allowed {
				if m.Kind == kind {
					return true
				}
			}
		}
		return false
	}
}

const (
	toField   = `"to":{"type":"string","description":"An agent, member or group, such as writer-0 or writer"}`
	textField = `"text":{"type":"string"}`
	typeField = `"type":{"type":"string","description":"The message type; text if left out"},"data":{"description":"Structured content, for types that ask for it"}`
)

// invalid tells a model that an argument does not make sense.
func invalid(format string, args ...any) error {
	return &control.Error{Code: "ToolInvalidArguments", Message: fmt.Sprintf(format, args...)}
}

func duration(field, s string) (time.Duration, error) {
	d, err := spec.ParseDuration(s)
	if err != nil {
		return 0, invalid("%s: %v", field, err)
	}
	return time.Duration(d), nil
}

func messageNumber(s string) (int64, error) {
	n, err := strconv.ParseInt(strings.TrimPrefix(s, "m"), 10, 64)
	if err != nil || n < 1 {
		return 0, invalid("%q does not name a message; write it as m12", s)
	}
	return n, nil
}

// keep makes r the call's result, which is stored together with its effect.
func (u *use) keep(r model.ToolResult) model.Message {
	r.CallID = u.call.ID
	u.kept = &r
	return resultMessage(r)
}

// record keeps the outcome of sending something, also when it was refused.
func (u *use) record(sent func(control.Accepted) string) control.Record {
	return func(a control.Accepted, err error) *model.Message {
		var r model.ToolResult
		if err != nil {
			r, u.refused = refusal(err), true
		} else if r.Text = sent(a); r.Text == "" {
			return nil // the result comes later
		}
		m := u.keep(r)
		return &m
	}
}

// refusal explains a typed error, and what to do instead.
func refusal(err error) model.ToolResult {
	r := model.ToolResult{Error: control.Code(err), Text: err.Error()}
	switch r.Error {
	case "Denied", "UnknownRecipient":
		r.Text += ". Use contacts to see whom you may message."
	case "InboxFull":
		r.Text += ". Try again later, or ask somebody else."
	case "LoopLimit":
		r.Text += ". Finish with what you know."
	}
	return r
}

type outgoing struct {
	To, Text, Type string
	Data           json.RawMessage
	Wait           *bool
	Deadline       string
}

func (u *use) outgoing(kind string) (control.Outgoing, error) {
	var in outgoing
	if err := u.args(&in); err != nil {
		return control.Outgoing{}, err
	}
	m := control.Outgoing{ID: control.MessageID(u.conv.UID, u.call.ID), To: in.To, Kind: kind, Type: in.Type, Text: in.Text, Data: in.Data}
	if m.Type == "" {
		m.Type = spec.TextType
	}
	if kind == "ask" {
		m.Wait = in.Wait == nil || *in.Wait
	}
	var err error
	if in.Deadline != "" {
		m.Deadline, err = duration("deadline", in.Deadline)
	}
	return m, err
}

func sentText(a control.Accepted) string {
	text := fmt.Sprintf("Sent as m%d to %s.", a.Number, a.Agent)
	if a.Busy {
		text += " It is busy, so it may not read this at once."
	}
	return text
}

// awaitAnswers ends a call once all its asks have. Until then the call stays
// open, and the agent makes it again after each change.
func (u *use) awaitAnswers(ctx context.Context, numbers []int64) (outcome, error) {
	done, err := u.c.Answers(ctx, u.ref, u.conv.UID, numbers, func(all []control.Answer) model.Message {
		var texts []string
		for _, a := range all {
			u.consumed = append(u.consumed, a.ID)
			texts = append(texts, answerText(a))
		}
		r := model.ToolResult{Text: strings.Join(texts, "\n\n")}
		if len(all) == 1 {
			r.Error = all[0].Error
		}
		return u.keep(r)
	})
	return outcome{Pending: !done}, err
}

func answerText(a control.Answer) string {
	text := a.Text
	if a.Data != nil {
		text = strings.TrimSpace(text + "\n\nData:\n" + string(a.Data))
	}
	switch a.Error {
	case "":
		return fmt.Sprintf("Answer to m%d from %s:\n%s", a.Number, a.From, text)
	case "Refused":
		return fmt.Sprintf("%s declined to answer m%d:\n%s", a.From, a.Number, text)
	}
	return fmt.Sprintf("There will be no answer to m%d: %s.", a.Number, a.Error)
}

var messageTools = []builtinTool{
	{
		Tool: model.Tool{Name: "send", Description: "Tell another agent something. No answer comes back.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["to"],"properties":{` + toField + `,` + textField + `,` + typeField + `}}`)},
		AuditActions: []string{"message.denied", "failure.escalated", "agent.paused", "agent.failed"},
		Offered:      maySend("tell"),
		Run: func(ctx context.Context, u *use) (outcome, error) {
			m, err := u.outgoing("tell")
			if err == nil {
				_, err = u.c.SendMessage(ctx, u.ref, u.conv.UID, m, u.record(sentText))
			}
			return outcome{}, err
		},
	},
	{
		Tool: model.Tool{Name: "ask", Description: "Ask another agent a question. By default you wait for the answer, which is the result of this call. " +
			"With wait false you go on, and the answer arrives as a message.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["to"],"properties":{` + toField + `,` + textField + `,` + typeField + `,` +
				`"wait":{"type":"boolean"},"deadline":{"type":"string","description":"How long the answer may take, such as 10m; 30m if left out"}}}`)},
		AuditActions: []string{"message.denied", "failure.escalated", "agent.paused", "agent.failed"},
		Offered:      maySend("ask"),
		Run: func(ctx context.Context, u *use) (outcome, error) {
			m, err := u.outgoing("ask")
			if err != nil {
				return outcome{}, err
			}
			a, err := u.c.SendMessage(ctx, u.ref, u.conv.UID, m, u.record(func(a control.Accepted) string {
				if m.Wait {
					return ""
				}
				return sentText(a) + " The answer will arrive as a message."
			}))
			if err != nil || !m.Wait {
				return outcome{}, err
			}
			return u.awaitAnswers(ctx, []int64{a.Number})
		},
	},
	{
		Tool: model.Tool{Name: "await", Description: "Wait for the answers to questions that you asked without waiting.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["messages"],"properties":{` +
				`"messages":{"type":"array","minItems":1,"maxItems":100,"items":{"type":"string"},"description":"Your questions, such as m12"}}}`)},
		AuditActions: []string{},
		Offered:      maySend("ask"),
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct{ Messages []string }
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			var numbers []int64
			for _, s := range in.Messages {
				n, err := messageNumber(s)
				if err != nil {
					return outcome{}, err
				}
				numbers = append(numbers, n)
			}
			return u.awaitAnswers(ctx, numbers)
		},
	},
	{
		Tool: model.Tool{Name: "reply", Description: "Answer a question from another agent, once. With refuse true, decline it and say why.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["message","text"],"properties":{` +
				`"message":{"type":"string","description":"The question, such as m12"},` + textField + `,"data":{"description":"Structured content, if useful"},"refuse":{"type":"boolean"}}}`)},
		AuditActions: []string{"message.denied", "failure.escalated", "agent.paused", "agent.failed"},
		Offered:      func(a control.Assignment, _ string) bool { return a.Askable },
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct {
				Message, Text string
				Data          json.RawMessage
				Refuse        bool
			}
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			n, err := messageNumber(in.Message)
			if err != nil {
				return outcome{}, err
			}
			m := control.Outgoing{ID: control.MessageID(u.conv.UID, u.call.ID), Kind: "reply", Type: spec.TextType, Text: in.Text, Data: in.Data}
			return outcome{}, u.c.Reply(ctx, u.ref, u.conv.UID, n, m, in.Refuse, u.record(func(a control.Accepted) string {
				return fmt.Sprintf("Your answer to m%d was sent.", a.Number)
			}))
		},
	},
	{
		Tool: model.Tool{Name: "contacts", Description: "List whom you may message now, and whether they are idle, working, paused or failed.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"query":{"type":"string","description":"A word in the address or description"}}}`)},
		AuditActions: []string{},
		Offered:      always,
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct{ Query string }
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			l, err := u.c.Contacts(ctx, u.ref.UID, in.Query)
			if err != nil {
				return outcome{}, err
			}
			b, err := json.Marshal(l)
			if err != nil {
				return outcome{}, err
			}
			return outcome{}, u.c.CommitResult(ctx, u.ref, u.conv.UID, u.keep(model.ToolResult{Text: string(b)}))
		},
	},
	{
		Tool: model.Tool{Name: "set_timer", Description: "Be told something later. Until then you may stop, and will be woken.",
			Schema: json.RawMessage(`{"type":"object","additionalProperties":false,"required":["after","note"],"properties":{` +
				`"after":{"type":"string","description":"From 1s to 24h, such as 10m"},"note":{"type":"string","maxLength":4000,"description":"What to remind you of"}}}`)},
		AuditActions: []string{},
		Offered:      always,
		Run: func(ctx context.Context, u *use) (outcome, error) {
			var in struct{ After, Note string }
			if err := u.args(&in); err != nil {
				return outcome{}, err
			}
			after, err := duration("after", in.After)
			if err != nil {
				return outcome{}, err
			}
			return outcome{}, u.c.SetTimer(ctx, u.ref, u.conv.UID, after, in.Note, u.keep(model.ToolResult{Text: "The timer is set."}))
		},
	},
}
