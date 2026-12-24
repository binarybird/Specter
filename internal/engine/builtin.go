package engine

import (
	"context"

	"specter.dev/specter/internal/model"
)

// Reminder is sent once when the model stops without ending its task.
const Reminder = "You stopped without finishing. Call task_complete with your result, or task_block with the reason."

type builtin struct {
	port  Port
	tasks map[string]*progress
}

type progress struct {
	waiting  map[string]bool // tool calls without a result
	reminded bool            // the reminder was the last thing said to the model
}

// NewBuiltin returns the engine that runs a model in a loop: call the model,
// run the tools it asks for, repeat.
func NewBuiltin() Engine { return &builtin{tasks: map[string]*progress{}} }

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

func (b *builtin) handle(ctx context.Context, m ToEngine) error {
	switch m := m.(type) {
	case TaskAssigned:
		return b.resume(ctx, m)
	case TaskCancelled:
		delete(b.tasks, m.Task)
	case ModelResult:
		t := b.tasks[m.Task]
		if t == nil {
			return nil // cancelled meanwhile
		}
		if m.Err != nil {
			delete(b.tasks, m.Task) // the agent pauses, and assigns the task again when resumed
			return nil
		}
		return b.replied(ctx, m.Task, t, m.Reply.ToolCalls)
	case ToolResult:
		t := b.tasks[m.Task]
		if t == nil || !t.waiting[m.Result.CallID] {
			return nil
		}
		if m.TaskEnded {
			delete(b.tasks, m.Task)
			return nil
		}
		delete(t.waiting, m.Result.CallID)
		if len(t.waiting) == 0 {
			return b.callModel(ctx, m.Task, t, false)
		}
	}
	return nil
}

func (b *builtin) callModel(ctx context.Context, task string, t *progress, remind bool) error {
	t.reminded = remind
	c := ModelCall{Task: task}
	if remind {
		c.Append = []model.Message{{Role: "user", Text: Reminder}}
	}
	return b.port.Send(ctx, c)
}

// replied acts on a reply, given its tool calls that have no result yet.
func (b *builtin) replied(ctx context.Context, task string, t *progress, calls []model.ToolCall) error {
	if len(calls) == 0 {
		if !t.reminded {
			return b.callModel(ctx, task, t, true)
		}
		delete(b.tasks, task)
		return b.port.Send(ctx, TaskUpdate{Task: task, State: "Blocked", Reason: "NoProgress"})
	}
	t.waiting = map[string]bool{}
	for _, c := range calls {
		t.waiting[c.ID] = true
	}
	for _, c := range calls {
		if err := b.port.Send(ctx, ToolCall{Task: task, Call: c}); err != nil {
			return err
		}
	}
	return nil
}

// resume works out the next step from the stored conversation alone.
func (b *builtin) resume(ctx context.Context, m TaskAssigned) error {
	t := &progress{}
	b.tasks[m.Task] = t
	last := len(m.History) - 1
	for last >= 0 && m.History[last].Role != "assistant" {
		last--
	}
	if last < 0 {
		return b.callModel(ctx, m.Task, t, false)
	}
	reply := m.History[last]
	if len(reply.ToolCalls) == 0 {
		t.reminded = last > 0 && m.History[last-1].Role == "user" && m.History[last-1].Text == Reminder
		return b.replied(ctx, m.Task, t, nil)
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
	if len(open) == 0 {
		return b.callModel(ctx, m.Task, t, false)
	}
	return b.replied(ctx, m.Task, t, open)
}
