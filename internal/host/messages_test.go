package host

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/control"
	"specter/internal/model"
	"specter/internal/spec"
)

const (
	leadAsks = "  - {match: You are r1/lead-0, toolCalls: [{name: ask, args: {to: writer, text: Which color}}]}\n"
	// The writer answers, and its next call has nothing left to do.
	writerAnswers = "  - {match: You are r1/writer, toolCalls: [{name: reply, args: {message: $message, text: Blue.}}]}\n  - {match: You are r1/writer, text: Answered.}\n"
	leadEnds      = "  - {match: [You are r1/lead-0, Blue.], toolCalls: [{name: task_complete, args: {text: It is blue.}}]}\n"
)

// asked returns an agent's requests.
func (r *rig) asked(address string) (all []model.Request) {
	for _, q := range r.model.requests() {
		if strings.Contains(q.System, "You are "+address+",") {
			all = append(all, q)
		}
	}
	return all
}

func (r *rig) number(sql string) (n int) {
	r.Helper()
	if err := r.pool.QueryRow(ctx, sql).Scan(&n); err != nil {
		r.Fatal(err)
	}
	return n
}

func (r *rig) endsWith(text string) {
	r.Helper()
	if s := r.succeeds(); s.Result == nil || s.Result.Text != text {
		r.Errorf("result %+v", s.Result)
	}
}

func TestAskAndReply(t *testing.T) {
	r := startSmall(t, leadAsks+writerAnswers+leadEnds, "", nil)
	r.endsWith("It is blue.")
	lead := r.asked("r1/lead-0")
	if len(lead) != 2 {
		t.Fatalf("%d calls by the lead", len(lead))
	}
	last := lead[1].Messages[len(lead[1].Messages)-1]
	if len(last.ToolResults) != 1 || !strings.Contains(last.ToolResults[0].Text, "Blue.") || last.ToolResults[0].Error != "" {
		t.Errorf("last message %+v", last)
	}
	if q := textOf(r.asked("r1/writer-0")[0]); !strings.Contains(q, "Message m1 from r1/lead-0 (ask). Answer with reply.\nWhich color") {
		t.Error(q)
	}
}

func TestAskWithoutWaiting(t *testing.T) {
	// The answer arrives during the lead's second call, which then awaits it.
	r := startSmall(t, "  - {match: You are r1/lead-0, toolCalls: [{name: ask, args: {to: writer, text: Which color, wait: false}}]}\n"+
		"  - {match: You are r1/lead-0, delay: 400ms, toolCalls: [{name: await, args: {messages: [m1]}}]}\n"+writerAnswers+leadEnds, "", nil)
	r.endsWith("It is blue.")
	lead := r.asked("r1/lead-0")
	if n := strings.Count(textOf(lead[len(lead)-1]), "Blue."); n != 1 || len(lead) != 3 {
		t.Errorf("the answer appears %d times, after %d calls", n, len(lead))
	}
}

func TestAnswerArrivesAsMessage(t *testing.T) {
	r := startSmall(t, "  - {match: You are r1/lead-0, toolCalls: [{name: ask, args: {to: writer, text: Which color, wait: false}}]}\n"+
		"  - {match: You are r1/lead-0, text: I wait.}\n"+writerAnswers+leadEnds, "", nil)
	r.endsWith("It is blue.")
	if q := textOf(r.asked("r1/lead-0")[2]); !strings.Contains(q, "Answer to m1 from r1/writer-0:\nBlue.") || strings.Contains(q, control.Reminder) {
		t.Error(q)
	}
}

const pair = `  members:
    - {name: lead, roleRef: lead}
    - {name: writer, roleRef: writer}
    - {name: checker, roleRef: checker}
  communication: {allow: [{from: [lead, writer], to: [writer, lead], kinds: [tell, ask], types: [text]}]}
  plan:
    - {name: l, assignee: lead, input: L}
    - {name: w, assignee: writer, input: Long work}
`

// held keeps the calls that mention a text waiting until free is closed.
type held struct {
	model.Provider
	text string
	free chan struct{}
}

func (h held) Call(ctx context.Context, r model.Request) (model.Message, *model.Usage, error) {
	if strings.Contains(textOf(r), h.text) {
		select {
		case <-h.free:
		case <-ctx.Done():
			return model.Message{}, nil, ctx.Err()
		}
	}
	return h.Provider.Call(ctx, r)
}

// A11 in small: a busy agent answers a question about something else.
func TestAnswerWhileWorking(t *testing.T) {
	free := make(chan struct{})
	r := startSmall(t, "  - {match: Long work, toolCalls: [{name: task_complete, args: {text: Written.}}]}\n"+
		leadAsks+strings.ReplaceAll(writerAnswers, "match: You are r1/writer", "match: Which color")+leadEnds, pair, func(o *Options) {
		plain := o.Providers
		o.Providers = func(e spec.ModelEndpoint) (model.Provider, error) {
			p, err := plain(e)
			return held{p, "Long work", free}, err
		}
	})
	r.until("l is done", func(*control.RunStatus) bool { return r.phase("l") == "Succeeded" })
	if p := r.phase("w"); p != "Running" {
		t.Errorf("w is %s", p)
	}
	close(free)
	r.succeeds()
}

func TestPlainTextAnswer(t *testing.T) {
	r := startSmall(t, leadAsks+"  - {match: You are r1/writer, text: Blue}\n  - {match: You are r1/writer, text: It is blue}\n"+
		"  - {match: [You are r1/lead-0, RecipientFailed], toolCalls: [{name: task_complete, args: {text: No answer.}}]}\n", "", nil)
	r.endsWith("No answer.")
	writer := r.asked("r1/writer-0")
	if len(writer) != 2 || !strings.Contains(textOf(writer[1]), "Use reply to answer m1") {
		t.Errorf("%d calls by the writer", len(writer))
	}
}

func TestDeniedMessage(t *testing.T) {
	r := startSmall(t, "  - {match: You are r1/lead-0, toolCalls: [{name: task_complete, args: {text: x}}]}\n"+
		"  - {match: You are r1/writer, toolCalls: [{name: send, args: {to: checker, text: Hello}}]}\n"+
		"  - {match: You are r1/writer, toolCalls: [{name: task_complete, args: {text: x}}]}\n", pair, nil)
	r.succeeds()
	q := textOf(r.asked("r1/writer-0")[1])
	if !strings.Contains(q, "Denied") || !strings.Contains(q, "contacts") {
		t.Error(q)
	}
	if n := r.count("message.denied"); n != 1 {
		t.Errorf("%d message.denied entries", n)
	}
}

func TestPauseWhileWaiting(t *testing.T) {
	r := startSmall(t, leadAsks+strings.Replace(writerAnswers, "{match", "{delay: 200ms, match", 1)+leadEnds, "", nil)
	r.calls(2) // the writer is about to answer
	if err := r.PauseRun(ctx, by("p"), run1); err != nil {
		t.Fatal(err)
	}
	r.until("stopped", func(*control.RunStatus) bool { return r.host.running() == 0 })
	if err := r.ResumeRun(ctx, by("r"), run1); err != nil {
		t.Fatal(err)
	}
	r.endsWith("It is blue.")
	if n := r.number(`SELECT count(*) FROM inbox WHERE kind = 'ask'`); n != 1 {
		t.Errorf("%d questions", n)
	}
}

func TestOpeningNamesContacts(t *testing.T) {
	r := startSmall(t, leadAsks+writerAnswers+leadEnds, "", nil)
	r.succeeds()
	lead, writer := r.asked("r1/lead-0"), r.asked("r1/writer-0")
	for _, want := range []string{"- writer: Writes short texts. (ask, tell; types: question, text)", `- question: {"properties":{"topic":{"type":"string"}},"required":["topic"],"type":"object"}`} {
		if !strings.Contains(lead[0].System, want) {
			t.Errorf("the opening lacks %q:\n%s", want, lead[0].System)
		}
	}
	if strings.Contains(lead[0].System, "- checker: Checks texts for mistakes. (") || lead[0].System != lead[1].System || strings.Contains(writer[0].System, "may message") {
		t.Errorf("openings:\n%s\n\n%s\n\n%s", lead[0].System, lead[1].System, writer[0].System)
	}
	names := func(q model.Request) string {
		var all []string
		for _, t := range q.Tools {
			all = append(all, t.Name)
		}
		return strings.Join(all, " ")
	}
	if got := names(lead[0]); got != "task_complete task_block task_create task_cancel task_status send ask await contacts set_timer" {
		t.Errorf("tools of the lead: %s", got)
	}
	if got := names(writer[0]); got != "reply contacts set_timer" {
		t.Errorf("tools of the writer: %s", got)
	}
}

func TestGeneralIsLimited(t *testing.T) {
	r := startSmall(t, "  - {match: Long work, delay: 1s, toolCalls: [{name: task_complete, args: {text: Written.}}]}\n"+
		leadAsks+"  - {match: Which color, toolCalls: [{name: task_complete, args: {text: Wrong.}}]}\n"+
		strings.ReplaceAll(writerAnswers, "match: You are r1/writer", "match: Which color")+leadEnds, pair, nil)
	r.succeeds()
	for _, q := range r.asked("r1/writer-0") {
		text := textOf(q)
		if !strings.Contains(text, "Which color") {
			continue
		}
		if !strings.Contains(text, "Your current tasks: w.") || strings.Contains(q.System, "Finish by calling task_complete") {
			t.Error(text)
		}
		if len(q.Messages) > 3 && !strings.Contains(text, "ToolDenied") {
			t.Error("task_complete was not refused")
		}
		return
	}
	t.Error("no general conversation")
}

func TestTimerWakes(t *testing.T) {
	r := startSmall(t, `  - {toolCalls: [{name: set_timer, args: {after: 1s, note: Look again}}]}
  - {text: I wait.}
  - {match: "Your timer: Look again", toolCalls: [{name: task_complete, args: {text: Looked.}}]}
`, "", nil)
	r.endsWith("Looked.")
	if n := len(r.model.requests()); n != 3 {
		t.Errorf("%d calls", n)
	}
}

func TestContactsTool(t *testing.T) {
	r := startSmall(t, "  - {toolCalls: [{name: contacts, args: {query: checker}}, {name: contacts}, {name: set_timer, args: {after: soon, note: x}}]}\n"+done, "", nil)
	r.succeeds()
	last := r.asked("r1/lead-0")[1]
	text := textOf(last)
	if !strings.Contains(text, `{"contacts":[]}`) || !strings.Contains(text, `"address":"writer-1"`) || !strings.Contains(text, "ToolInvalidArguments") {
		t.Error(text)
	}
}

func TestCrashWhileAnswering(t *testing.T) {
	r := startSmall(t, leadAsks+strings.Replace(writerAnswers, "{match", "{delay: 300ms, match", 1)+leadEnds, "", nil)
	r.calls(2)
	for _, a := range r.status().Agents {
		if a.Epoch > 0 {
			r.host.kill(a.UID)
		}
	}
	r.endsWith("It is blue.")
	if n := r.number(`SELECT count(*) FROM inbox`); n != 2 {
		t.Errorf("%d messages, not a question and an answer", n)
	}
}

func TestOpeningWithoutPeople(t *testing.T) {
	const nobody = "Nobody watches this run. Do not ask for confirmation or wait for a person. Decide for yourself"
	for _, interactive := range []bool{true, false} {
		for _, kind := range []string{"task", "review", "general"} {
			a := control.Assignment{Run: control.Run{Interactive: interactive}}
			got := opening(a, kind, nil)
			if strings.Contains(got, nobody) == interactive || got != opening(a, kind, nil) {
				t.Errorf("interactive %v, %s:\n%s", interactive, kind, got)
			}
			if strings.Contains(got, "call task_block") != (!interactive && kind == "task") {
				t.Errorf("task_block in %s:\n%s", kind, got)
			}
		}
	}
}

// A model that does not wait as it is told to is stopped like any other that
// keeps being refused.
func TestRetryAfterRateLimit(t *testing.T) {
	team := "  interactive: true\n  entrypoint: lead\n" + crew + "  communication: {allow: [{from: [lead], to: [writer], kinds: [tell], types: [text], rate: 1/h}]}\n"
	calls := strings.Repeat("{name: send, args: {to: writer, text: Hello}}, ", 40)
	r := startSmall(t, "  - {match: You are r1/lead-0, toolCalls: ["+calls+"]}\n  - {match: You are r1/writer, text: Thanks.}\n", team, nil)
	r.until("lead-0 paused", func(s *control.RunStatus) bool {
		return slices.ContainsFunc(s.Agents, func(a control.AgentStatus) bool {
			return a.Address == "r1/lead-0" && a.State == "Paused" && a.Reason == "TooManyRefusals"
		})
	})
	if n := r.count("message.denied"); n != 30 {
		t.Errorf("%d entries", n)
	}
}

// The lead waits for the writer's answer, and hears of its pause all the same.
func TestAgentResumeWhileWaiting(t *testing.T) {
	team := alone + "  entrypoint: lead\n" + crew + "  hierarchy: [{supervisor: lead, over: [writer], powers: [assign, resume]}]\n" +
		"  communication: {allow: [{from: [writer], to: [lead], kinds: [tell], types: [text]}, {from: [lead], to: [writer], kinds: [ask], types: [text]}], onFailure: {denied: {action: pause}}}\n"
	const onTask = "Finish by calling task_complete"
	var pool atomic.Pointer[pgxpool.Pool]
	act := reacting(
		reaction{"You are r1/lead-0", "It is paused", "agent_resume", `{"agent": "writer-0"}`},
		reaction{"You are r1/lead-0", onTask, "task_create", `{"name": "a", "assignee": "writer", "text": "Write"}`},
		reaction{"You are r1/lead-0", onTask, "ask", `{"to": "writer-0", "text": "How far?"}`},
		reaction{"You are r1/writer", "How far?", "send", `{"to": "checker", "text": "Hello"}`},
		reaction{"You are r1/writer", "Denied", "task_complete", `{"text": "Written."}`},
		reaction{"You are r1/lead-0", "Written.", "task_complete", `{"text": "All done."}`})
	r := startSmall(t, done, team, func(o *Options) {
		act(o)
		// The question is about a task that has begun, and the writer does
		// nothing before it. On a slow machine neither is certain.
		o.Providers = heldBack(o, func(q model.Request) bool {
			p := pool.Load()
			if p == nil {
				return true
			}
			sql := `SELECT NOT EXISTS (SELECT FROM inbox WHERE body->>'text' = 'How far?')`
			if strings.Contains(q.System, "You are r1/lead-0") {
				sql = `SELECT EXISTS (SELECT FROM tasks WHERE name = 'a' AND phase IN ('Pending', 'Queued'))`
			}
			var hold bool
			return p.QueryRow(ctx, sql).Scan(&hold) == nil && hold
		})
	})
	pool.Store(r.pool)
	r.endsWith("All done.")
	if n := r.count("agent.resumed"); n != 1 {
		t.Errorf("%d agents resumed", n)
	}
}

func TestAgentResume(t *testing.T) {
	team := alone + "  entrypoint: lead\n" + crew + "  hierarchy: [{supervisor: lead, over: [writer], powers: [assign, resume]}]\n" +
		"  communication: {allow: [{from: [writer], to: [lead], kinds: [tell], types: [text]}], onFailure: {denied: {action: pause}}}\n"
	r := startSmall(t, done, team, reacting(
		reaction{"You are r1/lead-0", "", "task_create", `{"name": "a", "assignee": "writer", "text": "Write"}`},
		reaction{"You are r1/writer", "", "send", `{"to": "checker", "text": "Hello"}`},
		reaction{"You are r1/lead-0", "It is paused", "agent_resume", `{"agent": "writer-0"}`},
		reaction{"You are r1/writer", "Denied", "task_complete", `{"text": "Written."}`},
		reaction{"You are r1/lead-0", "Written.", "task_complete", `{"text": "All done."}`}))
	r.endsWith("All done.")
	if q := r.asked("r1/lead-0")[0]; !strings.Contains(q.System, "You may let these go on when Specter has paused them: writer (agent_resume).") {
		t.Error(q.System)
	}
	if q := r.asked("r1/writer-0")[0]; slices.ContainsFunc(q.Tools, func(d model.Tool) bool { return d.Name == "agent_resume" }) {
		t.Error("an agent without the power is offered agent_resume")
	}
}
