package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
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
	allowed []builtinTool // what it may call; fixed once it is ready, like the opening
	ready   bool          // allowed has the tools of servers
	servers *servers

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
	t := &talk{inReview: c.Kind == "task" && c.Task.Phase == "InReview", round: roundOf(c), Conversation: c, a: a, ctx: ctx, cancel: cancel, history: history, edits: c.Edits, taken: map[string]bool{},
		allowed: tools, opening: opening(a.Assignment, c.Kind, tools)}
	t.servers = newServers(t)
	return t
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
	if out, err := t.prepare(); out != nil || err != nil {
		return out, err
	}
	tools := toolList(t.allowed)
	history, edits, caching := t.history, t.edits, t.caching
	dropped := false // Raw parts, once
	tooLong := false // the provider says that the conversation does not fit
	summaries := 0   // calls for one that said nothing
	for start, n := time.Now(), 1; ; n++ {
		r, err := c.Reserve(t.ctx, a.ref, t.UID, t.estimate(history, m.Append, caching))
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
		t.servers.secrets = r.KeyVersion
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
		if t.Kind == "general" && (len(m.Read) > 0 || shortened(history)) && !said(history, tasks) {
			add = append([]model.Message{{Role: "user", Text: tasks}}, add...)
		}
		for _, l := range r.Near {
			if !warned(history, l) {
				add = append(add, warning(l))
			}
		}
		// A summary covers what is stored. What is new comes after it.
		next, size := t.plan(r.Context, history, add, tooLong)
		if next == giveUp {
			if err := c.CommitFailure(t.ctx, a.ref, r.ID, false, 0); err != nil {
				return nil, err
			}
			return t.stop(control.ContextFull, m.Read, model.Failure{Message: contextFull})
		}
		limit := replyLimit(a.Assignment)
		if next == summarize {
			add = []model.Message{{Role: "user", Text: summaryRequest}}
			if left := a.Endpoint.Window(a.Role.Model.Name) - size; left > 0 {
				limit = min(limit, left)
			}
		}
		shown, err := a.withImages(t.ctx, history)
		if err != nil {
			return nil, err
		}
		req := model.Request{Model: a.Role.Model.Name, Effort: a.Role.Model.Effort, System: t.opening, Tools: tools,
			Messages: slices.Concat([]model.Message{firstMessage(t.Conversation)}, shown, add), Key: key,
			MaxOutput: limit, Parameters: a.Role.Model.Parameters}
		began := time.Now()
		reply, usage, err := a.model.Call(t.ctx, req)
		active := time.Since(began)
		if err == nil && next == summarize {
			tooLong = false
			text := strings.TrimSpace(reply.Text)
			if text == "" || reply.Cut && text == model.CutOff {
				if err := c.CommitFailure(t.ctx, a.ref, r.ID, true, active); err != nil {
					return nil, err
				}
				if summaries++; summaries == 2 {
					return t.stop(control.ContextFull, m.Read, model.Failure{Message: "the model did not summarize the conversation"})
				}
				tooLong = true
				continue
			}
			m, err := c.CommitSummary(t.ctx, a.ref, r.ID, text, usage, active)
			if err != nil {
				return nil, err
			}
			history, caching = []model.Message{m}, false // and the next reservation makes it read this again
			a.h.Log.Info("conversation summarized", "agent", a.Address, "tokens", size)
			continue
		}
		if err == nil {
			reply = repair(reply, history)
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
		f := failure(err)
		if err := c.CommitFailure(t.ctx, a.ref, r.ID, f.Lost, active); err != nil {
			return nil, err
		}
		if f.Kind == model.BadHistory && !dropped {
			a.h.Log.Warn("the provider rejects its own earlier replies; sending their text instead", "agent", a.Address, "error", err)
			dropped = true
			if err := c.DropRaw(t.ctx, a.ref, t.UID); err != nil {
				return nil, err
			}
			continue
		}
		if f.Kind != model.Temporary || time.Since(start) > a.patience() {
			a.h.Log.Error("model call failed", "agent", a.Address, "error", err)
			switch f.Kind {
			case model.Refused:
				return t.stop(control.ModelRefused, m.Read, f)
			case model.TooLong:
				if next != summarize && lastReply(history) >= 0 {
					tooLong = true
					continue
				}
				return t.stop(control.ContextFull, m.Read, model.Failure{Message: contextFull})
			}
			return called{talk: t, pause: "ModelError", why: control.Halt{Message: f.Message}}, nil
		}
		select {
		case <-time.After(max(f.After, a.h.Backoff(n))):
		case <-a.halt:
			return called{talk: t, failed: true}, nil // the run is paused, or was for a moment
		case <-t.ctx.Done():
			return nil, t.ctx.Err()
		}
	}
}

const maxReply = 32_000 // tokens, unless the role says otherwise

// replyLimit is how many tokens a reply may have.
func replyLimit(a control.Assignment) int64 {
	n := model.OutputLimit(a.Role.Model.Parameters)
	if n == 0 {
		n = maxReply
	}
	if known, ok := model.Lookup(a.Endpoint.Provider, a.Role.Model.Name); ok {
		n = min(n, known.MaxOutput)
	}
	if window := a.Endpoint.Window(a.Role.Model.Name); window > 0 {
		n = min(n, max(1, window-threshold(a, window))) // what a conversation just short of a summary leaves free
	}
	return n
}

const contextFull = "the conversation does not fit into the model's context window, even with a summary"

// failure gives a call's error with a message that people may see.
func failure(err error) model.Failure {
	f := model.Failure{Lost: errors.Is(err, context.DeadlineExceeded)}
	if known := (*model.Failure)(nil); errors.As(err, &known) {
		f = *known
	}
	if f.Message == "" {
		f.Message = "the model call failed; the log says more"
	}
	if r := []rune(f.Message); len(r) > maxMessage {
		f.Message = string(r[:maxMessage-1]) + "…"
	}
	return f
}

const maxMessage = 500 // characters

// stop ends a conversation's work for a reason that another try does not
// change. Without a task to block, the agent itself has to stop.
func (t *talk) stop(reason string, shown []string, f model.Failure) (any, error) {
	if t.Kind == "general" && t.a.Run.Interactive {
		return called{talk: t, pause: reason, why: control.Halt{Message: f.Message}}, nil
	}
	var note []string
	if reason == control.ToolUnavailable || !t.a.Run.Interactive {
		note = append(note, f.Message)
	}
	err := t.a.h.Control.StopTask(t.ctx, t.a.ref, t.UID, reason, shown, note...)
	return called{talk: t, failed: true, pause: pauseReason(err)}, unlessPaused(err)
}

// repair makes a reply fit to store. Results and messages are found by the ID of
// their tool call, so each ID must be new in its conversation.
func repair(m model.Message, history []model.Message) model.Message {
	m.Role = "assistant"
	if m.Cut {
		if len(m.ToolCalls) > 0 {
			m.ToolCalls, m.Raw = nil, nil
		}
		return m
	}
	before, here := map[string]bool{}, map[string]bool{}
	for _, h := range history {
		for _, c := range h.ToolCalls {
			before[c.ID] = true
			before[c.WireID] = true
		}
	}
	m.ToolCalls = slices.Clone(m.ToolCalls)
	for i := range m.ToolCalls {
		c := &m.ToolCalls[i]
		switch id := c.ID; {
		case id == "" || here[id]:
			c.ID, m.Raw = uuid.NewString(), nil // no result could be matched to it
		case before[id] || shortened(history): // earlier IDs are out of sight, so any may be taken
			c.ID, c.WireID = uuid.NewString(), id
			here[id] = true
		default:
			here[id] = true
		}
	}
	return m
}

// block records that the conversation cannot go on by itself.
func (t *talk) block(reason string, over *control.Limit) (any, error) {
	var err error
	if reason == control.ReplyTooLong {
		err = t.a.h.Control.StopTask(t.ctx, t.a.ref, t.UID, reason, nil)
	} else {
		err = t.a.h.Control.BlockTask(t.ctx, t.a.ref, t.UID, reason, over)
	}
	return acted{talk: t, silent: true, pause: pauseReason(err)}, unlessPaused(err)
}

// said reports whether the last summary of the agent's tasks was this one.
func said(history []model.Message, tasks string) bool {
	for i := len(history) - 1; i >= 0; i-- {
		if m := history[i]; m.Role == "user" && strings.HasPrefix(m.Text, tasksPrefix) {
			return m.Text == tasks
		}
	}
	return false
}

func warned(history []model.Message, l control.Limit) bool {
	for _, m := range history {
		if m.Role == "user" && strings.HasPrefix(m.Text, warningPrefix(l)) {
			return true
		}
	}
	return false
}

// estimate guesses the next call's use, at 4 bytes a token. Input the provider
// has cached is left out, because it does not count as tokens.
func (t *talk) estimate(history, add []model.Message, caching bool) spec.Budget {
	input := tokensOf(add)
	if last := lastReply(history); caching && last >= 0 {
		input += tokensOf(history[last:])
	} else {
		input += tokensOf(t.opening) + tokensOf(toolList(t.allowed)) + tokensOf(firstMessage(t.Conversation)) + tokensOf(history)
	}
	var output int64
	for i, seen := len(history)-1, 0; i >= 0 && seen < 3; i-- {
		if history[i].Role == "assistant" {
			output = max(output, tokensOf(history[i]))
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
	if out, err := t.prepare(); out != nil || err != nil { // the call was made before a restart
		if out, stopped := out.(called); stopped {
			return acted{talk: t, call: call, silent: true, pause: out.pause, why: out.why}, err
		}
		return out, err
	}
	r := acted{talk: t, call: call, result: model.ToolResult{CallID: call.ID}}
	i := slices.IndexFunc(t.allowed, func(b builtinTool) bool { return b.Name == call.Name })
	if i < 0 {
		r.denied = true
		r.result.Error, r.result.Text = "ToolDenied", fmt.Sprintf("you have no tool named %q. Your tools: %s", call.Name, toolNames(t.allowed))
		err := c.DenyTool(t.ctx, ref, t.UID, call, "ToolDenied", 0, resultMessage(r.result))
		r.pause = pauseReason(err)
		return r, unlessPaused(err)
	}
	if problem := checkArgs(t.allowed[i], call.Args); problem != "" {
		r.result.Error, r.result.Text = "ToolInvalidArguments", problem
		return r, c.CommitResult(t.ctx, ref, t.UID, resultMessage(r.result))
	}
	if v := t.judge(t.ctx, t.allowed[i], call.Args); v.denied {
		r.denied = true
		r.result.Error, r.result.Text = "ToolDenied", v.text
		err := c.DenyTool(t.ctx, ref, t.UID, call, "ToolDenied", v.rule, resultMessage(r.result))
		r.pause = pauseReason(err)
		return r, unlessPaused(err)
	}
	u := &use{c: c, ref: ref, conv: t.Conversation, call: call, agent: t.a.Assignment}
	run := t.allowed[i].Run
	if t.allowed[i].server != "" {
		run = func(ctx context.Context, u *use) (outcome, error) { return t.callServer(ctx, u, t.allowed[i]) }
	}
	out, err := run(t.ctx, u)
	r.consumed = u.consumed
	var e *control.Error
	switch {
	case err == nil:
		r.ended, r.rest, r.pending, r.handedIn = out.Ends, out.Rest, out.Pending, out.HandedIn
		if u.kept != nil {
			r.result = *u.kept
		}
		return r, nil
	case errors.Is(err, errHalted):
		r.silent = true // the call is made again when the agent goes on
		return r, nil
	case pauseReason(err) != "":
		r.pause = pauseReason(err)
		return r, nil
	case t.allowed[i].server != "" && secretTrouble(err):
		errors.As(err, &e)
		r.pause, r.why = e.Code, control.Halt{Message: e.Message}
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
		err = c.DenyTool(t.ctx, ref, t.UID, call, e.Code, 0, resultMessage(r.result))
	} else {
		err = c.CommitResult(t.ctx, ref, t.UID, resultMessage(r.result))
	}
	r.pause = pauseReason(err)
	return r, unlessPaused(err)
}

func resultMessage(r model.ToolResult) model.Message {
	return model.Message{Role: "tool", ToolResults: []model.ToolResult{r}}
}
