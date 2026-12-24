package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"specter.dev/specter/internal/actor"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/engine"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// errStopped ends an actor on purpose, so it is not a crash.
var errStopped = errors.New("stopped")

const (
	retryFor        = 10 * time.Minute // for temporary model errors
	refusalsAMinute = 30
)

// agent is one start of an agent. Handle runs in the actor and only updates
// this state. Slow work runs in goroutines that post their result back.
type agent struct {
	control.Assignment
	h       *Host
	ref     control.AgentRef
	self    actor.Ref
	ctx     context.Context
	cancel  context.CancelFunc
	engine  chan engine.ToEngine
	halt    chan struct{} // closed when stopping, to end waits between retries
	opening string

	// Used only in Handle, and by the one operation in progress.
	history  []model.Message
	caching  bool // the provider reported cached input last time
	calling  bool
	acting   bool
	tools    []engine.ToolCall
	refusals []time.Time
	stopping bool
}

// Messages an agent's actor receives.
type (
	begin      struct{}
	stop       struct{}
	fromEngine struct{ m engine.FromEngine }
	crashed    struct{ err error }
	called     struct { // a model call ended
		added  []model.Message
		reply  model.Message
		cached bool
		pause  string // the reason to pause, or empty
		over   []control.Limit
	}
	acted struct { // a tool call ended
		result model.ToolResult
		ended  bool
		denied bool
		pause  string
	}
)

func newAgent(h *Host, a control.Assignment, history []model.Message) *agent {
	ctx, cancel := context.WithCancel(context.Background())
	return &agent{Assignment: a, h: h, ref: control.AgentRef{UID: a.AgentUID, Epoch: a.Epoch}, ctx: ctx, cancel: cancel,
		engine: make(chan engine.ToEngine, 1000), halt: make(chan struct{}), opening: Opening(a), history: history}
}

// post sends the actor a message. A full mailbox is waited for, and an ended
// actor no longer needs it.
func (a *agent) post(m any) {
	for errors.Is(a.h.System.Send(a.self, m), actor.ErrFull) {
		select {
		case <-a.ctx.Done():
			return
		case <-time.After(10 * time.Millisecond):
		}
	}
}

// do runs work outside the actor. A panic there crashes the agent, not the host.
func (a *agent) do(work func() (any, error)) {
	go func() {
		defer func() {
			if p := recover(); p != nil {
				a.post(crashed{fmt.Errorf("panic: %v", p)})
			}
		}()
		m, err := work()
		if err != nil {
			m = crashed{err}
		}
		a.post(m)
	}()
}

// Send and Recv are the engine's side of the conversation.
func (a *agent) Send(ctx context.Context, m engine.FromEngine) error {
	a.post(fromEngine{m})
	return ctx.Err()
}

func (a *agent) Recv(ctx context.Context) (engine.ToEngine, error) {
	select {
	case m := <-a.engine:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *agent) tell(m engine.ToEngine) error {
	select {
	case a.engine <- m:
		return nil
	default:
		return errors.New("the engine has stopped reading its messages")
	}
}

func (a *agent) Handle(msg any) error {
	switch m := msg.(type) {
	case begin:
		a.do(func() (any, error) {
			if err := a.h.NewEngine().Run(a.ctx, a); err != nil {
				return nil, fmt.Errorf("engine: %w", err)
			}
			return nil, errors.New("the engine ended by itself")
		})
	case crashed:
		if a.ctx.Err() != nil || errors.Is(m.err, errStopped) || control.Code(m.err) == "StaleEpoch" || control.Code(m.err) == "NotFound" {
			return errStopped // replaced, or its run is gone
		}
		return m.err
	case stop:
		if !a.stopping {
			a.stopping = true
			close(a.halt)
		}
	case fromEngine:
		if err := a.request(m.m); err != nil {
			return err
		}
	case called:
		a.calling = false
		a.history = append(a.history, m.added...)
		if m.pause != "" {
			return a.pause(m.pause, m.over...)
		}
		a.history = append(a.history, m.reply)
		a.caching = m.cached
		if err := a.tell(engine.ModelResult{Task: a.Task.UID, Reply: m.reply}); err != nil {
			return err
		}
	case acted:
		a.acting = false
		if m.pause != "" {
			return a.pause(m.pause)
		}
		a.history = append(a.history, resultMessage(m.result))
		if m.ended {
			return errStopped
		}
		if m.denied && a.refused() {
			return a.pause("TooManyRefusals")
		}
		if err := a.tell(engine.ToolResult{Task: a.Task.UID, Result: m.result}); err != nil {
			return err
		}
	case paused:
		return errStopped
	}
	return a.next()
}

type paused struct{}

// pause records why the agent stops, then ends it.
func (a *agent) pause(reason string, over ...control.Limit) error {
	a.stopping, a.acting = true, true // nothing else may start
	a.do(func() (any, error) {
		err := a.h.Control.SetAgentState(a.ctx, a.ref, "Paused", reason, over...)
		if p := pauseReason(err); p != "" {
			err = a.h.Control.SetAgentState(a.ctx, a.ref, "Paused", p)
		}
		return paused{}, err
	})
	return nil
}

func (a *agent) refused() bool {
	now := time.Now()
	recent := a.refusals[:0]
	for _, t := range a.refusals {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	a.refusals = append(recent, now)
	return len(a.refusals) >= refusalsAMinute
}

// request handles what the engine asks for. Asking for something out of turn
// is a fault in the engine.
func (a *agent) request(m engine.FromEngine) error {
	switch m := m.(type) {
	case engine.Hello:
		if m.Protocol != engine.Protocol {
			return fmt.Errorf("the engine speaks protocol %d, not %d", m.Protocol, engine.Protocol)
		}
		if err := a.tell(engine.Welcome{Address: a.Address, Epoch: a.Epoch}); err != nil {
			return err
		}
		return a.tell(engine.TaskAssigned{Task: a.Task.UID, History: append([]model.Message{}, a.history...)})
	case engine.ModelCall:
		if m.Task != a.Task.UID || a.calling || a.acting || len(a.tools) > 0 {
			return errors.New("the engine asked for a model call out of turn")
		}
		if a.stopping {
			return nil
		}
		a.calling = true
		a.do(func() (any, error) { return a.callModel(m.Append) })
	case engine.ToolCall:
		if m.Task != a.Task.UID || a.calling {
			return errors.New("the engine asked for a tool call out of turn")
		}
		a.tools = append(a.tools, m)
	case engine.TaskUpdate:
		if m.Task != a.Task.UID || m.State != "Blocked" {
			return fmt.Errorf("the engine sent an unknown task state %q", m.State)
		}
		a.acting = true
		a.do(func() (any, error) {
			err := a.h.Control.BlockTask(a.ctx, a.ref, a.Task.UID, m.Reason)
			if p := pauseReason(err); p != "" {
				return acted{pause: p}, nil
			}
			return acted{ended: true}, err
		})
	}
	return nil
}

// next starts the next tool call, or ends an agent that is stopping and has
// nothing in progress.
func (a *agent) next() error {
	if a.calling || a.acting {
		return nil
	}
	if a.stopping {
		return errStopped
	}
	if len(a.tools) > 0 {
		c := a.tools[0].Call
		a.tools = a.tools[1:]
		a.acting = true
		a.do(func() (any, error) { return a.callTool(c) })
	}
	return nil
}

func pauseReason(err error) string {
	if control.Code(err) == "AuditUnavailable" {
		return "AuditUnavailable"
	}
	return ""
}

// callModel makes one step of the conversation: reserve, call, commit.
func (a *agent) callModel(add []model.Message) (any, error) {
	give := func(reason string) (any, error) { return called{pause: reason}, nil }
	c := a.h.Control
	for start, n := time.Now(), 1; ; n++ {
		r, err := c.Reserve(a.ctx, a.ref, a.Task.UID, a.estimate(add))
		if err != nil {
			return nil, err
		}
		if r.Over != nil {
			a.h.Log.Warn("budget reached", "agent", a.Address, "limit", *r.Over)
			return called{pause: "BudgetExceeded", over: []control.Limit{*r.Over}}, nil
		}
		add := append([]model.Message{}, add...)
		for _, l := range r.Near {
			if !a.warned(l) {
				add = append(add, warning(l))
			}
		}
		req := model.Request{Model: a.Role.Model.Name, Effort: a.Role.Model.Effort, System: a.opening, Tools: toolList(),
			Messages: append(append([]model.Message{taskMessage(a.Task)}, a.history...), add...)}
		began := time.Now()
		reply, usage, err := a.h.Provider.Call(a.ctx, req)
		active := time.Since(began)
		if err == nil {
			reply.Role = "assistant"
			err := c.CommitReply(a.ctx, a.ref, r.ID, add, reply, usage, active)
			return called{added: add, reply: reply, cached: usage != nil && usage.CachedTokens > 0}, err
		}
		if a.ctx.Err() != nil {
			return nil, a.ctx.Err() // the reservation is settled as an estimate when the agent has ended
		}
		if err := c.CommitFailure(a.ctx, a.ref, r.ID, errors.Is(err, context.DeadlineExceeded), active); err != nil {
			return nil, err
		}
		var temporary *model.TemporaryError
		if !errors.As(err, &temporary) || time.Since(start) > retryFor {
			a.h.Log.Error("model call failed", "agent", a.Address, "error", err)
			return give("ModelError")
		}
		select {
		case <-time.After(max(temporary.After, a.h.Backoff(n))):
		case <-a.halt:
			return nil, errStopped // the run is paused, or was for a moment
		case <-a.ctx.Done():
			return nil, a.ctx.Err()
		}
	}
}

func (a *agent) warned(l control.Limit) bool {
	for _, m := range a.history {
		if m.Role == "user" && strings.HasPrefix(m.Text, warningPrefix(l)) {
			return true
		}
	}
	return false
}

// estimate guesses the next call's use, at 4 bytes a token. Input the provider
// has cached is left out, because it does not count as tokens.
func (a *agent) estimate(add []model.Message) spec.Budget {
	size := func(m any) int64 { b, _ := json.Marshal(m); return int64(len(b)) / 4 }
	last := len(a.history) - 1
	for last >= 0 && a.history[last].Role != "assistant" {
		last--
	}
	input := size(add)
	if a.caching && last >= 0 {
		input += size(a.history[last:])
	} else {
		input += size(a.opening) + size(toolList()) + size(taskMessage(a.Task)) + size(a.history)
	}
	var output int64
	for i, seen := len(a.history)-1, 0; i >= 0 && seen < 3; i-- {
		if a.history[i].Role == "assistant" {
			output = max(output, size(a.history[i]))
			seen++
		}
	}
	if output == 0 {
		output = 1024
	}
	return spec.Budget{Tokens: input + output, Turns: 1}
}

// callTool checks and runs one tool call, and stores its result.
func (a *agent) callTool(call model.ToolCall) (any, error) {
	c := a.h.Control
	r := acted{result: model.ToolResult{CallID: call.ID}}
	refuse := func(code, text string) { r.result.Error, r.result.Text = code, text }

	var tool *builtinTool
	for i := range builtinTools {
		if builtinTools[i].Name == call.Name {
			tool = &builtinTools[i]
		}
	}
	if tool == nil {
		r.denied = true
		refuse("ToolDenied", fmt.Sprintf("you have no tool named %q. Your tools: %s", call.Name, toolNames()))
		if err := c.DenyTool(a.ctx, a.ref, a.Task.UID, call, "ToolDenied"); err != nil {
			return acted{pause: pauseReason(err)}, unlessPaused(err)
		}
	} else if problem := checkArgs(*tool, call.Args); problem != "" {
		refuse("ToolInvalidArguments", problem)
	} else {
		ok := model.ToolResult{CallID: call.ID, Text: tool.Success}
		err := tool.Run(a.ctx, c, a.ref, a.Task.UID, json.RawMessage(call.Args), resultMessage(ok))
		switch control.Code(err) {
		case "InvalidResult":
			refuse("ToolInvalidArguments", err.Error())
		case "TaskEnded":
			return acted{ended: true}, nil
		default:
			if err != nil {
				return acted{pause: pauseReason(err)}, unlessPaused(err)
			}
			return acted{result: ok, ended: tool.EndsTask}, nil
		}
	}
	return r, c.CommitResult(a.ctx, a.ref, a.Task.UID, resultMessage(r.result))
}

func resultMessage(r model.ToolResult) model.Message {
	return model.Message{Role: "tool", ToolResults: []model.ToolResult{r}}
}

func unlessPaused(err error) error {
	if pauseReason(err) != "" {
		return nil
	}
	return err
}
