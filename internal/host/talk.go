package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/engine"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// talk is one conversation of a running agent. The actor changes it, and the
// one operation in progress reads it.
type talk struct {
	control.Conversation
	a       *agent
	ctx     context.Context
	cancel  context.CancelFunc
	opening string
	allowed []builtinTool // what it may call; fixed, like the opening

	history  []model.Message // as it is stored
	edits    int64           // stored turns that differed from what was sent, as far as history has them
	caching  bool            // the provider reported cached input last time
	calling  bool
	acting   bool
	blocking bool // what it is doing is to record that it cannot go on
	next     *engine.ModelCall
	tools    []model.ToolCall
	pending  *model.ToolCall // waits for something outside the conversation
	missed   bool            // something changed while the call was looking for it
	taken    map[string]bool // messages that a tool result contained

	// While its result is under review, a task's conversation makes no model
	// call. Rounds tell an old view of the task from a new one.
	inReview     bool
	round, began int // the round it is in, and was in when the current tool call began
}

func newTalk(a *agent, c control.Conversation, history []model.Message) *talk {
	ctx, cancel := context.WithCancel(a.ctx)
	tools := toolsFor(a.Assignment, c.Kind)
	return &talk{inReview: c.Kind == "task" && c.Task.Phase == "InReview", round: roundOf(c), Conversation: c, a: a, ctx: ctx, cancel: cancel, history: history, edits: c.Edits, taken: map[string]bool{},
		allowed: tools, opening: opening(a.Assignment, c.Kind, tools)}
}

func roundOf(c control.Conversation) int {
	if c.Kind != "task" {
		return 0
	}
	return c.Task.Round
}

// see updates whether the task is under review.
func (t *talk) see(c control.Conversation) {
	if c.Kind == "task" && c.Task.Round >= t.round {
		t.round, t.inReview = c.Task.Round, c.Task.Phase == "InReview"
	}
}

func (t *talk) busy() bool { return t.calling || t.acting || t.next != nil || len(t.tools) > 0 }

// callModel makes one step of the conversation: reserve, call, commit. A
// general conversation is told which tasks the agent has.
func (t *talk) callModel(m engine.ModelCall, tasks string) (any, error) {
	a, c := t.a, t.a.h.Control
	tools := toolList(t.allowed)
	history, edits := t.history, t.edits
	for start, n := time.Now(), 1; ; n++ {
		r, err := c.Reserve(t.ctx, a.ref, t.UID, t.estimate(m.Append))
		if err != nil {
			return nil, err
		}
		if r.Over != nil {
			a.h.Log.Warn("budget reached", "agent", a.Address, "limit", *r.Over)
			if r.Over.Level == "run" {
				return called{talk: t, pause: "BudgetExceeded", why: control.Halt{Limit: r.Over}}, nil
			}
			err := c.BlockTask(t.ctx, a.ref, t.UID, "BudgetExceeded", r.Over)
			return called{talk: t, failed: true, pause: pauseReason(err)}, unlessPaused(err)
		}
		key, err := a.keyFor(t.ctx, r.KeyVersion)
		if code := control.Code(err); strings.HasPrefix(code, "Secret") || pauseReason(err) != "" {
			var e *control.Error
			errors.As(err, &e)
			return called{talk: t, pause: code, why: control.Halt{Message: e.Message}}, c.CommitFailure(t.ctx, a.ref, r.ID, false, 0)
		}
		if err != nil {
			return nil, err
		}
		if r.Edits != edits {
			if history, err = c.Turns(t.ctx, t.UID); err != nil {
				return nil, err
			}
			edits = r.Edits
		}
		add := slices.Clone(m.Append)
		if t.Kind == "general" && len(m.Read) > 0 && !t.said(tasks) {
			add = append([]model.Message{{Role: "user", Text: tasks}}, add...)
		}
		for _, l := range r.Near {
			if !t.warned(l) {
				add = append(add, warning(l))
			}
		}
		req := model.Request{Model: a.Role.Model.Name, Effort: a.Role.Model.Effort, System: t.opening, Tools: tools,
			Messages: slices.Concat([]model.Message{firstMessage(t.Conversation)}, history, add), Key: key}
		began := time.Now()
		reply, usage, err := a.model.Call(t.ctx, req)
		active := time.Since(began)
		if err == nil {
			reply.Role = "assistant"
			out, err := c.CommitReply(t.ctx, a.ref, r.ID, add, m.Read, reply, usage, active)
			return called{talk: t, history: append(append(history, out.Added...), out.Reply), edits: out.Edits, read: m.Read, reply: out.Reply, reminder: out.Reminder, cached: usage != nil && usage.CachedTokens > 0}, err
		}
		if t.ctx.Err() != nil {
			// Its answer is lost. If the agent goes on, nothing else would settle this.
			if a.ctx.Err() == nil {
				err = c.CommitFailure(a.ctx, a.ref, r.ID, true, active)
			}
			return nil, errors.Join(t.ctx.Err(), err)
		}
		if err := c.CommitFailure(t.ctx, a.ref, r.ID, errors.Is(err, context.DeadlineExceeded), active); err != nil {
			return nil, err
		}
		var temporary *model.TemporaryError
		if !errors.As(err, &temporary) || time.Since(start) > retryFor {
			a.h.Log.Error("model call failed", "agent", a.Address, "error", err)
			return called{talk: t, pause: "ModelError"}, nil
		}
		select {
		case <-time.After(max(temporary.After, a.h.Backoff(n))):
		case <-a.halt:
			return called{talk: t, failed: true}, nil // the run is paused, or was for a moment
		case <-t.ctx.Done():
			return nil, t.ctx.Err()
		}
	}
}

// block records that the conversation cannot go on by itself.
func (t *talk) block(reason string, over *control.Limit) (any, error) {
	err := t.a.h.Control.BlockTask(t.ctx, t.a.ref, t.UID, reason, over)
	return acted{talk: t, silent: true, pause: pauseReason(err)}, unlessPaused(err)
}

// said reports whether the last summary of the agent's tasks was this one.
func (t *talk) said(tasks string) bool {
	for i := len(t.history) - 1; i >= 0; i-- {
		if m := t.history[i]; m.Role == "user" && strings.HasPrefix(m.Text, tasksPrefix) {
			return m.Text == tasks
		}
	}
	return false
}

func (t *talk) warned(l control.Limit) bool {
	for _, m := range t.history {
		if m.Role == "user" && strings.HasPrefix(m.Text, warningPrefix(l)) {
			return true
		}
	}
	return false
}

// estimate guesses the next call's use, at 4 bytes a token. Input the provider
// has cached is left out, because it does not count as tokens.
func (t *talk) estimate(add []model.Message) spec.Budget {
	size := func(m any) int64 { b, _ := json.Marshal(m); return int64(len(b)) / 4 }
	last := len(t.history) - 1
	for last >= 0 && t.history[last].Role != "assistant" {
		last--
	}
	input := size(add)
	if t.caching && last >= 0 {
		input += size(t.history[last:])
	} else {
		input += size(t.opening) + size(toolList(t.allowed)) + size(firstMessage(t.Conversation)) + size(t.history)
	}
	var output int64
	for i, seen := len(t.history)-1, 0; i >= 0 && seen < 3; i-- {
		if t.history[i].Role == "assistant" {
			output = max(output, size(t.history[i]))
			seen++
		}
	}
	if output == 0 {
		output = 1024
	}
	return spec.Budget{Tokens: input + output, Turns: 1}
}

// callTool checks and runs one tool call, and stores its result.
func (t *talk) callTool(call model.ToolCall) (any, error) {
	c, ref := t.a.h.Control, t.a.ref
	r := acted{talk: t, call: call, result: model.ToolResult{CallID: call.ID}}
	i := slices.IndexFunc(t.allowed, func(b builtinTool) bool { return b.Name == call.Name })
	if i < 0 {
		r.denied = true
		r.result.Error, r.result.Text = "ToolDenied", fmt.Sprintf("you have no tool named %q. Your tools: %s", call.Name, toolNames(t.allowed))
		err := c.DenyTool(t.ctx, ref, t.UID, call, "ToolDenied", resultMessage(r.result))
		r.pause = pauseReason(err)
		return r, unlessPaused(err)
	}
	if problem := checkArgs(t.allowed[i], call.Args); problem != "" {
		r.result.Error, r.result.Text = "ToolInvalidArguments", problem
		return r, c.CommitResult(t.ctx, ref, t.UID, resultMessage(r.result))
	}
	u := &use{c: c, ref: ref, conv: t.Conversation, call: call, agent: t.a.Assignment}
	out, err := t.allowed[i].Run(t.ctx, u)
	r.consumed = u.consumed
	var e *control.Error
	switch {
	case err == nil:
		r.ended, r.rest, r.pending, r.handedIn = out.Ends, out.Rest, out.Pending, out.HandedIn
		if u.kept != nil {
			r.result = *u.kept
		}
		return r, nil
	case pauseReason(err) != "":
		r.pause = pauseReason(err)
		return r, nil
	case !errors.As(err, &e) || e.Code == "StaleEpoch" || e.Code == "ConversationEnded":
		return nil, err
	}
	// Anything else is for the model to deal with.
	if u.refused {
		r.denied, r.result = true, *u.kept // and it is stored already
		return r, nil
	}
	r.result.Error, r.result.Text = e.Code, e.Message
	if e.Code == "InvalidResult" {
		r.result.Error = "ToolInvalidArguments"
	}
	if e.Code == "Denied" || e.Code == "FieldGuarded" {
		r.denied = true
		err = c.DenyTool(t.ctx, ref, t.UID, call, e.Code, resultMessage(r.result))
	} else {
		err = c.CommitResult(t.ctx, ref, t.UID, resultMessage(r.result))
	}
	r.pause = pauseReason(err)
	return r, unlessPaused(err)
}

func resultMessage(r model.ToolResult) model.Message {
	return model.Message{Role: "tool", ToolResults: []model.ToolResult{r}}
}
