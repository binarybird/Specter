package host

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// steps gives prepared outcomes in order, whatever the request.
type steps struct {
	mu     sync.Mutex
	list   []step
	before func(n int) // runs during the nth call
	n      int
}

type step struct {
	reply model.Message
	usage *model.Usage
	err   error
}

func (s *steps) Call(context.Context, model.Request) (model.Message, *model.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.list) == 0 {
		return model.Message{}, nil, errors.New("no more steps")
	}
	if s.before != nil {
		s.before(s.n)
	}
	s.n++
	next := s.list[0]
	s.list = s.list[1:]
	return next.reply, next.usage, next.err
}

func startSteps(t *testing.T, list ...step) *rig {
	t.Helper()
	return startStepsWith(t, nil, list...)
}

// startStepsWith sets what happens during calls before any is made.
func startStepsWith(t *testing.T, before func(r *rig, n int), list ...step) *rig {
	t.Helper()
	var r *rig
	ready := make(chan struct{})
	r = startWith(t, done, "", func(o *Options) {
		o.Providers = func(spec.ModelEndpoint) (model.Provider, error) {
			<-ready
			return r.model, nil
		}
	})
	s := &steps{list: list}
	if before != nil {
		s.before = func(n int) { before(r, n) }
	}
	r.model.Provider = s
	close(ready)
	return r
}

func asks(calls ...model.ToolCall) step { return step{reply: model.Message{ToolCalls: calls}} }

var finish = asks(model.ToolCall{ID: "end", Name: "task_complete", Args: `{"text":"Done."}`})

func fails(kind model.FailureKind) step {
	return step{err: &model.Failure{Kind: kind, Message: "the provider said no", Err: errors.New("raw text")}}
}

func (r *rig) blocks(reason string) *control.RunStatus {
	r.Helper()
	return r.until("Blocked "+reason, func(s *control.RunStatus) bool { return root(s).Phase == "Blocked" && root(s).Reason == reason })
}

func TestCutReply(t *testing.T) {
	cut := "  - {text: half, cut: true, toolCalls: [{name: task_complete, args: {text: no}}]}\n"
	r := start(t, cut+done, nil)
	if s := r.succeeds(); root(s).Result.Text != "Done." {
		t.Errorf("%+v", root(s).Result)
	}
	ms := r.turns()
	if !ms[0].Cut || len(ms[0].ToolCalls) != 0 || !strings.Contains(ms[1].Text, "none of its tool calls ran") {
		t.Errorf("%+v", ms[:2])
	}

	t.Run("three", func(t *testing.T) {
		r := start(t, cut+"  - {text: half, cut: true, delay: 300ms}\n"+cut+done, nil)
		r.calls(2)
		r.host.kill(r.status().Agents[0].UID)
		s := r.blocks("ReplyTooLong")
		if len(r.turns()) != 5 || s.Agents[0].Epoch != 2 {
			t.Errorf("%+v", r.turns())
		}
		if err := r.ResumeTask(ctx, by("resume"), run1, "root", "Be brief."); err != nil {
			t.Fatal(err)
		}
		r.succeeds()
	})
}

func TestRefusedReply(t *testing.T) {
	r := start(t, "  - {error: refused}\n"+done, nil)
	s := r.blocks("ModelRefused")
	if len(r.model.requests()) != 1 || s.Agents[0].State != "Idle" {
		t.Errorf("%d calls, %+v", len(r.model.requests()), s.Agents[0])
	}
	if err := r.ResumeTask(ctx, by("resume"), run1, "root", "In other words."); err != nil {
		t.Fatal(err)
	}
	r.succeeds()
	reqs := r.model.requests()
	if last := reqs[len(reqs)-1].Messages; !strings.Contains(last[len(last)-1].Text, "In other words.") {
		t.Errorf("%+v", last)
	}
}

func TestRefusalStopsOneTask(t *testing.T) {
	r := start(t, "  - {match: Say hello, delay: 200ms, error: refused}\n  - {match: Second task, delay: 600ms, toolCalls: [{name: contacts}]}\n"+
		"  - {match: Second task, toolCalls: [{name: task_complete, args: {text: Two.}}]}\n", nil)
	r.calls(1)
	r.second()
	r.blocks("ModelRefused")
	r.until("the other task is done", func(*control.RunStatus) bool { return r.phase("extra") == "Succeeded" })
}

func TestRefusalWithoutTask(t *testing.T) {
	r := startSmall(t, leadAsks+"  - {match: You are r1/writer, error: refused}\n"+writerAnswers+leadEnds, "", nil)
	r.until("the writer is paused", func(s *control.RunStatus) bool {
		for _, a := range s.Agents {
			if a.State == "Paused" && a.Reason == "ModelRefused" && a.Message != "" {
				return true
			}
		}
		return false
	})
	if err := r.ResumeRun(ctx, by("resume"), run1); err != nil {
		t.Fatal(err)
	}
	r.endsWith("It is blue.")
}

func TestInputTooLong(t *testing.T) {
	r := start(t, "  - {error: tooLong}\n"+done, nil)
	r.blocks("ContextFull")
}

func TestPermanentFailureIsExplained(t *testing.T) {
	r := startSteps(t, fails(model.Permanent), finish)
	s := r.agentIs("Paused", "ModelError")
	if s.Agents[0].Message != "the provider said no" {
		t.Errorf("%+v", s.Agents[0])
	}
	if err := r.ResumeAgent(ctx, by("resume"), run1, "writer-0"); err != nil {
		t.Fatal(err)
	}
	if s := r.succeeds(); s.Agents[0].Message != "" {
		t.Errorf("%+v", s.Agents[0])
	}
}

func TestBadHistory(t *testing.T) {
	first := asks(model.ToolCall{ID: "1", Name: "contacts", Args: "{}"})
	first.reply.Raw = []byte(`{"signed":"thought"}`)
	r := startSteps(t, first, fails(model.BadHistory), finish)
	r.succeeds()
	reqs := r.model.requests()
	if len(reqs) != 3 || reqs[1].Messages[1].Raw == nil || reqs[2].Messages[1].Raw != nil {
		t.Errorf("%+v", reqs)
	}
	if ms := r.turns(); ms[0].Raw != nil || len(ms[0].ToolCalls) != 1 {
		t.Errorf("%+v", ms[0])
	}

	t.Run("twice", func(t *testing.T) {
		r := startSteps(t, fails(model.BadHistory), fails(model.BadHistory))
		r.agentIs("Paused", "ModelError")
		if n := len(r.model.requests()); n != 2 {
			t.Errorf("%d calls", n)
		}
	})
}

func TestToolCallIDs(t *testing.T) {
	look := func(id, query string) model.ToolCall {
		return model.ToolCall{ID: id, Name: "contacts", Args: `{"query":"` + query + `"}`}
	}
	raw := func(s step) step { s.reply.Raw = []byte(`{"x":1}`); return s }
	r := startSteps(t, raw(asks(look("", "a"), look("", "b"))), raw(asks(look("same", "a"), look("same", "b"))), raw(asks(look("same", "c"))), finish)
	r.succeeds()
	ms := r.turns()
	seen := map[string]bool{}
	var kept []bool
	for i, m := range ms {
		if m.Role != "assistant" {
			continue
		}
		kept = append(kept, m.Raw != nil)
		var got, want []string
		for _, c := range m.ToolCalls {
			if c.ID == "" || seen[c.ID] {
				t.Errorf("ID %q again", c.ID)
			}
			seen[c.ID] = true
			want = append(want, c.ID)
		}
		for _, next := range ms[i+1:] {
			if next.Role == "assistant" {
				break
			}
			for _, res := range next.ToolResults {
				got = append(got, res.CallID)
			}
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("results for %q, not %q", got, want)
		}
	}
	if !reflect.DeepEqual(kept, []bool{false, false, true, false}) {
		t.Errorf("raw parts kept: %v", kept)
	}
	calls := r.model.requests()[3].Messages
	if c := calls[len(calls)-2].ToolCalls[0]; c.WireID != "same" || c.ID == "same" {
		t.Errorf("%+v", c)
	}
}

func TestLostReplyIsCounted(t *testing.T) {
	lost, free := fails(model.Temporary), fails(model.Temporary)
	lost.err.(*model.Failure).Lost = true
	r := startSteps(t, lost, free, finish)
	r.succeeds()
	var estimated, tokens, turns int
	if err := r.pool.QueryRow(ctx, `SELECT count(*), sum(tokens) FROM ledger WHERE state = 'estimated' AND turns = 1`).Scan(&estimated, &tokens); err != nil {
		t.Fatal(err)
	}
	if err := r.pool.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE turns = 0 AND tokens = 0`).Scan(&turns); err != nil {
		t.Fatal(err)
	}
	if estimated != 2 || tokens == 0 || turns != 1 { // the last reply came without usage
		t.Errorf("%d estimated with %d tokens, %d free", estimated, tokens, turns)
	}
}

// Without people, a refusal in a general conversation ends only that.
func TestRefusalInGeneralTalk(t *testing.T) {
	team := alone + "  entrypoint: lead\n" + crew + "  communication: {allow: [{from: [lead], to: [writer], kinds: [ask], types: [text]}]}\n"
	r := startSmall(t, leadAsks+"  - {match: You are r1/writer, error: refused}\n"+
		"  - {match: [You are r1/lead-0, RecipientFailed], toolCalls: [{name: task_complete, args: {text: No answer.}}]}\n", team, nil)
	r.endsWith("No answer.")
	if n := r.count("agent.failed"); n != 0 {
		t.Errorf("%d agents failed", n)
	}
}

func TestPatience(t *testing.T) {
	for interactive, want := range map[bool]time.Duration{true: 10 * time.Minute, false: time.Hour} {
		a := &agent{h: &Host{}, Assignment: control.Assignment{Run: control.Run{Interactive: interactive}}}
		if got := a.patience(); got != want {
			t.Errorf("interactive %v: %s", interactive, got)
		}
	}
	for name, tt := range map[string]struct {
		script, phase string
		patience      time.Duration
	}{
		"it ends":     {strings.Repeat("  - {error: temporary}\n", 200), "Failed", 50 * time.Millisecond},
		"it recovers": {strings.Repeat("  - {error: temporary}\n", 3) + done, "Succeeded", time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			r := startSmall(t, tt.script, alone+"  entrypoint: lead\n"+crew, func(o *Options) { o.Patience = tt.patience })
			s := r.until(tt.phase, func(s *control.RunStatus) bool { return s.Phase == tt.phase })
			if tt.phase == "Failed" && root(s).Reason != "ModelError" {
				t.Errorf("root %+v", root(s))
			}
		})
	}
}
