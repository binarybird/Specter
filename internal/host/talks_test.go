package host

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"specter/api"
	"specter/internal/control"
	"specter/internal/model"
	"specter/internal/spec"
)

// second gives the run's agent another task, as a plan would.
func (r *rig) second() string {
	r.Helper()
	task, conversation := uuid.NewString(), uuid.NewString()
	for _, sql := range []string{
		`INSERT INTO tasks (uid, run_uid, agent_uid, name, member, phase, input, deadline, created_at)
			SELECT '` + task + `', run_uid, uid, 'extra', member, 'Running', '{"text": "Second task"}', now() + interval '1 hour', now() FROM agents`,
		`INSERT INTO conversations (uid, run_uid, agent_uid, kind, task_uid, created_at)
			SELECT '` + conversation + `', run_uid, uid, 'task', '` + task + `', now() FROM agents`,
		`UPDATE agents SET mark = mark + 1`,
	} {
		if _, err := r.pool.Exec(ctx, sql); err != nil {
			r.Fatal(err)
		}
	}
	return conversation
}

func (r *rig) phase(task string) (phase string) {
	r.Helper()
	if err := r.pool.QueryRow(ctx, `SELECT phase FROM tasks WHERE name = $1`, task).Scan(&phase); err != nil {
		r.Fatal(err)
	}
	return phase
}

func TestTwoConversationsAtOnce(t *testing.T) {
	r := start(t, "  - {match: Say hello, text: a, delay: 1500ms}\n  - {match: Second task, toolCalls: [{name: task_complete, args: {text: Two.}}]}\n"+
		"  - {match: Say hello, toolCalls: [{name: task_complete, args: {text: One.}}]}\n", nil)
	r.calls(1)
	r.second()
	r.until("the second is done during the first call", func(*control.RunStatus) bool { return r.phase("extra") == "Succeeded" })
	if n := len(r.turns()); n != 0 {
		t.Errorf("the first call had ended: %d turns", n)
	}
	if s := r.succeeds(); root(s).Result.Text != "One." {
		t.Errorf("result %+v", root(s).Result)
	}
}

func TestClosedStopsItsCallOnly(t *testing.T) {
	r := start(t, "  - {match: Say hello, text: a, delay: 200ms}\n  - {match: Second task, text: b, delay: 1h}\n"+
		"  - {match: Say hello, toolCalls: [{name: task_complete, args: {text: One.}}]}\n", nil)
	conversation := r.second()
	r.calls(2)
	if _, err := r.pool.Exec(ctx, `UPDATE conversations SET open = false WHERE uid = $1`, conversation); err != nil {
		t.Fatal(err)
	}
	if _, err := r.pool.Exec(ctx, `UPDATE agents SET mark = mark + 1`); err != nil {
		t.Fatal(err)
	}
	r.until("the call is settled", func(*control.RunStatus) bool {
		var state string
		r.pool.QueryRow(ctx, `SELECT state FROM ledger WHERE conversation_uid = $1`, conversation).Scan(&state)
		return state == "estimated"
	})
	if s := r.succeeds(); s.Agents[0].Epoch != 1 {
		t.Errorf("the agent restarted: %+v", s.Agents[0])
	}
}

// flaky fails or delays some calls to the control plane.
type flaky struct {
	*control.Control
	start func(uid string) error
	deny  func()
}

func (f flaky) StartAgent(ctx context.Context, uid string) (control.Assignment, error) {
	if f.start != nil {
		if err := f.start(uid); err != nil {
			return control.Assignment{}, err
		}
	}
	return f.Control.StartAgent(ctx, uid)
}

func (f flaky) DenyTool(ctx context.Context, ref control.AgentRef, conversation string, call model.ToolCall, code string, rule int, record ...model.Message) error {
	err := f.Control.DenyTool(ctx, ref, conversation, call, code, rule, record...)
	if f.deny != nil {
		f.deny()
	}
	return err
}

func TestDeniedOnceAfterCrash(t *testing.T) {
	var once sync.Once
	r := startWith(t, "  - {toolCalls: [{name: fly}]}\n"+done, "", func(o *Options) {
		o.Control = flaky{Control: o.Control.(*control.Control), deny: func() { once.Do(func() { panic("crash after the refusal") }) }}
	})
	s := r.succeeds()
	results := 0
	for _, m := range r.turns() {
		results += len(m.ToolResults)
	}
	if n := r.count("tool.denied"); n != 1 || results != 2 || s.Agents[0].Epoch != 2 {
		t.Errorf("%d tool.denied, %d results, epoch %d", n, results, s.Agents[0].Epoch)
	}
}

func TestOneBadAgent(t *testing.T) {
	var mu sync.Mutex
	bad := ""
	r := startWith(t, done, "", func(o *Options) {
		o.Control = flaky{Control: o.Control.(*control.Control), start: func(uid string) error {
			mu.Lock()
			defer mu.Unlock()
			if bad == "" {
				bad = uid // the first run's agent
			}
			if uid == bad {
				return errors.New("bad agent")
			}
			return nil
		}}
	})
	r.apply("apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r2}\nspec: {teamRef: solo, task: {input: {text: Say hello}}}\n")
	key := run1
	key.Name = "r2"
	r.until("the other run succeeds", func(*control.RunStatus) bool {
		s, err := r.Get(ctx, key)
		return err == nil && s.Status.(*control.RunStatus).Phase == "Succeeded"
	})
	if s := r.status(); s.Phase != "Running" {
		t.Errorf("status %+v", s)
	}
}

type safeBuffer struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *safeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func (b *safeBuffer) text() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.String()
}

func TestCancelIsNoCrash(t *testing.T) {
	var log safeBuffer
	r := startWith(t, strings.Repeat("  - {toolCalls: [{name: task_complete, args: {txt: x}}]}\n", 200), "{turns: 1000}", func(o *Options) {
		o.Log = slog.New(slog.NewTextHandler(&log, nil))
	})
	r.calls(3)
	if err := r.CancelRun(ctx, by("cancel"), run1); err != nil {
		t.Fatal(err)
	}
	r.until("stopped", func(*control.RunStatus) bool { return r.host.running() == 0 })
	time.Sleep(20 * time.Millisecond)
	if strings.Contains(log.text(), "crashed") {
		t.Error(log.text())
	}
}

// late reports a stored block only after something new has come.
type late struct {
	*control.Control
	once sync.Once
	then func()
}

func (l *late) BlockTask(ctx context.Context, ref control.AgentRef, conversation, reason string, over *control.Limit, record ...model.Message) error {
	err := l.Control.BlockTask(ctx, ref, conversation, reason, over, record...)
	l.once.Do(l.then)
	return err
}

func TestMessageWhileBlocking(t *testing.T) {
	r := startWith(t, "  - {text: Hm.}\n  - {text: Hm.}\n"+done, "", func(o *Options) {
		c := o.Control.(*control.Control)
		o.Control = &late{Control: c, then: func() {
			if err := c.ResumeTask(ctx, by("resume"), run1, "root", "Go on."); err != nil {
				t.Error(err)
			}
			time.Sleep(300 * time.Millisecond)
		}}
	})
	if a := r.succeeds().Agents[0]; a.Restarts != 0 || a.Epoch != 1 {
		t.Errorf("the agent crashed: %+v", a)
	}
}

// holding gives no reply until it is let go.
type holding struct {
	model.Provider
	let chan struct{}
}

func (h holding) Call(ctx context.Context, q model.Request) (model.Message, *model.Usage, error) {
	select {
	case <-h.let:
	case <-ctx.Done():
		return model.Message{}, nil, ctx.Err()
	}
	return h.Provider.Call(ctx, q)
}

// What the operator says is read, and no run waits for the operator because of it.
func TestOperatorMessageUnattended(t *testing.T) {
	let := make(chan struct{})
	r := startSmall(t, "  - {match: You are r1/lead-0, text: Thinking.}\n"+done+"  - {match: You are r1/writer-0, text: Noted.}\n", alone+"  entrypoint: lead\n"+crew, func(o *Options) {
		made := o.Providers
		o.Providers = func(e spec.ModelEndpoint) (model.Provider, error) {
			p, err := made(e)
			return holding{p, let}, err
		}
	})
	r.until("working", func(s *control.RunStatus) bool {
		return slices.ContainsFunc(s.Agents, func(a api.AgentStatus) bool { return a.Address == "r1/lead-0" && a.State == "Active" })
	})
	for _, agent := range []string{"lead-0", "writer-0"} { // one that works and one that is idle
		if _, err := r.MessageAgent(ctx, by("tell "+agent), run1, agent, "Anything new?"); err != nil {
			t.Fatal(err)
		}
	}
	close(let)
	r.succeeds()
	if q := r.asked("r1/lead-0"); !strings.Contains(textOf(q[len(q)-1]), "The operator says:\nAnything new?") {
		t.Errorf("it does not know: %s", textOf(q[len(q)-1]))
	}
}
