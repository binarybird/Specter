package host

import (
	"context"
	"os"
	"reflect"
	"slices"
	"specter/api"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/actor"
	"specter/internal/audit"
	"specter/internal/control"
	"specter/internal/controller"
	"specter/internal/db/dbtest"
	"specter/internal/engine"
	"specter/internal/model"
	"specter/internal/spec"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

var ctx = context.Background()

const done = "  - {toolCalls: [{name: task_complete, args: {text: Done.}}], usage: {tokens: 10}}\n"

// recorder keeps every request made of a provider.
type recorder struct {
	model.Provider
	mu   sync.Mutex
	reqs []model.Request
}

func (r *recorder) Call(ctx context.Context, q model.Request) (model.Message, *model.Usage, error) {
	r.mu.Lock()
	r.reqs = append(r.reqs, q)
	r.mu.Unlock()
	return r.Provider.Call(ctx, q)
}

func (r *recorder) requests() []model.Request {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]model.Request{}, r.reqs...)
}

type rig struct {
	*testing.T
	*control.Control
	pool  *pgxpool.Pool
	host  *Host
	model *recorder
	n     int
}

func by(key string) control.Caller {
	return control.Caller{Actor: audit.Actor{Kind: "user", ID: "u", Name: "admin"}, OperationKey: key}
}

var run1 = spec.Key{Project: "default", Kind: "TeamRun", Name: "r1"}

// start applies the one-agent team and a run, with a host that uses the script.
func start(t *testing.T, script string, newEngine func() engine.Engine) *rig {
	t.Helper()
	return startWith(t, script, "", func(o *Options) { o.NewEngine = newEngine })
}

// startWith also takes the role's budget, and changes to the host's options.
func startWith(t *testing.T, script, roleBudget string, edit func(*Options)) *rig {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/one-agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defs := string(b)
	if roleBudget != "" {
		defs = strings.Replace(defs, "budget: {turns: 10}", "budget: "+roleBudget, 1)
	}
	return startDefs(t, script, defs+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: solo, task: {input: {text: Say hello}}, budget: {tokens: 1000000}}\n", edit)
}

// startDefs applies any definitions, with a host and a controller.
func startDefs(t *testing.T, script, defs string, edit func(*Options)) *rig {
	t.Helper()
	t.Parallel() // each test has its own database and actor system
	p, err := model.LoadScript(strings.NewReader("replies:\n" + script))
	if err != nil {
		t.Fatal(err)
	}
	pool := dbtest.New(t)
	system, err := actor.NewErgo(strings.ReplaceAll(t.Name(), "/", "-"), 1000)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{T: t, Control: control.New(pool, t.TempDir()), pool: pool, model: &recorder{Provider: p}}
	o := Options{Control: r.Control, Providers: func(spec.ModelEndpoint) (model.Provider, error) { return r.model, nil }, System: system,
		Backoff: func(int) time.Duration { return 5 * time.Millisecond }, Interval: 20 * time.Millisecond}
	edit(&o)
	r.host = New(o)
	r.apply(defs)
	c, cancel := context.WithCancel(ctx)
	ended := make(chan error, 2)
	go func() { ended <- r.host.Run(c) }()
	go func() { ended <- controller.New(r.Control, o.Log).Run(c) }()
	t.Cleanup(func() {
		cancel()
		if err := <-ended; err != nil {
			t.Error(err)
		}
		if err := <-ended; err != nil {
			t.Error(err)
		}
	})
	return r
}

func root(s *control.RunStatus) api.Task {
	for _, t := range s.Tasks {
		if t.Name == "root" {
			return t
		}
	}
	return api.Task{}
}

// alone is a team that never waits for a person.
const alone = "  interactive: false\n"

func (r *rig) apply(text string) {
	r.Helper()
	objs, problems := spec.Decode("x", strings.NewReader(text))
	if len(problems) != 0 {
		r.Fatal(problems)
	}
	// Most tests resume what is blocked, as only interactive teams can.
	for _, o := range objs {
		if team, ok := o.Spec.(*spec.Team); ok && !strings.Contains(text, alone) {
			team.Interactive = true
		}
	}
	r.n++
	if _, err := r.Control.Apply(ctx, by("apply"+string(rune('0'+r.n))), objs, control.ApplyOptions{}); err != nil {
		r.Fatal(err)
	}
}

func (r *rig) status() *control.RunStatus {
	r.Helper()
	s, err := r.Get(ctx, run1)
	if err != nil {
		r.Fatal(err)
	}
	return s.Status.(*control.RunStatus)
}

func (r *rig) until(what string, ok func(*control.RunStatus) bool) *control.RunStatus {
	r.Helper()
	end := time.Now().Add(10 * time.Second)
	for time.Now().Before(end) {
		if s := r.status(); ok(s) {
			return s
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.Fatalf("not %s: %+v", what, r.status())
	return nil
}

func (r *rig) succeeds() *control.RunStatus {
	r.Helper()
	return r.until("Succeeded", func(s *control.RunStatus) bool { return s.Phase == "Succeeded" })
}

func (r *rig) agentIs(state, reason string) *control.RunStatus {
	r.Helper()
	return r.until(state+" "+reason, func(s *control.RunStatus) bool {
		return s.Agents[0].State == state && s.Agents[0].Reason == reason
	})
}

func (r *rig) count(action string) int {
	r.Helper()
	es, err := audit.List(ctx, r.pool, audit.Filter{Stream: "default", Action: action})
	if err != nil {
		r.Fatal(err)
	}
	return len(es)
}

// turns gives the conversation of the root task.
func (r *rig) turns() []model.Message {
	r.Helper()
	var uid string
	err := r.pool.QueryRow(ctx, `SELECT c.uid FROM conversations c JOIN tasks t ON t.uid = c.task_uid WHERE t.name = 'root' AND c.kind = 'task'`).Scan(&uid)
	if err != nil {
		r.Fatal(err)
	}
	ms, err := r.Turns(ctx, uid)
	if err != nil {
		r.Fatal(err)
	}
	return ms
}

func (r *rig) calls(n int) {
	r.Helper()
	r.until("calling the model", func(*control.RunStatus) bool { return len(r.model.requests()) >= n })
}

func TestRunSucceeds(t *testing.T) {
	r := start(t, "  - {text: Thinking., usage: {tokens: 100}}\n"+done, nil)
	s := r.succeeds()
	if root(s).Result == nil || root(s).Result.Text != "Done." || s.Used.Tokens != 110 || s.Used.Turns != 2 || s.Agents[0].Epoch != 1 {
		t.Errorf("status %+v", s)
	}
	ms := r.turns()
	var roles []string
	for _, m := range ms {
		roles = append(roles, m.Role)
	}
	if want := []string{"assistant", "user", "assistant", "tool"}; !reflect.DeepEqual(roles, want) {
		t.Errorf("conversation %v", roles)
	}
}

func TestOpeningStable(t *testing.T) {
	r := start(t, "  - {text: a}\n  - {toolCalls: [{name: fly}]}\n  - {text: b}\n"+done, nil)
	r.succeeds()
	reqs := r.model.requests()
	if len(reqs) != 4 {
		t.Fatalf("%d requests", len(reqs))
	}
	for i := 1; i < len(reqs); i++ {
		before := reqs[i-1]
		if reqs[i].System != before.System || !reflect.DeepEqual(reqs[i].Tools, before.Tools) ||
			!reflect.DeepEqual(reqs[i].Messages[:len(before.Messages)], before.Messages) {
			t.Errorf("request %d changed what came before it", i+1)
		}
	}
	for _, want := range []string{"r1/writer-0", "Write in plain English.", "You write what you are asked to write.", "task_complete"} {
		if !strings.Contains(reqs[0].System, want) {
			t.Errorf("the opening lacks %q:\n%s", want, reqs[0].System)
		}
	}
	if !strings.Contains(reqs[0].Messages[0].Text, "Say hello") {
		t.Errorf("first message %+v", reqs[0].Messages[0])
	}
}

func TestBadToolCalls(t *testing.T) {
	r := start(t, `  - {toolCalls: [{name: fly, args: {to: moon}}, {name: task_complete, raw: "{"}, {name: task_complete, args: {txt: x}}]}`+"\n"+done, nil)
	r.succeeds()
	ms := r.turns()
	var got []string
	for _, m := range ms {
		for _, tr := range m.ToolResults {
			got = append(got, tr.Error)
		}
	}
	if want := []string{"ToolDenied", "ToolInvalidArguments", "ToolInvalidArguments", ""}; !reflect.DeepEqual(got, want) {
		t.Errorf("errors %q", got)
	}
	if n := r.count("tool.denied"); n != 1 {
		t.Errorf("%d tool.denied entries", n)
	}
}

func TestCrashRestarts(t *testing.T) {
	r := start(t, "  - {text: a, delay: 300ms}\n"+done, nil)
	r.calls(1)
	r.host.kill(r.status().Agents[0].UID)
	s := r.succeeds()
	if s.Agents[0].Epoch != 2 || r.count("task.finished") != 1 || s.Used.Turns != 3 {
		t.Errorf("status %+v, %d task.finished", s, r.count("task.finished"))
	}
}

type badEngine struct{}

func (badEngine) Run(context.Context, engine.Port) error { panic("bad engine") }

func TestCrashLimit(t *testing.T) {
	r := start(t, done, func() engine.Engine { return badEngine{} })
	s := r.agentIs("Failed", "CrashLimit")
	if s.Agents[0].Epoch != 6 || r.count("agent.failed") != 1 {
		t.Errorf("status %+v", s)
	}
}

func TestBudgetPauses(t *testing.T) {
	big := "  - {text: a, usage: {tokens: 2900}}\n"
	b, err := os.ReadFile("../spec/testdata/one-agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := startDefs(t, big+done, string(b)+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: solo, task: {input: {text: Say hello}}, budget: {tokens: 3000}}\n", func(*Options) {})
	s := r.agentIs("Paused", "BudgetExceeded")
	if s.Phase != "Running" || s.Used.Tokens > 3000 {
		t.Errorf("status %+v", s)
	}
	if err := r.SetRunBudget(ctx, by("high"), run1, spec.Budget{Tokens: 100000}); err != nil {
		t.Fatal(err)
	}
	r.succeeds()
}

func TestBudgetWarning(t *testing.T) {
	r := startWith(t, "  - {toolCalls: [{name: fly}], usage: {tokens: 100000}}\n  - {toolCalls: [{name: fly}]}\n  - {toolCalls: [{name: fly}]}\n"+done, "{turns: 10, tokens: 120000}", func(*Options) {})
	r.succeeds()
	reqs := r.model.requests()
	n := 0
	for _, m := range reqs[len(reqs)-1].Messages {
		if strings.HasPrefix(m.Text, "Budget warning") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d warnings", n)
	}
}

func TestTemporaryError(t *testing.T) {
	r := start(t, "  - {error: temporary}\n  - {error: temporary}\n"+done, nil)
	if s := r.succeeds(); s.Used.Turns != 1 || s.Agents[0].Epoch != 1 {
		t.Errorf("status %+v", s)
	}
}

func TestPermanentError(t *testing.T) {
	r := start(t, "  - {error: permanent}\n"+done, nil)
	r.agentIs("Paused", "ModelError")
	if err := r.ResumeRun(ctx, by("resume"), run1); err != nil {
		t.Fatal(err)
	}
	r.succeeds()
}

func TestPauseFinishesStep(t *testing.T) {
	r := start(t, "  - {text: a, delay: 200ms}\n"+done, nil)
	r.calls(1)
	if err := r.PauseRun(ctx, by("pause"), run1); err != nil {
		t.Fatal(err)
	}
	r.until("reply saved", func(s *control.RunStatus) bool {
		ms := r.turns()
		return len(ms) == 1
	})
	time.Sleep(100 * time.Millisecond)
	if n := len(r.model.requests()); n != 1 || r.status().Agents[0].State != "Paused" {
		t.Errorf("%d calls while paused: %+v", n, r.status())
	}
	if err := r.ResumeRun(ctx, by("resume"), run1); err != nil {
		t.Fatal(err)
	}
	if s := r.succeeds(); s.Agents[0].Restarts != 0 {
		t.Errorf("a pause counted as a crash: %+v", s)
	}
}

func TestPauseAndResumeAtOnce(t *testing.T) {
	var over atomic.Bool
	r := startWith(t, "  - {text: a, delay: 100ms}\n"+done, "", func(o *Options) {
		// The last reply waits, or the run may end before the last pause.
		o.Providers = heldBack(o, func(q model.Request) bool {
			return !over.Load() && slices.ContainsFunc(q.Messages, func(m model.Message) bool { return m.Role == "assistant" })
		})
	})
	r.calls(1)
	for i := range 3 {
		key := string(rune('a' + i))
		if err := r.PauseRun(ctx, by("p"+key), run1); err != nil {
			t.Fatal(err)
		}
		if err := r.ResumeRun(ctx, by("r"+key), run1); err != nil {
			t.Fatal(err)
		}
	}
	over.Store(true)
	r.succeeds()
}

func TestCancelStopsCall(t *testing.T) {
	r := start(t, "  - {text: a, delay: 1h}\n", nil)
	r.calls(1)
	if err := r.CancelRun(ctx, by("cancel"), run1); err != nil {
		t.Fatal(err)
	}
	r.until("stopped", func(*control.RunStatus) bool { return r.host.running() == 0 })
	var reserved int
	r.until("settled", func(*control.RunStatus) bool {
		r.pool.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE state = 'reserved'`).Scan(&reserved)
		return reserved == 0
	})
}

func TestBlocked(t *testing.T) {
	for reason, script := range map[string]string{
		"No subject": "  - {toolCalls: [{name: task_block, args: {reason: No subject}}]}\n",
		"NoProgress": "  - {text: hm}\n  - {text: hm}\n",
	} {
		t.Run(reason, func(t *testing.T) {
			r := start(t, script, nil)
			s := r.until("Blocked", func(s *control.RunStatus) bool { return root(s).Phase == "Blocked" })
			if root(s).Reason != reason && root(s).Note != reason || s.Agents[0].State != "Idle" {
				t.Errorf("status %+v", s)
			}
			if n := r.host.running(); n != 1 {
				t.Errorf("%d agents running; one that is idle stays ready", n)
			}
		})
	}
}

func TestAuditOutage(t *testing.T) {
	r := start(t, "  - {text: a, delay: 200ms}\n"+done, nil)
	r.calls(1)
	repair := dbtest.BreakAudit(t, r.pool)
	r.agentIs("Paused", "AuditUnavailable")
	if n := r.count("task.finished"); n != 0 {
		t.Errorf("%d task.finished", n)
	}
	repair()
	if err := r.ResumeRun(ctx, by("resume"), run1); err != nil {
		t.Fatal(err)
	}
	r.succeeds()
	if n := r.count("task.finished"); n != 1 {
		t.Errorf("%d task.finished", n)
	}
}

func TestTooManyRefusals(t *testing.T) {
	r := start(t, "  - {toolCalls: ["+strings.Repeat("{name: fly}, ", 40)+"]}\n", nil)
	r.agentIs("Paused", "TooManyRefusals")
	if n := r.count("agent.paused"); n != 1 {
		t.Errorf("%d agent.paused entries", n)
	}
	if n := r.count("tool.denied"); n != 30 {
		t.Errorf("%d entries", n)
	}
}

func TestRoleLimitBlocksTask(t *testing.T) {
	r := startWith(t, "  - {text: a}\n"+done, "{turns: 1}", func(*Options) {})
	s := r.until("Blocked", func(s *control.RunStatus) bool { return root(s).Phase == "Blocked" })
	if l := root(s).Limit; root(s).Reason != "BudgetExceeded" || l == nil || l.Level != "role" || l.Field != "turns" || l.Max != 1 {
		t.Errorf("task %+v, limit %+v", root(s), l)
	}
	if s.Agents[0].State != "Idle" {
		t.Errorf("agent %+v", s.Agents[0])
	}
}

func TestPauseAndResumeWhileWaitingToRetry(t *testing.T) {
	r := startWith(t, "  - {error: temporary}\n"+done, "", func(o *Options) {
		o.Backoff = func(int) time.Duration { return time.Hour }
	})
	r.calls(1)
	r.until("waiting", func(*control.RunStatus) bool {
		var open int
		r.pool.QueryRow(ctx, `SELECT count(*) FROM ledger WHERE state = 'reserved'`).Scan(&open)
		return open == 0
	})
	if err := r.PauseRun(ctx, by("p"), run1); err != nil {
		t.Fatal(err)
	}
	if err := r.ResumeRun(ctx, by("r"), run1); err != nil {
		t.Fatal(err)
	}
	r.succeeds()
}
