package host

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"specter.dev/specter/internal/actor"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/engine"
	"specter.dev/specter/internal/model"
)

// errStopped ends an actor on purpose, so it is not a crash.
var errStopped = errors.New("stopped")

const (
	retryFor        = time.Hour // when a model or tool server has temporary trouble
	retryAttended   = 10 * time.Minute
	refusalsAMinute = 30
)

// agent is one start of an agent. Handle runs in the actor and only updates
// this state. Slow work runs in goroutines that post their result back.
type agent struct {
	control.Assignment
	h      *Host
	model  model.Provider
	key    keyring
	rules  []condition
	ref    control.AgentRef
	self   actor.Ref
	ctx    context.Context
	cancel context.CancelFunc
	engine chan engine.ToEngine
	halt   chan struct{} // closed when stopping, to end waits between retries
	mark   int64         // used only by the host's Sync

	// Used only in Handle.
	talks     map[string]*talk
	over      map[string]bool // conversations that ended, for looks that began before
	delivered map[string]bool // "conversation message" pairs that the engine has
	looking   bool
	lookAgain bool
	refusals  []time.Time
	pausing   bool
	stopping  bool
}

// Messages an agent's actor receives.
type (
	begin      struct{}
	look       struct{} // something may be new
	stop       struct{}
	paused     struct{}
	fromEngine struct{ m engine.FromEngine }
	crashed    struct {
		talk *talk // whose work failed, if any
		err  error
	}
	looked struct {
		work control.Work
		new  map[string][]model.Message // turns of conversations not seen before
	}
	called struct { // a model call ended
		talk     *talk
		history  []model.Message // with the reply
		edits    int64
		read     []string
		reply    model.Message
		reminder string
		cached   bool
		failed   bool   // there is no reply, and the conversation rests
		pause    string // the reason to pause the agent, or empty
		why      control.Halt
	}
	acted struct { // a tool call ended
		talk     *talk
		call     model.ToolCall
		result   model.ToolResult
		ended    bool // the conversation is over
		rest     bool
		pending  bool // there is no result yet; try again after the next change
		denied   bool
		consumed []string // messages that the result contains
		handedIn bool     // the result is under review
		silent   bool     // it was not a tool call, so the engine expects no result
		pause    string
		why      control.Halt
	}
)

// keyring keeps the key for an agent's model calls, in memory only.
type keyring struct {
	mu      sync.Mutex
	key     model.Key
	version int64
	have    bool
}

// keyFor returns the key for a call, and fetches it if secrets have changed.
func (a *agent) keyFor(ctx context.Context, version int64) (model.Key, error) {
	if a.Endpoint.Auth == nil {
		return model.Key{}, nil
	}
	k := &a.key
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.have && k.version >= version {
		return k.key, nil
	}
	key, version, err := a.h.Control.FetchKey(ctx, a.ref)
	if err != nil {
		return key, err
	}
	k.key, k.version, k.have = key, version, true
	return key, nil
}

func newAgent(h *Host, a control.Assignment, p model.Provider) *agent {
	ctx, cancel := context.WithCancel(context.Background())
	return &agent{Assignment: a, h: h, model: p, rules: conditions(a.Role.ToolRules), ref: control.AgentRef{UID: a.AgentUID, Epoch: a.Epoch}, ctx: ctx, cancel: cancel,
		engine: make(chan engine.ToEngine, 5000), halt: make(chan struct{}),
		talks: map[string]*talk{}, over: map[string]bool{}, delivered: map[string]bool{}}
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
func (a *agent) do(t *talk, work func() (any, error)) {
	go func() {
		defer func() {
			if p := recover(); p != nil {
				a.post(crashed{nil, fmt.Errorf("panic: %v", p)})
			}
		}()
		m, err := work()
		if err != nil {
			m = crashed{t, err}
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
	var err error
	switch m := msg.(type) {
	case begin:
		a.do(nil, func() (any, error) {
			if err := a.h.NewEngine().Run(a.ctx, a); err != nil {
				return nil, fmt.Errorf("engine: %w", err)
			}
			return nil, errors.New("the engine ended by itself")
		})
	case look:
		a.look()
	case looked:
		err = a.looked(m)
	case crashed:
		err = a.failed(m)
	case stop:
		a.stopSoon()
	case paused:
		a.stopSoon()
	case fromEngine:
		err = a.request(m.m)
	case called:
		err = a.called(m)
	case acted:
		err = a.acted(m)
	}
	if err != nil {
		return err
	}
	return a.next()
}

func (a *agent) stopSoon() {
	if !a.stopping {
		a.stopping = true
		close(a.halt)
	}
}

// failed tells an agent that must go from a conversation that did.
func (a *agent) failed(m crashed) error {
	code := control.Code(m.err)
	switch {
	case a.ctx.Err() != nil || code == "StaleEpoch" || code == "NotFound":
		return errStopped // replaced, or its run is gone
	case m.talk != nil && (m.talk.ctx.Err() != nil || code == "ConversationEnded"):
		return a.end(m.talk)
	}
	return m.err
}

// look fetches what is open and unread, one fetch at a time.
func (a *agent) look() {
	if a.looking {
		a.lookAgain = true
		return
	}
	a.looking = true
	known := map[string]bool{}
	for uid := range a.talks {
		known[uid] = true
	}
	a.do(nil, func() (any, error) {
		w, err := a.h.Control.Work(a.ctx, a.ref)
		if err != nil {
			return nil, err
		}
		l := looked{w, map[string][]model.Message{}}
		for _, c := range w.Conversations {
			if !known[c.UID] {
				if l.new[c.UID], err = a.h.Control.Turns(a.ctx, c.UID); err != nil {
					return nil, err
				}
			}
		}
		return l, nil
	})
}

func (a *agent) looked(m looked) error {
	a.looking = false
	open := map[string]control.Conversation{}
	unread := map[string][]engine.Deliver{} // by conversation, without what the engine has
	for _, u := range m.work.Unread {
		if !a.delivered[u.Conversation+" "+u.ID] {
			unread[u.Conversation] = append(unread[u.Conversation], engine.Deliver{Conversation: u.Conversation, ID: u.ID, Message: model.Message{Role: "user", Text: u.Text}})
		}
	}
	for _, c := range m.work.Conversations {
		open[c.UID] = c
		if turns, isNew := m.new[c.UID]; isNew && a.talks[c.UID] == nil && !a.over[c.UID] {
			a.talks[c.UID] = newTalk(a, c, turns)
			for _, u := range unread[c.UID] {
				a.delivered[c.UID+" "+u.ID] = true
			}
			if err := a.tell(engine.Opened{Conversation: c.UID, Kind: c.Kind, History: slices.Clone(turns), Resting: c.Resting, Reminder: c.Reminder, Unread: unread[c.UID]}); err != nil {
				return err
			}
			delete(unread, c.UID)
		}
	}
	for uid, t := range a.talks {
		if _, ok := open[uid]; !ok {
			if err := a.end(t); err != nil {
				return err
			}
			continue
		}
		t.see(open[uid])
		t.missed = t.acting
		if t.pending != nil { // what it waits for may have come
			t.tools, t.pending = append([]model.ToolCall{*t.pending}, t.tools...), nil
		}
	}
	for _, c := range m.work.Conversations {
		if a.talks[c.UID] == nil {
			continue
		}
		for _, u := range unread[c.UID] {
			a.delivered[c.UID+" "+u.ID] = true
			if err := a.tell(u); err != nil {
				return err
			}
		}
	}
	if a.lookAgain {
		a.lookAgain = false
		a.look()
	}
	return nil
}

// end forgets a conversation that is over, and stops its work.
func (a *agent) end(t *talk) error {
	if a.over[t.UID] {
		return nil
	}
	a.over[t.UID] = true
	t.cancel()
	delete(a.talks, t.UID)
	return a.tell(engine.Closed{Conversation: t.UID})
}

func (a *agent) called(m called) error {
	t := m.talk
	if a.over[t.UID] {
		return nil
	}
	t.calling = false
	if m.pause != "" {
		a.pause(m.pause, m.why)
		return nil
	}
	if m.failed {
		return a.tell(engine.ModelResult{Conversation: t.UID, Err: &engine.Error{Code: "Stopped"}})
	}
	t.history, t.edits = m.history, m.edits
	t.caching = m.cached
	if len(m.read) > 0 { // there may have been too many to deliver at once
		a.look()
	}
	return a.tell(engine.ModelResult{Conversation: t.UID, Reply: m.reply, Reminder: m.reminder})
}

func (a *agent) acted(m acted) error {
	t := m.talk
	if a.over[t.UID] {
		return nil
	}
	t.acting, t.blocking = false, false
	switch {
	case m.pause != "":
		a.pause(m.pause, m.why)
		return nil
	case m.pending:
		if t.missed {
			t.tools = append([]model.ToolCall{m.call}, t.tools...)
		} else {
			t.pending = &m.call
		}
		return nil
	case m.ended:
		return a.end(t)
	case m.silent:
		return nil
	}
	if m.handedIn && t.round == t.began { // otherwise a look has seen it already
		t.round++
		t.inReview = true
	}
	t.history = append(t.history, resultMessage(m.result))
	for _, id := range m.consumed {
		t.taken[id] = true
	}
	if m.denied && a.refused() {
		a.pause("TooManyRefusals")
		return nil
	}
	return a.tell(engine.ToolResult{Conversation: t.UID, Result: m.result, Rest: m.rest})
}

// pause records why the agent stops, then lets its other conversations finish
// their step.
func (a *agent) pause(reason string, why ...control.Halt) {
	if a.pausing || a.stopping {
		return
	}
	a.pausing = true // nothing else may start
	a.do(nil, func() (any, error) {
		err := a.h.Control.SetAgentState(a.ctx, a.ref, "Paused", reason, why...)
		if p := pauseReason(err); p != "" {
			err = a.h.Control.SetAgentState(a.ctx, a.ref, "Paused", p)
		}
		return paused{}, err
	})
}

// patience is how long temporary trouble is retried before the work fails, or
// waits for a person.
func (a *agent) patience() time.Duration {
	switch {
	case a.h.Patience > 0:
		return a.h.Patience
	case a.Run.Interactive:
		return retryAttended
	}
	return retryFor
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
// is a fault in the engine, unless the conversation has just ended.
func (a *agent) request(m engine.FromEngine) error {
	find := func(uid string) (*talk, error) {
		if t := a.talks[uid]; t != nil || a.over[uid] {
			return t, nil
		}
		return nil, fmt.Errorf("the engine named an unknown conversation %q", uid)
	}
	switch m := m.(type) {
	case engine.Hello:
		if m.Protocol != engine.Protocol {
			return fmt.Errorf("the engine speaks protocol %d, not %d", m.Protocol, engine.Protocol)
		}
		if err := a.tell(engine.Welcome{Address: a.Address, Epoch: a.Epoch}); err != nil {
			return err
		}
		a.look()
	case engine.ModelCall:
		t, err := find(m.Conversation)
		if t == nil {
			return err
		}
		// While a block is stored, something new may arrive. The call then waits.
		if t.busy() && !(t.blocking && t.next == nil) || t.pending != nil {
			return errors.New("the engine asked for a model call out of turn")
		}
		if len(m.Append) < len(m.Read) {
			return errors.New("the engine read messages without adding them")
		}
		// An answer may have been delivered just before a tool call returned it.
		for i := len(m.Read) - 1; i >= 0; i-- {
			if t.taken[m.Read[i]] {
				m.Append, m.Read = slices.Delete(slices.Clone(m.Append), i, i+1), slices.Delete(slices.Clone(m.Read), i, i+1)
			}
		}
		t.next = &m
	case engine.ToolCall:
		t, err := find(m.Conversation)
		if t == nil {
			return err
		}
		if t.calling || t.next != nil {
			return errors.New("the engine asked for a tool call out of turn")
		}
		t.tools = append(t.tools, m.Call)
	case engine.TaskUpdate:
		t, err := find(m.Conversation)
		if t == nil {
			return err
		}
		if m.State != "Blocked" {
			return fmt.Errorf("the engine sent an unknown task state %q", m.State)
		}
		if t.busy() || t.pending != nil {
			return errors.New("the engine blocked a task out of turn")
		}
		t.acting, t.blocking = true, true
		a.do(t, func() (any, error) { return t.block(m.Reason, nil) })
	}
	return nil
}

// next starts what each conversation has to do next, or ends an agent that is
// stopping and has nothing in progress.
func (a *agent) next() error {
	if a.stopping {
		for _, t := range a.talks {
			if t.calling || t.acting {
				return nil
			}
		}
		return errStopped
	}
	if a.pausing {
		return nil
	}
	for _, t := range a.talks {
		switch {
		case t.calling || t.acting:
		case t.next != nil && !t.inReview:
			m := *t.next
			t.calling, t.next = true, nil
			tasks := a.taskSummary()
			a.do(t, func() (any, error) { return t.callModel(m, tasks) })
		case len(t.tools) > 0 && t.pending == nil:
			c := t.tools[0]
			t.tools = t.tools[1:]
			t.acting, t.missed, t.began = true, false, t.round
			a.do(t, func() (any, error) { return t.callTool(c) })
		}
	}
	return nil
}

const tasksPrefix = "Your current tasks: "

// taskSummary names the agent's tasks, for its general conversation.
func (a *agent) taskSummary() string {
	var names []string
	for _, t := range a.talks {
		if t.Kind == "task" {
			names = append(names, t.Task.Name)
		}
	}
	if len(names) == 0 {
		return tasksPrefix + "none."
	}
	slices.Sort(names)
	return tasksPrefix + strings.Join(names, ", ") + "."
}

func pauseReason(err error) string {
	if control.Code(err) == "AuditUnavailable" {
		return "AuditUnavailable"
	}
	return ""
}

func unlessPaused(err error) error {
	if pauseReason(err) != "" {
		return nil
	}
	return err
}
