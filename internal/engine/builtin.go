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
	cuts    int    // replies in a row that reached their size limit
	nudge   string // the reminder that the last model call ended with
	inbox   []Deliver
	taken   []Deliver // read by the model call in progress
}

const cutNotice = "Your reply reached the size limit and was cut off, so none of its tool calls ran. Continue in smaller steps."

const maxCuts = 3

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
		if m.Reply.Cut {
			t.cuts++
			return b.cut(ctx, t)
		}
		t.cuts = 0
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

// cut asks for the rest of a reply, unless that keeps failing.
func (b *builtin) cut(ctx context.Context, t *talk) error {
	if t.cuts < maxCuts || len(t.inbox) > 0 {
		return b.callModel(ctx, t, cutNotice)
	}
	t.cuts, t.resting = 0, true
	return b.port.Send(ctx, TaskUpdate{Conversation: t.id, State: "Blocked", Reason: "ReplyTooLong"})
}

// cutsAtEnd counts the replies in a row that were cut off, up to the last one.
func cutsAtEnd(history []model.Message) (n int) {
	told := true
	for i := len(history) - 1; i >= 0; i-- {
		switch m := history[i]; {
		case m.Role == "assistant" && (!m.Cut || !told):
			return n
		case m.Role == "assistant":
			n, told = n+1, false
		case m.Text == cutNotice:
			told = true
		}
	}
	return n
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
	t := &talk{id: m.Conversation, inbox: m.Unread}
	b.talks[m.Conversation] = t
	last := len(m.History) - 1
	for last >= 0 && m.History[last].Role != "assistant" {
		last--
	}
	var open []model.ToolCall // without a result, because a crash cut them off
	if last >= 0 {
		answered := map[string]bool{}
		for _, h := range m.History[last+1:] {
			for _, r := range h.ToolResults {
				answered[r.CallID] = true
			}
		}
		for _, c := range m.History[last].ToolCalls {
			if !answered[c.ID] {
				open = append(open, c)
			}
		}
	}
	switch {
	case len(open) > 0:
		t.rest = m.Resting
		return b.replied(ctx, t, open, "")
	case last >= 0 && m.History[last].Cut && !m.Resting:
		t.cuts = cutsAtEnd(m.History)
		return b.cut(ctx, t)
	case len(t.inbox) > 0:
		return b.callModel(ctx, t, "")
	case m.Resting, len(m.History) == 0 && m.Kind == "general": // which begins with a message
		t.resting = true
		return nil
	case last < 0 || len(m.History[last].ToolCalls) > 0:
		return b.callModel(ctx, t, "")
	}
	if last > 0 && m.History[last-1].Role == "user" {
		t.nudge = m.History[last-1].Text
	}
	return b.replied(ctx, t, nil, m.Reminder)
}
