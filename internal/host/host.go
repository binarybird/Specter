// Package host runs agents: one actor for each, beside an engine that decides
// its next step. All durable work goes through Control.
package host

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"specter.dev/specter/internal/actor"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/engine"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// Control is all that a host may ask of the control plane.
type Control interface {
	Assignments(ctx context.Context) ([]control.Assignment, error)
	Agent(ctx context.Context, agentUID string) (control.AgentStatus, error)
	StartAgent(ctx context.Context, agentUID string) (control.Assignment, error)
	SetAgentState(ctx context.Context, ref control.AgentRef, state, reason string, over ...control.Limit) error
	RecoverReservations(ctx context.Context, agentUID string) error
	ExpireTasks(ctx context.Context, now time.Time) error

	Conversation(ctx context.Context, taskUID string) ([]model.Message, error)
	Reserve(ctx context.Context, ref control.AgentRef, taskUID string, estimate spec.Budget) (control.Reservation, error)
	CommitReply(ctx context.Context, ref control.AgentRef, reservation string, appended []model.Message, reply model.Message, u *model.Usage, active time.Duration) error
	CommitFailure(ctx context.Context, ref control.AgentRef, reservation string, lost bool, active time.Duration) error
	CommitResult(ctx context.Context, ref control.AgentRef, taskUID string, m model.Message) error
	FinishTask(ctx context.Context, ref control.AgentRef, taskUID string, r control.Result, record ...model.Message) error
	BlockTask(ctx context.Context, ref control.AgentRef, taskUID, reason string, record ...model.Message) error
	DenyTool(ctx context.Context, ref control.AgentRef, taskUID string, call model.ToolCall, code string) error
}

type Options struct {
	Control   Control
	Provider  model.Provider
	System    actor.System
	NewEngine func() engine.Engine      // default: the built-in engine
	Backoff   func(n int) time.Duration // wait before the nth retry in a row; default 1s doubling to 1m
	Interval  time.Duration             // between checks for work; default 500ms
	Log       *slog.Logger
}

func defaultBackoff(n int) time.Duration {
	return min(time.Second<<min(max(n-1, 0), 6), time.Minute)
}

type Host struct {
	Options
	wake chan struct{}

	mu     sync.Mutex
	agents map[string]*entry
}

// entry is what the host remembers about an agent between its starts.
type entry struct {
	live      *agent // nil when not running
	crashes   []time.Time
	notBefore time.Time
	failing   *control.AgentRef // over its crash limit, and not yet recorded as Failed
}

func New(o Options) *Host {
	if o.NewEngine == nil {
		o.NewEngine = engine.NewBuiltin
	}
	if o.Backoff == nil {
		o.Backoff = defaultBackoff
	}
	if o.Interval == 0 {
		o.Interval = 500 * time.Millisecond
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Host{Options: o, wake: make(chan struct{}, 1), agents: map[string]*entry{}}
}

// Wake makes Run look for work at once.
func (h *Host) Wake() {
	select {
	case h.wake <- struct{}{}:
	default:
	}
}

// Run keeps agents matching their assignments until ctx ends, then stops them.
func (h *Host) Run(ctx context.Context) error {
	tick := time.NewTicker(h.Interval)
	defer tick.Stop()
	for ctx.Err() == nil {
		if err := h.Sync(ctx); err != nil && ctx.Err() == nil {
			h.Log.Error("cannot reach the control plane; will retry", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-h.wake:
		}
	}
	h.mu.Lock()
	for _, e := range h.agents {
		if e.live != nil {
			e.live.cancel()
		}
	}
	h.mu.Unlock()
	stop, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return h.System.Stop(stop)
}

// Sync starts and stops agents to match their assignments. Only one Sync may
// run at a time.
func (h *Host) Sync(ctx context.Context) error {
	if err := h.Control.ExpireTasks(ctx, time.Now()); err != nil && control.Code(err) != "AuditUnavailable" {
		return err
	}
	assigned, err := h.Control.Assignments(ctx)
	if err != nil {
		return err
	}
	wanted := map[string]bool{}
	for _, a := range assigned {
		wanted[a.AgentUID] = true
		h.mu.Lock()
		e := h.agents[a.AgentUID]
		if e == nil {
			e = &entry{}
			h.agents[a.AgentUID] = e
		}
		live, failing, wait := e.live, e.failing, time.Until(e.notBefore)
		h.mu.Unlock()
		switch {
		case failing != nil:
			if err := h.Control.SetAgentState(ctx, *failing, "Failed", "CrashLimit"); err != nil && control.Code(err) != "StaleEpoch" {
				return err
			}
			h.mu.Lock()
			e.failing, e.crashes, e.notBefore = nil, nil, time.Time{}
			h.mu.Unlock()
		case live != nil:
			// Paused and resumed before the host noticed: start it afresh.
			if a.State == "Pending" && a.Epoch == live.ref.Epoch {
				live.post(stop{})
			}
		case wait <= 0:
			if err := h.start(ctx, a.AgentUID, e); err != nil {
				return err
			}
		}
	}
	h.mu.Lock()
	var unwanted []*agent
	for uid, e := range h.agents {
		if wanted[uid] {
			continue
		}
		if e.live != nil {
			unwanted = append(unwanted, e.live)
		} else if e.failing == nil {
			delete(h.agents, uid)
		}
	}
	h.mu.Unlock()
	for _, a := range unwanted {
		s, err := h.Control.Agent(ctx, a.ref.UID)
		if err != nil && control.Code(err) != "NotFound" {
			return err
		}
		if err != nil || s.State == "Stopped" {
			a.cancel() // its run has ended, so nobody needs the step in hand
		}
		a.post(stop{})
	}
	return nil
}

func (h *Host) start(ctx context.Context, uid string, e *entry) error {
	a, err := h.Control.StartAgent(ctx, uid)
	if code := control.Code(err); code == "NotRunnable" || code == "NotFound" {
		return nil
	}
	if err != nil {
		return err
	}
	// From here, no earlier start of this agent can change anything.
	if err := h.Control.RecoverReservations(ctx, uid); err != nil {
		return err
	}
	history, err := h.Control.Conversation(ctx, a.Task.UID)
	if err != nil {
		return err
	}
	ag := newAgent(h, a, history)
	ref, err := h.System.Start(a.Address, ag, func(reason error) { h.exited(ag, e, reason) })
	if err != nil {
		return err
	}
	ag.self = ref
	h.mu.Lock()
	e.live = ag
	h.mu.Unlock()
	ag.post(begin{})
	h.Log.Info("agent started", "agent", a.Address, "epoch", a.Epoch)
	return nil
}

func (h *Host) exited(a *agent, e *entry, reason error) {
	a.cancel()
	// A cancelled call may have left a reservation. A later start settles its own.
	if err := h.Control.RecoverReservations(context.Background(), a.ref.UID); err != nil {
		h.Log.Warn("cannot settle usage yet", "agent", a.Address, "error", err)
	}
	h.mu.Lock()
	e.live = nil
	if !errors.Is(reason, errStopped) {
		now := time.Now()
		window := time.Duration(a.Role.Restart.Window)
		recent := e.crashes[:0]
		for _, t := range e.crashes {
			if now.Sub(t) < window {
				recent = append(recent, t)
			}
		}
		e.crashes = append(recent, now)
		n := len(e.crashes)
		if n > a.Role.Restart.MaxRestarts {
			e.failing = &a.ref
		} else {
			e.notBefore = now.Add(h.Backoff(n))
			time.AfterFunc(h.Backoff(n), h.Wake)
		}
		h.Log.Error("agent crashed", "agent", a.Address, "epoch", a.ref.Epoch, "error", reason)
	}
	h.mu.Unlock()
	h.Wake()
}

// running counts live agents.
func (h *Host) running() (n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, e := range h.agents {
		if e.live != nil {
			n++
		}
	}
	return n
}

// kill crashes an agent, for tests.
func (h *Host) kill(uid string) {
	h.mu.Lock()
	a := h.agents[uid].live
	h.mu.Unlock()
	h.System.Kill(a.self)
}
