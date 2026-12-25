package engine

import (
	"context"

	"specter.dev/specter/internal/model"
)

type builtin struct {
	port  Port
	talks map[string]*talk
}

// talk is where one conversation stands.
type talk struct {
	id      string
	waiting map[string]bool // tool calls without a result
	resting bool
	rest    bool   // a tool result said to rest
	nudge   string // the reminder that the last model call ended with
	inbox   []Deliver
	taken   []Deliver // read by the model call in progress
}

// NewBuiltin returns the engine that runs a model in a loop: call the model,
// run the tools it asks for, repeat.
func NewBuiltin() Engine { return &builtin{talks: map[string]*talk{}} }

func (b *builtin) Run(ctx context.Context, p Port) error {
	b.port = p
	if err := p.Send(ctx, Hello{Protocol}); err != nil {
		return err
	}
	for {
		m, err := p.Recv(ctx)
		if err != nil {
			return err
		}
		if _, stop := m.(Stop); stop {
			return nil
		}
		if err := b.handle(ctx, m); err != nil {
			return err
		}
	}
}

// handle ignores messages about a conversation that was closed meanwhile.
func (b *builtin) handle(ctx context.Context, m ToEngine) error {
	switch m := m.(type) {
	case Opened:
		return b.resume(ctx, m)
	case Closed:
		delete(b.talks, m.Conversation)
	case Deliver:
		t := b.talks[m.Conversation]
		if t == nil {
			return nil
		}
		t.inbox = append(t.inbox, m)
		if t.resting {
			return b.callModel(ctx, t, "")
		}
	case ModelResult:
		t := b.talks[m.Conversation]
		if t == nil {
			return nil
		}
		if m.Err != nil {
			t.inbox, t.taken = append(t.taken, t.inbox...), nil // not read after all
			t.resting = true
			return nil
		}
		t.taken = nil
		return b.replied(ctx, t, m.Reply.ToolCalls, m.Reminder)
	case ToolResult:
		t := b.talks[m.Conversation]
		if t == nil || !t.waiting[m.Result.CallID] {
			return nil
		}
		delete(t.waiting, m.Result.CallID)
		t.rest = t.rest || m.Rest
		if len(t.waiting) > 0 {
			return nil
		}
		if t.rest && len(t.inbox) == 0 {
			t.resting = true
			return nil
		}
		return b.callModel(ctx, t, "")
	}
	return nil
}

// callModel hands over what was delivered, and a reminder if there is one.
func (b *builtin) callModel(ctx context.Context, t *talk, reminder string) error {
	c := ModelCall{Conversation: t.id}
	for _, d := range t.inbox {
		c.Append = append(c.Append, d.Message)
		c.Read = append(c.Read, d.ID)
	}
	if reminder != "" {
		c.Append = append(c.Append, model.Message{Role: "user", Text: reminder})
	}
	t.taken, t.inbox = t.inbox, nil
	t.resting, t.rest, t.nudge = false, false, reminder
	return b.port.Send(ctx, c)
}

// replied acts on a reply, given its tool calls that have no result yet.
func (b *builtin) replied(ctx context.Context, t *talk, calls []model.ToolCall, reminder string) error {
	if len(calls) == 0 {
		switch {
		case len(t.inbox) > 0:
			return b.callModel(ctx, t, "")
		case reminder == "":
			t.resting = true
			return nil
		case t.nudge != reminder:
			return b.callModel(ctx, t, reminder)
		}
		t.resting = true
		return b.port.Send(ctx, TaskUpdate{Conversation: t.id, State: "Blocked", Reason: "NoProgress"})
	}
	t.waiting = map[string]bool{}
	for _, c := range calls {
		t.waiting[c.ID] = true
	}
	for _, c := range calls {
		if err := b.port.Send(ctx, ToolCall{Conversation: t.id, Call: c}); err != nil {
			return err
		}
	}
	return nil
}

// resume works out the next step from what is stored alone.
func (b *builtin) resume(ctx context.Context, m Opened) error {
	t := &talk{id: m.Conversation, resting: m.Resting}
	b.talks[m.Conversation] = t
	last := len(m.History) - 1
	for last >= 0 && m.History[last].Role != "assistant" {
		last--
	}
	if last < 0 {
		if m.Resting {
			return nil
		}
		if m.Kind == "general" { // it begins with a message, which is on its way
			t.resting = true
			return nil
		}
		return b.callModel(ctx, t, "")
	}
	reply := m.History[last]
	if len(reply.ToolCalls) == 0 {
		if m.Resting {
			return nil
		}
		if last > 0 && m.History[last-1].Role == "user" {
			t.nudge = m.History[last-1].Text
		}
		return b.replied(ctx, t, nil, m.Reminder)
	}
	answered := map[string]bool{}
	for _, h := range m.History[last+1:] {
		for _, r := range h.ToolResults {
			answered[r.CallID] = true
		}
	}
	var open []model.ToolCall
	for _, c := range reply.ToolCalls {
		if !answered[c.ID] {
			open = append(open, c)
		}
	}
	if m.Resting {
		if len(open) == 0 {
			return nil
		}
		t.resting, t.rest = false, true // once the calls that a crash cut off are done
	}
	if len(open) == 0 {
		return b.callModel(ctx, t, "")
	}
	return b.replied(ctx, t, open, "")
}
