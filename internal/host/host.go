// Package host runs agents: one actor for each, beside an engine that decides
// its next step. All durable work goes through Control.
package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	"specter.dev/specter/internal/actor"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/engine"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/mcp"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// Control is all that a host may ask of the control plane.
type Control interface {
	Changed() <-chan struct{}
	Wanted(ctx context.Context) ([]control.Wanted, error)
	Agent(ctx context.Context, agentUID string) (control.AgentStatus, error)
	StartAgent(ctx context.Context, agentUID string) (control.Assignment, error)
	SetAgentState(ctx context.Context, ref control.AgentRef, state, reason string, why ...control.Halt) error
	RecoverReservations(ctx context.Context, agentUID string) error

	Work(ctx context.Context, ref control.AgentRef) (control.Work, error)
	FetchKey(ctx context.Context, ref control.AgentRef) (model.Key, int64, error)
	Turns(ctx context.Context, conversation string) ([]model.Message, error)
	ImageBytes(ctx context.Context, ref control.AgentRef, hash string) ([]byte, error)
	Reserve(ctx context.Context, ref control.AgentRef, conversation string, estimate spec.Budget) (control.Reservation, error)
	CommitReply(ctx context.Context, ref control.AgentRef, reservation string, appended []model.Message, read []string, reply model.Message, u *model.Usage, active time.Duration) (control.Committed, error)
	CommitSummary(ctx context.Context, ref control.AgentRef, reservation, summary string, u *model.Usage, active time.Duration) (model.Message, error)
	CommitFailure(ctx context.Context, ref control.AgentRef, reservation string, lost bool, active time.Duration) error
	CommitResult(ctx context.Context, ref control.AgentRef, conversation string, m model.Message) error
	FinishTask(ctx context.Context, ref control.AgentRef, conversation string, r control.Result, record ...model.Message) error
	DropRaw(ctx context.Context, ref control.AgentRef, conversation string) error
	StopTask(ctx context.Context, ref control.AgentRef, conversation, reason string, shown []string, note ...string) error
	SetAgentMessage(ctx context.Context, ref control.AgentRef, message string) error
	BlockTask(ctx context.Context, ref control.AgentRef, conversation, reason string, over *control.Limit, record ...model.Message) error
	CreateTask(ctx context.Context, ref control.AgentRef, conversation string, n control.NewTask, record ...model.Message) error
	DecideReview(ctx context.Context, ref control.AgentRef, conversation string, approve bool, reasons string, record ...model.Message) error
	CancelTask(ctx context.Context, ref control.AgentRef, conversation, name string, record ...model.Message) error
	ResumeAgentAs(ctx context.Context, ref control.AgentRef, conversation, agent string, record ...model.Message) error
	TaskStatus(ctx context.Context, ref control.AgentRef, conversation string) ([]control.Task, error)
	SendMessage(ctx context.Context, ref control.AgentRef, conversation string, m control.Outgoing, record control.Record) (control.Accepted, error)
	Reply(ctx context.Context, ref control.AgentRef, conversation string, number int64, m control.Outgoing, decline bool, record control.Record) error
	Answers(ctx context.Context, ref control.AgentRef, conversation string, numbers []int64, record func([]control.Answer) model.Message) (done bool, err error)
	SetTimer(ctx context.Context, ref control.AgentRef, conversation string, after time.Duration, note string, record ...model.Message) error
	Contacts(ctx context.Context, agentUID, query string) (control.ContactList, error)

	CommitFiles(ctx context.Context, ref control.AgentRef, conversation, workspace string, changes []control.FileChange, message string, record func(commit string, files []gitrepo.File) model.Message) error
	ReadFile(ctx context.Context, ref control.AgentRef, conversation, workspace, path, commit string, line, lines int) (control.FileText, error)
	ListFiles(ctx context.Context, ref control.AgentRef, conversation, workspace, path, commit string) ([]gitrepo.File, bool, error)
	SearchFiles(ctx context.Context, ref control.AgentRef, conversation, workspace, text string, regex bool, path string) ([]gitrepo.Match, bool, error)
	FileHistory(ctx context.Context, ref control.AgentRef, conversation, workspace, path string) ([]gitrepo.Entry, error)
	FileDiff(ctx context.Context, ref control.AgentRef, conversation, workspace, from, to, path string) (string, bool, error)
	PutArtifact(ctx context.Context, ref control.AgentRef, conversation, workspace, name, typ string, content io.Reader, record func(control.Artifact) model.Message) error
	ReadArtifact(ctx context.Context, ref control.AgentRef, conversation, workspace, id string, line, lines int) (control.ArtifactText, error)
	AppendRecord(ctx context.Context, ref control.AgentRef, conversation, workspace, collection string, data json.RawMessage, record func(control.StoredRecord) model.Message) error
	QueryRecords(ctx context.Context, ref control.AgentRef, conversation, workspace string, q control.Query) ([]control.StoredRecord, bool, error)
	UpdateRecord(ctx context.Context, ref control.AgentRef, conversation, workspace, id string, revision int, set map[string]any, record func(control.StoredRecord) model.Message) error
	DeleteRecord(ctx context.Context, ref control.AgentRef, conversation, workspace, id string, revision int, record ...model.Message) error
	ClaimWork(ctx context.Context, ref control.AgentRef, conversation, workspace string, names []string, record func([]control.WorkItem) model.Message) error
	FinishWork(ctx context.Context, ref control.AgentRef, conversation, workspace string, done []control.Finished, record ...model.Message) error
	ReleaseWork(ctx context.Context, ref control.AgentRef, conversation, workspace string, names []string, record ...model.Message) error
	ListWork(ctx context.Context, ref control.AgentRef, conversation, workspace, prefix, state string) ([]control.WorkItem, bool, error)

	StoreArtifact(ctx context.Context, ref control.AgentRef, conversation, workspace, name, typ string, content io.Reader) (control.Artifact, error)

	ToolDefinitions(ctx context.Context, ref control.AgentRef, conversation string) (map[string][]control.Definition, error)
	SawTools(ctx context.Context, ref control.AgentRef, server string, all []mcp.Definition) (changed []string, err error)
	PinImage(ctx context.Context, ref control.AgentRef, server, digest string) (string, error)
	FetchServerSecrets(ctx context.Context, ref control.AgentRef, server string) (map[spec.SecretRef]model.Key, int64, error)
	PendingTool(ctx context.Context, ref control.AgentRef, conversation, callID string) (bool, error)
	StartTool(ctx context.Context, ref control.AgentRef, conversation string, call model.ToolCall, server, tool string) (control.Started, error)
	FinishTool(ctx context.Context, ref control.AgentRef, conversation, callID string, f control.Finish, record model.Message) error
	Clean(ctx context.Context, ref control.AgentRef, text string) (string, error)
	DenyTool(ctx context.Context, ref control.AgentRef, conversation string, call model.ToolCall, code string, rule int, record ...model.Message) error
}

type Options struct {
	Control   Control
	Providers func(spec.ModelEndpoint) (model.Provider, error) // for one start of an agent
	System    actor.System
	Servers   Starter                   // nil: tool servers cannot be used
	NewEngine func() engine.Engine      // default: the built-in engine
	Backoff   func(n int) time.Duration // wait before the nth retry in a row; default 1s doubling to 1m
	Interval  time.Duration             // between checks for work; default 500ms
	Log       *slog.Logger
	Patience  time.Duration // how long temporary trouble is retried; default 1h, or 10m if somebody may help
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
		changed := h.Control.Changed() // before looking, so that nothing is missed
		if err := h.Sync(ctx); err != nil && ctx.Err() == nil {
			h.Log.Error("cannot reach the control plane; will retry", "error", err)
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-h.wake:
		case <-changed:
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
	all, err := h.Control.Wanted(ctx)
	if err != nil {
		return err
	}
	wanted := map[string]bool{}
	var failed error // one agent's trouble does not hold up the others
	for _, a := range all {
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
				failed = errors.Join(failed, fmt.Errorf("%s: %w", a.Address, err))
				continue
			}
			h.mu.Lock()
			e.failing, e.crashes, e.notBefore = nil, nil, time.Time{}
			h.mu.Unlock()
		case live != nil && a.State == "Pending" && a.Epoch == live.ref.Epoch:
			live.post(stop{}) // paused and resumed before the host noticed: start it afresh
		case live != nil:
			if a.Mark != live.mark {
				live.mark = a.Mark
				live.post(look{})
			}
		case wait <= 0:
			if err := h.start(ctx, a, e); err != nil {
				failed = errors.Join(failed, fmt.Errorf("%s: %w", a.Address, err))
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
			failed = errors.Join(failed, err)
			continue
		}
		if err != nil || s.State == "Stopped" {
			a.cancel() // its run has ended, so nobody needs the step in hand
		}
		a.post(stop{})
	}
	return failed
}

func (h *Host) start(ctx context.Context, w control.Wanted, e *entry) error {
	a, err := h.Control.StartAgent(ctx, w.AgentUID)
	if code := control.Code(err); code == "NotRunnable" || code == "NotFound" {
		return nil
	}
	if err != nil {
		return err
	}
	// From here, no earlier start of this agent can change anything.
	if err := h.Control.RecoverReservations(ctx, w.AgentUID); err != nil {
		return err
	}
	provider, err := h.Providers(a.Endpoint)
	if err != nil {
		return err
	}
	ag := newAgent(h, a, provider)
	ag.mark = w.Mark // it looks for work once it is running, which is later than this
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
