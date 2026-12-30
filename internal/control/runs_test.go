package control

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/spec"
)

func runKey(name string) spec.Key { return spec.Key{Project: "default", Kind: "TeamRun", Name: name} }

func runYAML(name, extra string) string {
	return "apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: " + name + "}\nspec:\n  teamRef: solo\n  task: {input: {text: Say hello}" + extra + "}\n"
}

// job is an agent's one task, and the conversation it works in.
type job struct {
	Assignment
	Task Task
	Conv string
}

// started applies the example and one run, and starts its agent.
func started(t *testing.T, extra string) (*Control, *pgxpool.Pool, job, AgentRef) {
	t.Helper()
	c, pool := setup(t)
	apply(t, c, "defs", example(t))
	apply(t, c, "run", decode(t, runYAML("r1", extra)))
	a, err := c.StartAgent(ctx, only(t, c).AgentUID)
	if err != nil {
		t.Fatal(err)
	}
	ref := AgentRef{a.AgentUID, a.Epoch}
	v := work(t, c, ref).Conversations[0]
	return c, pool, job{a, *v.Task, v.UID}, ref
}

func work(t *testing.T, c *Control, ref AgentRef) Work {
	t.Helper()
	w, err := c.Work(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func assignments(t *testing.T, c *Control) (all []Assignment) {
	t.Helper()
	ws, err := c.Wanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range ws {
		a, err := assignment(ctx, c.db, w.AgentUID)
		if err != nil {
			t.Fatal(err)
		}
		all = append(all, a)
	}
	return all
}

func only(t *testing.T, c *Control) Assignment {
	t.Helper()
	as := assignments(t, c)
	if len(as) != 1 {
		t.Fatalf("assignments %+v", as)
	}
	return as[0]
}

func status(t *testing.T, c *Control, name string) *RunStatus {
	t.Helper()
	s, err := c.Get(ctx, runKey(name))
	if err != nil || s.Status == nil {
		t.Fatalf("%+v, %v", s, err)
	}
	return s.Status.(*RunStatus)
}

func root(s *RunStatus) Task {
	for _, t := range s.Tasks {
		if t.Name == "root" {
			return t
		}
	}
	return Task{}
}

func TestCreateRun(t *testing.T) {
	c, pool := setup(t)
	apply(t, c, "1", append(decode(t, runYAML("r1", "")), example(t)...)) // the run is listed before what it needs
	s := status(t, c, "r1")
	if s.Phase != "Running" || root(s).Phase != "Running" || len(s.Agents) != 1 || s.Agents[0].Address != "r1/writer-0" ||
		s.Agents[0].State != "Pending" || s.Budget.Tokens != 10000 {
		t.Errorf("status %+v", s)
	}
	if d := time.Until(root(s).Deadline); d < 23*time.Hour || d > 24*time.Hour {
		t.Errorf("deadline in %v", d)
	}
	a := actions(t, pool)
	if !slices.Contains(a, "run.created") || !slices.Contains(a, "task.created") {
		t.Errorf("entries %v", a)
	}
	as := only(t, c)
	if as.Address != "r1/writer-0" || as.Role.Description != "Writes short texts." || len(as.RuleSets) != 1 ||
		as.Endpoint.Provider != "anthropic" || root(s).Input.Text != "Say hello" {
		t.Errorf("assignment %+v", as)
	}
}

func TestCreateRunTwice(t *testing.T) {
	c, pool := setup(t)
	apply(t, c, "1", example(t))
	for range 2 {
		apply(t, c, "2", decode(t, runYAML("r1", "")))
	}
	only(t, c)
	if n := len(slices.DeleteFunc(actions(t, pool), func(a string) bool { return a != "task.created" })); n != 1 {
		t.Errorf("%d tasks", n)
	}
}

func TestRunIsPinned(t *testing.T) {
	c, _ := setup(t)
	apply(t, c, "1", example(t))
	apply(t, c, "2", decode(t, runYAML("r1", "")))
	apply(t, c, "3", example(t, "what you are asked", "NEW"))
	apply(t, c, "4", decode(t, runYAML("r2", "")))
	as := assignments(t, c)
	if len(as) != 2 {
		t.Fatal(as)
	}
	slices.SortFunc(as, func(a, b Assignment) int { return strings.Compare(a.Address, b.Address) })
	if strings.Contains(as[0].Role.Prompt.Text, "NEW") || !strings.Contains(as[1].Role.Prompt.Text, "NEW") {
		t.Errorf("prompts %q, %q", as[0].Role.Prompt.Text, as[1].Role.Prompt.Text)
	}
	if as[0].Run.Snapshot == as[1].Run.Snapshot {
		t.Error("the runs share a snapshot")
	}
}

func TestRunIsImmutable(t *testing.T) {
	c, _, _, _ := started(t, "")
	_, err := c.Apply(ctx, by("x"), decode(t, strings.Replace(runYAML("r1", ""), "Say hello", "Say bye", 1)), ApplyOptions{})
	wantCode(t, err, "ValidationFailed")
	wantCode(t, c.Delete(ctx, by("y"), runKey("r1"), false), "InvalidRequest") // still active
}

func TestFinishTask(t *testing.T) {
	c, pool, a, ref := started(t, "")
	if err := c.FinishTask(ctx, ref, a.Conv, Result{Text: "Done."}); err != nil {
		t.Fatal(err)
	}
	s := status(t, c, "r1")
	if s.Phase != "Succeeded" || root(s).Phase != "Succeeded" || root(s).Result.Text != "Done." || s.Agents[0].State != "Stopped" {
		t.Errorf("status %+v", s)
	}
	es := entries(t, pool)
	last := es[len(es)-1]
	if last.Action != "run.finished" || last.Configuration != a.Run.Snapshot {
		t.Errorf("last entry %+v", last)
	}
	if e := es[len(es)-2]; e.Action != "task.finished" || e.Actor.Kind != "agent" || e.Actor.Name != "r1/writer-0" || e.Actor.Epoch != 1 || e.Context.Run != "r1" {
		t.Errorf("entry %+v", e)
	}
	wantCode(t, c.FinishTask(ctx, ref, a.Conv, Result{Text: "Again."}), "ConversationEnded")
	if as := assignments(t, c); len(as) != 0 {
		t.Errorf("assignments %v", as)
	}
	if err := c.Delete(ctx, by("del"), runKey("r1"), false); err != nil {
		t.Error(err)
	}
}

func TestResultSchema(t *testing.T) {
	c, _, a, ref := started(t, ", resultSchema: {type: object, required: [title]}")
	for _, r := range []Result{{Text: "x"}, {Data: json.RawMessage(`{"other": 1}`)}} {
		wantCode(t, c.FinishTask(ctx, ref, a.Conv, r), "InvalidResult")
	}
	if s := status(t, c, "r1"); root(s).Phase != "Running" {
		t.Errorf("phase %s", root(s).Phase)
	}
	if err := c.FinishTask(ctx, ref, a.Conv, Result{Data: json.RawMessage(`{"title": "t"}`)}); err != nil {
		t.Error(err)
	}
}

func TestStaleEpoch(t *testing.T) {
	c, pool, a, old := started(t, "")
	if b, err := c.StartAgent(ctx, a.AgentUID); err != nil || b.Epoch != 2 {
		t.Fatalf("%+v %v", b, err)
	}
	wantCode(t, c.FinishTask(ctx, old, a.Conv, Result{Text: "old"}), "StaleEpoch")
	wantCode(t, c.SetAgentState(ctx, old, "Failed", "x"), "StaleEpoch")
	if s := status(t, c, "r1"); s.Phase != "Running" || s.Agents[0].Restarts != 1 {
		t.Errorf("status %+v", s)
	}
	es, _ := audit.List(ctx, pool, audit.Filter{Stream: "default", Action: "agent.staleEpoch"})
	if len(es) != 2 || es[0].Outcome != "denied" || es[0].Details["attempted"] != 1.0 || es[0].Details["current"] != 2.0 {
		t.Errorf("entries %+v", es)
	}
}

func TestDeadline(t *testing.T) {
	c, _, a, _ := started(t, "")
	if err := c.Reconcile(ctx, a.Run.UID, time.Now().Add(23*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Running" {
		t.Errorf("expired early: %+v", s)
	}
	if err := c.Reconcile(ctx, a.Run.UID, time.Now().Add(25*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Failed" || s.Reason != "DeadlineExceeded" || root(s).Reason != "DeadlineExceeded" || s.Agents[0].State != "Stopped" {
		t.Errorf("status %+v", s)
	}
}

func TestPauseCancel(t *testing.T) {
	c, pool, a, _ := started(t, "")
	if err := c.PauseRun(ctx, by("p"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if as := assignments(t, c); len(as) != 0 {
		t.Errorf("a paused run has assignments: %v", as)
	}
	if s := status(t, c, "r1"); !s.Paused || s.Agents[0].State != "Paused" {
		t.Errorf("status %+v", s)
	}
	_, err := c.StartAgent(ctx, a.AgentUID)
	wantCode(t, err, "NotRunnable")
	if err := c.ResumeRun(ctx, by("r"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	only(t, c)
	if err := c.CancelRun(ctx, by("c"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Cancelled" || root(s).Phase != "Cancelled" || s.Agents[0].State != "Stopped" {
		t.Errorf("status %+v", s)
	}
	wantCode(t, c.ResumeRun(ctx, by("r2"), runKey("r1")), "InvalidRequest")
	got := strings.Join(actions(t, pool), " ")
	for _, a := range []string{"run.paused", "run.resumed", "run.cancelled", "task.finished"} {
		if strings.Count(got, a) != 1 {
			t.Errorf("%s: %s", a, got)
		}
	}
}

func TestResumeRestartsStoppedAgents(t *testing.T) {
	c, pool, _, ref := started(t, "")
	for i, state := range []string{"Paused", "Failed"} {
		if err := c.SetAgentState(ctx, ref, state, "SomeReason"); err != nil {
			t.Fatal(err)
		}
		if as := assignments(t, c); len(as) != 0 {
			t.Errorf("%s agent has assignments", state)
		}
		if err := c.ResumeRun(ctx, by(state), runKey("r1")); err != nil {
			t.Fatal(err)
		}
		a := only(t, c)
		b, err := c.StartAgent(ctx, a.AgentUID)
		if err != nil || b.Epoch != int64(i+2) {
			t.Fatalf("%+v %v", b, err)
		}
		ref.Epoch = b.Epoch
	}
	if got := strings.Join(actions(t, pool), " "); strings.Count(got, "agent.failed") != 1 || strings.Count(got, "agent.paused") != 1 {
		t.Error(got)
	}
}

func TestSetRunBudget(t *testing.T) {
	c, pool, _, ref := started(t, "")
	c.SetAgentState(ctx, ref, "Paused", "BudgetExceeded")
	if err := c.SetRunBudget(ctx, by("b"), runKey("r1"), spec.Budget{Tokens: 20000}); err != nil {
		t.Fatal(err)
	}
	if a := only(t, c); a.Run.Budget.Tokens != 20000 {
		t.Errorf("budget %+v", a.Run.Budget)
	}
	es, _ := audit.List(ctx, pool, audit.Filter{Stream: "default", Action: "run.budgetChanged"})
	if len(es) != 1 {
		t.Errorf("entries %v", es)
	}
}

func TestBlockTask(t *testing.T) {
	c, _, a, ref := started(t, "")
	if err := c.BlockTask(ctx, ref, a.Conv, "No subject given", nil); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Running" || root(s).Phase != "Blocked" || root(s).Note != "No subject given" || s.Agents[0].State != "Idle" {
		t.Errorf("status %+v", s)
	}
	wantCode(t, c.ResumeRun(ctx, by("r"), runKey("r1")), "InvalidRequest")
}

func TestBudgetKeepsTeamLimits(t *testing.T) {
	c, _ := setup(t)
	apply(t, c, "defs", example(t, "runBudget: {tokens: 10000}", "runBudget: {tokens: 10000, turns: 7}"))
	apply(t, c, "run", decode(t, runYAML("r1", "")))
	if err := c.SetRunBudget(ctx, by("b"), runKey("r1"), spec.Budget{Tokens: 20000}); err != nil {
		t.Fatal(err)
	}
	if b := status(t, c, "r1").Budget; b != (spec.Budget{Tokens: 20000, Turns: 7}) {
		t.Errorf("budget %+v", b)
	}
}

func TestTaskKeepsItsLimit(t *testing.T) {
	c, pool, a, ref := started(t, "")
	limit := Limit{Level: "role", Field: "turns", Used: 10, Max: 10}
	if err := c.BlockTask(ctx, ref, a.Conv, "BudgetExceeded", &limit); err != nil {
		t.Fatal(err)
	}
	s := status(t, c, "r1")
	if root(s).Limit == nil || *root(s).Limit != limit || root(s).Phase != "Blocked" || s.Agents[0].State != "Idle" {
		t.Errorf("status %+v", s)
	}
	if es := entries(t, pool); es[len(es)-1].Details["limit"] == nil {
		t.Errorf("entry %+v", es[len(es)-1])
	}
	if v := work(t, c, ref).Conversations[0]; !v.Resting || v.Reminder != "" {
		t.Errorf("conversation %+v", v)
	}
}

// A database written by the first version keeps its runs.
func TestMigrateFromM1(t *testing.T) {
	sql, err := os.ReadFile("testdata/m1.sql")
	if err != nil {
		t.Fatal(err)
	}
	pool := dbtest.Upgraded(t, "0002_agent_limit.sql", string(sql))
	c := New(pool, t.TempDir())
	if s := status(t, c, "r1"); s.Phase != "Succeeded" || root(s).Name != "root" || root(s).Result.Text != "Old result." || s.Used.Tokens != 100 {
		t.Errorf("finished run %+v", s)
	}
	if s := status(t, c, "r2"); s.Phase != "Running" || s.Used.Tokens != 850 || s.Used.Turns != 3 || root(s).Agent != "r2/writer-0" {
		t.Errorf("active run %+v", s)
	}
	a, err := c.StartAgent(ctx, only(t, c).AgentUID)
	if err != nil {
		t.Fatal(err)
	}
	ref := AgentRef{a.AgentUID, a.Epoch}
	v := work(t, c, ref).Conversations[0]
	turns, err := c.Turns(ctx, v.UID)
	if err != nil || len(turns) != 3 || turns[1].Text != "go on" || turns[2].Text != "Still thinking." || v.Reminder == "" {
		t.Errorf("turns %+v, %v; %+v", turns, err, v)
	}
	if r, err := c.Reserve(ctx, ref, v.UID, spec.Budget{Turns: 1}); err != nil || r.Over != nil {
		t.Errorf("%+v %v", r, err)
	}
	if err := c.FinishTask(ctx, ref, v.UID, Result{Text: "New result."}); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r2"); s.Phase != "Succeeded" {
		t.Errorf("status %+v", s)
	}
}

func TestChanged(t *testing.T) {
	c, _, a, ref := started(t, "")
	ch := c.Changed()
	c.CommitResult(ctx, ref, a.Conv, reply("x"))
	select {
	case <-ch:
		t.Error("a tool result gives nobody work")
	default:
	}
	c.FinishTask(ctx, ref, a.Conv, Result{Text: "x"})
	select {
	case <-ch:
	default:
		t.Error("the end of a task was not signalled")
	}
}

func TestRunOutcomesAudited(t *testing.T) {
	c, pool, _, _ := started(t, "")
	if err := c.CancelRun(ctx, by("c"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	started := 0
	for _, e := range entries(t, pool) {
		switch e.Action {
		case "agent.started":
			started++
			if e.Target.Name != "r1/writer-0" || e.Details["epoch"] != 1.0 {
				t.Errorf("entry %+v", e)
			}
		case "task.finished", "run.finished":
			if e.Outcome != "failed" || e.Details["phase"] != "Cancelled" {
				t.Errorf("%s of a cancelled run: %s %v", e.Action, e.Outcome, e.Details)
			}
		}
	}
	if started != 1 {
		t.Errorf("%d agent.started entries", started)
	}
}

func TestMigrateBlockedTask(t *testing.T) {
	sql, err := os.ReadFile("testdata/m1.sql")
	if err != nil {
		t.Fatal(err)
	}
	pool := dbtest.Upgraded(t, "0002_agent_limit.sql", string(sql)+"\nUPDATE tasks SET phase = 'Blocked', reason = 'No pen' WHERE phase IN ('Queued', 'Running');")
	if k := root(status(t, New(pool, t.TempDir()), "r2")); k.Reason != "AgentBlocked" || k.Note != "No pen" {
		t.Errorf("task %+v", k)
	}
}
