package host

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// The endpoint's window is 200,000 tokens and compactAt is 0.8, so a call that
// used this much is followed by a summary.
var full = &model.Usage{Tokens: 1000, CachedTokens: 160_000}

func peeks(id string, u *model.Usage) step {
	s := asks(model.ToolCall{ID: id, Name: "contacts", Args: "{}"})
	s.usage = u
	return s
}

func sums(text string) step {
	return step{reply: model.Message{Text: text}, usage: &model.Usage{Tokens: 500}}
}

func isSummaryCall(q model.Request) bool {
	return strings.HasPrefix(q.Messages[len(q.Messages)-1].Text, "This conversation is about to be shortened.")
}

func (r *rig) summaryCalls() (n int) {
	for _, q := range r.model.requests() {
		if isSummaryCall(q) {
			n++
		}
	}
	return n
}

func TestSummary(t *testing.T) {
	big := peeks("1", full)
	big.reply.Raw, big.reply.Reasoning = []byte(`{"signed":"thought"}`), "because"
	r := startSteps(t, big, sums("I looked around."), peeks("1", nil), finish)
	s := r.succeeds()
	q := r.model.requests()
	if len(q) != 4 || !isSummaryCall(q[1]) || r.summaryCalls() != 1 {
		t.Fatalf("%d calls, %d for a summary", len(q), r.summaryCalls())
	}
	// The summary call extends the call before it, so that cached input is used.
	if q[1].System != q[0].System || len(q[1].Tools) != len(q[0].Tools) || q[1].Messages[0].Text != q[0].Messages[0].Text || q[1].Messages[1].Raw == nil {
		t.Errorf("%+v", q[1].Messages)
	}
	after := q[2].Messages
	if len(after) != 2 || after[0].Text != q[0].Messages[0].Text || !after[1].Summary || after[1].Role != "user" ||
		after[1].Text != "Earlier messages were replaced by this summary, which you wrote:\n\nI looked around." {
		t.Errorf("%+v", after)
	}
	// A call ID from before the summary is taken, although the view does not show it.
	if c := q[3].Messages[2].ToolCalls[0]; c.ID == "1" || c.WireID != "1" {
		t.Errorf("%+v", c)
	}
	if s.Used.Turns != 3 || r.number(`SELECT count(*) FROM ledger`) != 4 || r.number(`SELECT sum(tokens) FROM ledger WHERE state = 'actual'`) != 1500 {
		t.Errorf("used %+v", s.Used)
	}
	all, err := r.Transcripts(ctx, by("read"), run1, "writer-0")
	if err != nil || len(all[0].Turns) != 7 || !all[0].Turns[2].Summary {
		t.Errorf("%+v %v", all, err)
	}
}

func TestSummaryLeavesNoThinking(t *testing.T) {
	big := peeks("1", full)
	big.reply.Raw, big.reply.Reasoning = []byte(`{"signed":"thought"}`), "because"
	r := startSteps(t, big, sums("S."), peeks("2", nil), finish)
	r.succeeds()
	q := r.model.requests()
	if len(q) != 4 || q[1].Messages[1].Reasoning != "because" {
		t.Fatalf("%d calls", len(q))
	}
	for _, m := range slices.Concat(q[2].Messages, q[3].Messages) {
		if strings.Contains(string(m.Raw), "signed") || m.Reasoning != "" {
			t.Errorf("sent again: %+v", m)
		}
	}
}

func TestSummaryKeepsWhatIsNew(t *testing.T) {
	r := startSteps(t, peeks("1", full), sums("Short."), finish)
	r.succeeds()
	if q := r.model.requests(); len(q) != 3 || len(q[2].Messages) != 2 {
		t.Errorf("%d calls", len(q))
	}

	t.Run("message", func(t *testing.T) {
		r := startStepsWith(t, func(r *rig, n int) {
			if n == 0 {
				r.tell("Something new.")
				time.Sleep(200 * time.Millisecond) // for the host to see it
			}
		}, peeks("1", full), sums("S1."), finish)
		r.succeeds()
		q := r.model.requests()
		if len(q) != 3 || strings.Contains(textOf(q[1]), "Something new.") || !strings.Contains(q[2].Messages[2].Text, "Something new.") {
			t.Errorf("%d calls; summary call: %s", len(q), textOf(q[1]))
		}
	})
}

// tell gives the root task a message from its user.
func (r *rig) tell(text string) {
	_, err := r.pool.Exec(ctx, `INSERT INTO inbox (id, run_uid, number, to_agent, kind, type, body, thread, depth, conversation, state, reason, created_at)
		SELECT gen_random_uuid(), run_uid, 1, agent_uid, 'notice', 'text', json_build_object('text', $1::text), gen_random_uuid(), 1, uid, 'accepted', '', now() FROM conversations`, text)
	if err == nil {
		_, err = r.pool.Exec(ctx, `UPDATE agents SET mark = mark + 1`)
	}
	if err != nil {
		r.Error(err)
	}
}

func TestSummaryAfterRestart(t *testing.T) {
	for name, after := range map[string]bool{"before it is stored": false, "after it is stored": true} {
		t.Run(name, func(t *testing.T) {
			list := []step{peeks("1", full), sums("S1.")}
			if !after {
				list = append(list, sums("S2."))
			}
			var r *rig
			ready := make(chan struct{})
			r = startWith(t, done, "", func(o *Options) {
				o.Control = &dyingSummary{Control: o.Control, after: after}
				o.Providers = func(spec.ModelEndpoint) (model.Provider, error) {
					<-ready
					return r.model, nil
				}
			})
			r.model.Provider = &steps{list: append(list, finish)}
			close(ready)
			if s := r.succeeds(); s.Agents[0].Epoch != 2 {
				t.Errorf("%+v", s.Agents[0])
			}
			q := r.model.requests()
			last := q[len(q)-1].Messages
			if len(last) != 2 || !last[1].Summary || r.number(`SELECT count(*) FROM turns WHERE body->>'summary' = 'true'`) != 1 {
				t.Errorf("%+v", last)
			}
			if n := r.number(`SELECT count(*) FROM ledger`); n != len(list)+1 || r.number(`SELECT count(*) FROM ledger WHERE state = 'reserved'`) != 0 {
				t.Errorf("%d calls in the ledger", n)
			}
		})
	}
}

// dyingSummary crashes once around CommitSummary.
type dyingSummary struct {
	Control
	after bool
	once  sync.Once
}

func (d *dyingSummary) CommitSummary(ctx context.Context, ref control.AgentRef, reservation, summary string, u *model.Usage, active time.Duration) (m model.Message, err error) {
	if d.after {
		m, err = d.Control.CommitSummary(ctx, ref, reservation, summary, u, active)
	}
	d.once.Do(func() { panic("crash at the summary") })
	if !d.after {
		m, err = d.Control.CommitSummary(ctx, ref, reservation, summary, u, active)
	}
	return m, err
}

func TestSummaryBudget(t *testing.T) {
	r := startStepsWith(t, func(r *rig, n int) {
		if n == 0 {
			if err := r.SetRunBudget(ctx, by("low"), run1, spec.Budget{Tokens: 1010}); err != nil {
				t.Error(err)
			}
		}
	}, peeks("1", full), sums("Never."), finish)
	r.agentIs("Paused", "BudgetExceeded")
	if n := len(r.model.requests()); n != 1 {
		t.Errorf("%d calls", n)
	}
}

func TestSummaryTwice(t *testing.T) {
	r := startSteps(t, peeks("1", full), sums("First."), peeks("2", full), sums("Second."), finish)
	r.succeeds()
	q := r.model.requests()
	if len(q) != 5 || !strings.Contains(textOf(q[3]), "First.") || strings.Contains(textOf(q[4]), "First.") || !strings.Contains(textOf(q[4]), "Second.") {
		t.Errorf("%d calls: %s", len(q), textOf(q[len(q)-1]))
	}
	all, err := r.Transcripts(ctx, by("read"), run1, "writer-0")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, m := range all[0].Turns {
		kinds = append(kinds, fmt.Sprint(m.Role, m.Summary))
	}
	if got := strings.Join(kinds, " "); got != "assistantfalse toolfalse usertrue assistantfalse toolfalse usertrue assistantfalse toolfalse" {
		t.Error(got)
	}
}

func TestContextFull(t *testing.T) {
	small := func(t *testing.T, window int, input string, list ...step) *rig {
		t.Helper()
		defs := fmt.Sprintf("apiVersion: specter/v1alpha1\nkind: ModelEndpoint\nmetadata: {name: scripted}\nspec: {provider: anthropic, models: [{name: test-model, contextWindow: %d}]}\n---\n"+
			"apiVersion: specter/v1alpha1\nkind: Role\nmetadata: {name: writer}\nspec:\n  description: Writes.\n  prompt: {text: Write.}\n  model: {endpointRef: scripted, name: test-model}\n---\n"+
			"apiVersion: specter/v1alpha1\nkind: Team\nmetadata: {name: solo}\nspec: {entrypoint: writer, members: [{name: writer, roleRef: writer}]}\n---\n"+
			"apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: solo, task: {input: {text: %q}}}\n", window, input)
		var r *rig
		ready := make(chan struct{})
		r = startDefs(t, done, defs, func(o *Options) {
			o.Providers = func(spec.ModelEndpoint) (model.Provider, error) {
				<-ready
				return r.model, nil
			}
		})
		r.model.Provider = &steps{list: list}
		close(ready)
		return r
	}
	empty := step{reply: model.Message{ToolCalls: []model.ToolCall{{ID: "x", Name: "contacts", Args: "{}"}}}, usage: &model.Usage{Tokens: 5}}
	for name, tt := range map[string]struct {
		window int
		input  string
		list   []step
		calls  int
	}{
		"task larger than the window": {2000, strings.Repeat("word ", 5000), []step{finish}, 0},
		"empty summary twice":         {200_000, "x", []step{peeks("1", full), empty, empty, finish}, 3},
		"summary too large":           {4000, "x", []step{peeks("1", &model.Usage{Tokens: 3500}), sums(strings.Repeat("word ", 3000)), finish}, 2},
		"too long after a summary":    {200_000, "x", []step{peeks("1", full), sums("S."), fails(model.TooLong), finish}, 3},
		"too long for a summary":      {200_000, "x", []step{peeks("1", full), fails(model.TooLong), finish}, 2},
		"too long at once":            {200_000, "x", []step{fails(model.TooLong), finish}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := small(t, tt.window, tt.input, tt.list...)
			r.blocks("ContextFull")
			time.Sleep(50 * time.Millisecond)
			if n := len(r.model.requests()); n != tt.calls {
				t.Errorf("%d calls, not %d", n, tt.calls)
			}
			if n := r.number(`SELECT count(*) FROM ledger WHERE state = 'reserved'`); n != 0 {
				t.Errorf("%d calls are not settled", n)
			}
		})
	}
	t.Run("an unexpected end of the window", func(t *testing.T) {
		r := small(t, 200_000, "x", peeks("1", &model.Usage{Tokens: 10}), fails(model.TooLong), sums("S."), finish)
		r.succeeds()
		if r.summaryCalls() != 1 {
			t.Error("no summary")
		}
	})
}

func TestWarningsAfterSummary(t *testing.T) {
	r := startSteps(t, peeks("1", &model.Usage{Tokens: 850_000}), sums("S."), peeks("2", nil), finish)
	r.succeeds()
	q := r.model.requests()
	if len(q) != 4 {
		t.Fatalf("%d calls", len(q))
	}
	for i, want := range []int{0, 0, 1, 1} {
		if n := strings.Count(textOf(q[i]), "Budget warning"); n != want {
			t.Errorf("call %d has %d warnings", i, n)
		}
	}
}

func TestSummaryOfGeneralConversation(t *testing.T) {
	leads := func(q model.Request) bool { return strings.Contains(q.System, "You are r1/lead-0") }
	r := startSmall(t, done, "", func(o *Options) {
		n := map[bool]int{}
		var mu sync.Mutex
		p := providerFunc(func(q model.Request) step {
			mu.Lock()
			defer mu.Unlock()
			i := n[leads(q)]
			n[leads(q)]++
			if leads(q) {
				return []step{asks(model.ToolCall{ID: "a", Name: "ask", Args: `{"to":"writer","text":"Which color exactly?"}`}), finish}[min(i, 1)]
			}
			return []step{peeks("1", full), sums("Asked for a color."),
				asks(model.ToolCall{ID: "2", Name: "reply", Args: `{"message":"m1","text":"Blue."}`}), {reply: model.Message{Text: "ok"}}}[min(i, 3)]
		})
		rec := &recorder{Provider: p}
		o.Providers = func(spec.ModelEndpoint) (model.Provider, error) { return rec, nil }
		t.Cleanup(func() {
			var last model.Request
			for _, q := range rec.requests() {
				if !leads(q) && len(q.Messages) > 1 && q.Messages[1].Summary {
					last = q
					break
				}
			}
			text := textOf(last)
			if strings.Count(text, "Message m1 from r1/lead-0 (ask). Answer with reply.\nWhich color exactly?") != 1 || strings.Count(text, tasksPrefix) != 1 {
				t.Errorf("after the summary: %s", text)
			}
		})
	})
	r.endsWith("Done.")
}

type providerFunc func(model.Request) step

func (f providerFunc) Call(_ context.Context, q model.Request) (model.Message, *model.Usage, error) {
	s := f(q)
	return s.reply, s.usage, s.err
}
