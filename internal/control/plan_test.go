package control

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"specter/api"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/spec"
)

// small decodes the small team, with text replaced. If teamSpec is not empty,
// it takes the place of the team's spec.
func small(t *testing.T, teamSpec string, replace ...string) []*spec.Object {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/small-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer(replace...).Replace(string(b))
	if teamSpec != "" {
		text = text[:strings.Index(text, "kind: Team\n")] + "kind: Team\nmetadata: {name: small}\nspec:\n" + teamSpec
	}
	return decode(t, text)
}

const crew = `  members:
    - {name: lead, roleRef: lead}
    - {name: writer, roleRef: writer, count: 2}
    - {name: checker, roleRef: checker}
`

func smallRun(name, extra string) string {
	return "apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: " + name + "}\nspec: {teamRef: small, task: {input: {text: Say hello}}" + extra + "}\n"
}

func planned(t *testing.T, teamSpec, runExtra string, replace ...string) (*Control, *pgxpool.Pool) {
	t.Helper()
	c, pool := setup(t)
	apply(t, c, "defs", small(t, teamSpec, replace...))
	apply(t, c, "run", decode(t, smallRun("r1", runExtra)))
	return c, pool
}

func tick(t *testing.T, c *Control) {
	t.Helper()
	runs, err := c.ActiveRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range runs {
		if err := c.Reconcile(ctx, r, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}

func taskOf(t *testing.T, c *Control, name string) api.Task {
	t.Helper()
	s := status(t, c, "r1")
	i := slices.IndexFunc(s.Tasks, func(t api.Task) bool { return t.Name == name })
	if i < 0 {
		t.Fatalf("no task %s: %+v", name, s.Tasks)
	}
	return s.Tasks[i]
}

// refOf gives the current start of an agent, which is made if there is none.
func refOf(t *testing.T, c *Control, address string) AgentRef {
	t.Helper()
	for _, a := range status(t, c, "r1").Agents {
		if a.Address != address {
			continue
		}
		if a.State == "Pending" || a.Epoch == 0 {
			b, err := c.StartAgent(ctx, a.UID)
			if err != nil {
				t.Fatal(err)
			}
			return AgentRef{a.UID, b.Epoch}
		}
		return AgentRef{a.UID, a.Epoch}
	}
	t.Fatalf("no agent %s", address)
	return AgentRef{}
}

// at finds the open conversation of a running task.
func at(t *testing.T, c *Control, task string) (AgentRef, Conversation) {
	t.Helper()
	ref := refOf(t, c, taskOf(t, c, task).Agent)
	for _, v := range work(t, c, ref).Conversations {
		if v.Kind == "task" && v.Task.Name == task {
			return ref, v
		}
	}
	t.Fatalf("task %s has no open conversation", task)
	return ref, Conversation{}
}

func finish(t *testing.T, c *Control, task string, r Result) {
	t.Helper()
	ref, v := at(t, c, task)
	if err := c.FinishTask(ctx, ref, v.UID, r); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
}

// expire fails one task at its deadline.
func expire(t *testing.T, c *Control, pool *pgxpool.Pool, task string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE tasks SET deadline = now() - interval '1 second' WHERE name = $1`, task); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
}

func phases(t *testing.T, c *Control) string {
	t.Helper()
	var all []string
	for _, k := range status(t, c, "r1").Tasks {
		all = append(all, k.Name+" "+k.Phase)
	}
	return strings.Join(all, ", ")
}

const abc = crew + `  plan:
    - {name: c, assignee: checker, input: Compare, dependsOn: [a, b]}
    - {name: a, assignee: writer, input: One}
    - {name: b, assignee: writer, input: Two}
`

func TestPlanOrder(t *testing.T) {
	c, _ := planned(t, abc, "")
	if got := phases(t, c); got != "c Pending, a Running, b Running" {
		t.Fatal(got)
	}
	finish(t, c, "a", Result{Text: "First."})
	if got := phases(t, c); got != "c Pending, a Succeeded, b Running" {
		t.Fatal(got)
	}
	finish(t, c, "b", Result{Text: "Second.", Data: json.RawMessage(`{"n": 2}`)})
	_, v := at(t, c, "c")
	want := []Outcome{{Name: "a", Phase: "Succeeded", Result: &Result{Text: "First."}}, {Name: "b", Phase: "Succeeded", Result: &Result{Text: "Second.", Data: json.RawMessage(`{"n": 2}`)}}}
	if !sameJSON(v.Task.Input.Results, want) || v.Task.Input.Text != "Compare" {
		t.Errorf("input %+v", v.Task.Input)
	}
}

func TestPlanThenEntrypoint(t *testing.T) {
	c, _ := planned(t, "  entrypoint: lead\n"+abc, "")
	if got := phases(t, c); got != "root Pending, c Pending, a Running, b Running" {
		t.Fatal(got)
	}
	if p := taskOf(t, c, "a").Parent; p != "root" {
		t.Errorf("parent %q", p)
	}
	for _, name := range []string{"a", "b", "c"} {
		finish(t, c, name, Result{Text: "Result of " + name})
	}
	_, v := at(t, c, "root")
	if r := v.Task.Input.Results; len(r) != 3 || v.Task.Input.Text != "Say hello" {
		t.Errorf("input %+v", v.Task.Input)
	}
	finish(t, c, "root", Result{Text: "All done."})
	if s := status(t, c, "r1"); s.Phase != "Succeeded" || s.Result == nil || s.Result.Text != "All done." {
		t.Errorf("status %+v", s)
	}
}

func TestPlanResult(t *testing.T) {
	c, _ := planned(t, crew+`  plan:
    - {name: a, assignee: writer, input: One}
    - {name: x, assignee: writer, input: X, dependsOn: [a]}
    - {name: y, assignee: checker, input: Y, dependsOn: [a]}
`, "")
	finish(t, c, "a", Result{Text: "Not final."})
	finish(t, c, "x", Result{Text: "Text of x.", Data: json.RawMessage(`1`)})
	if s := status(t, c, "r1"); s.Phase != "Running" || s.Result != nil {
		t.Errorf("status %+v", s)
	}
	finish(t, c, "y", Result{Text: "Text of y.", Data: json.RawMessage(`[2]`)})
	s := status(t, c, "r1")
	if s.Phase != "Succeeded" || s.Result.Text != "## x\n\nText of x.\n\n## y\n\nText of y." || !sameJSON(s.Result.Data, map[string]any{"x": 1, "y": []int{2}}) {
		t.Errorf("status %+v, result %+v", s, s.Result)
	}
	if s.Agents[0].State != "Stopped" {
		t.Errorf("agents %+v", s.Agents)
	}
}

func TestDependencyFails(t *testing.T) {
	c, pool := planned(t, strings.Replace(abc, "dependsOn: [a, b]", "dependsOn: [a]", 1), "")
	expire(t, c, pool, "a")
	if got := phases(t, c); got != "c Failed, a Failed, b Running" {
		t.Fatal(got)
	}
	if r := taskOf(t, c, "c").Reason; r != "DependencyFailed" {
		t.Errorf("reason %s", r)
	}
	finish(t, c, "b", Result{Text: "Second."})
	if s := status(t, c, "r1"); s.Phase != "Failed" || s.Reason != "TaskFailed" {
		t.Errorf("status %+v", s)
	}
}

// The entrypoint's task contains the planned ones, so it must not end early.
func TestDependencyFailsUnderRoot(t *testing.T) {
	c, pool := planned(t, "  entrypoint: lead\n"+abc, "")
	expire(t, c, pool, "a")
	if got := phases(t, c); got != "root Pending, c Failed, a Failed, b Running" {
		t.Fatal(got)
	}
	finish(t, c, "b", Result{Text: "Second."})
	if s := status(t, c, "r1"); s.Phase != "Failed" || s.Reason != "DependencyFailed" {
		t.Errorf("status %+v", s)
	}
}

func TestRunAnyway(t *testing.T) {
	c, pool := planned(t, strings.Replace(abc, "dependsOn: [a, b]", "dependsOn: [a, b], onDependencyFailure: run", 1), "")
	expire(t, c, pool, "a")
	if p := taskOf(t, c, "c").Phase; p != "Pending" {
		t.Fatalf("c is %s before b has ended", p)
	}
	finish(t, c, "b", Result{Text: "Second.\x00"})
	_, v := at(t, c, "c")
	if r := v.Task.Input.Results; len(r) != 2 || r[0].Phase != "Failed" || r[0].Reason != "DeadlineExceeded" || r[0].Result != nil || r[1].Result.Text != "Second.\x00" {
		t.Errorf("results %+v", r)
	}
}

func TestPlacement(t *testing.T) {
	c, _ := planned(t, crew+"  plan:\n    - {name: p, assignee: writer, input: P}\n    - {name: q, assignee: writer, input: Q}\n    - {name: s, assignee: writer, input: S}\n", "")
	if a, b := taskOf(t, c, "p").Agent, taskOf(t, c, "q").Agent; a != "r1/writer-0" || b != "r1/writer-1" || taskOf(t, c, "s").Phase != "Queued" {
		t.Fatalf("%s, %s, %s", a, b, phases(t, c))
	}
	finish(t, c, "q", Result{Text: "x"})
	if s := taskOf(t, c, "s"); s.Agent != "r1/writer-1" || s.Phase != "Running" {
		t.Errorf("task %+v", s)
	}
}

func TestPausedRunPlacesNothing(t *testing.T) {
	c, _ := planned(t, abc, ", paused: true")
	tick(t, c)
	if got := phases(t, c); got != "c Pending, a Queued, b Queued" {
		t.Fatal(got)
	}
	if err := c.ResumeRun(ctx, by("r"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if got := phases(t, c); got != "c Pending, a Running, b Running" {
		t.Error(got)
	}
}

func dump(t *testing.T, pool *pgxpool.Pool) (all []string) {
	t.Helper()
	for _, table := range []string{"runs", "agents", "tasks", "conversations", "inbox", "reviews", "timers", "audit_entries"} {
		rows, err := pool.Query(ctx, `SELECT row_to_json(x)::text FROM `+table+` x`)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		all = append(all, got...)
	}
	return all
}

func TestReconcileTwice(t *testing.T) {
	c, pool := planned(t, abc, "")
	expire(t, c, pool, "a")
	before, changed := dump(t, pool), c.Changed()
	tick(t, c)
	if after := dump(t, pool); !reflect.DeepEqual(before, after) {
		t.Errorf("changed from\n%s\nto\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
	select {
	case <-changed:
		t.Error("a change was signalled, which would make the controller spin")
	default:
	}
}

func TestParametersFilled(t *testing.T) {
	team := "  entrypoint: lead\n" + crew + `  parameters:
    - {name: tone, default: plain}
    - {name: size}
  plan:
    - {name: a, assignee: writer, input: "{{param.tone}}, {{param.size}}: {{run.input}}"}
`
	c, _ := setup(t)
	apply(t, c, "defs", small(t, team))
	apply(t, c, "run", decode(t, strings.Replace(smallRun("r1", ", parameters: {size: '{{param.tone}}'}"), "Say hello", "'Be {{param.tone}} {{x}}'", 1)))
	if got := taskOf(t, c, "a").Input.Text; got != "plain, {{param.tone}}: Be plain {{x}}" {
		t.Errorf("planned input %q", got)
	}
	if got := taskOf(t, c, "root").Input.Text; got != "Be plain {{x}}" {
		t.Errorf("run input %q", got)
	}
	apply(t, c, "edit", small(t, strings.Replace(team, "default: plain", "default: formal", 1)))
	tick(t, c)
	if got := taskOf(t, c, "root").Input.Text; got != "Be plain {{x}}" {
		t.Errorf("after an edit: %q", got)
	}
}

func TestAgentFailed(t *testing.T) {
	c, _ := planned(t, abc, "")
	ref, _ := at(t, c, "a")
	if err := c.SetAgentState(ctx, ref, "Failed", "CrashLimit"); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	if a := taskOf(t, c, "a"); a.Phase != "Blocked" || a.Reason != "AgentFailed" {
		t.Fatalf("task %+v", a)
	}
	if err := c.ResumeRun(ctx, by("r"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if a := taskOf(t, c, "a"); a.Phase != "Running" || a.Reason != "" {
		t.Fatalf("task %+v", a)
	}
	if _, v := at(t, c, "a"); v.Resting || v.Reminder == "" {
		t.Errorf("conversation %+v", v)
	}
	finish(t, c, "a", Result{Text: "x"})
	if p := taskOf(t, c, "a").Phase; p != "Succeeded" {
		t.Error(p)
	}
}

func TestQueuedPassesOverFailedAgents(t *testing.T) {
	c, _ := planned(t, crew+"  plan:\n    - {name: p, assignee: writer, input: P}\n    - {name: q, assignee: writer, input: Q}\n    - {name: s, assignee: writer, input: S}\n", "")
	ref, _ := at(t, c, "p")
	c.SetAgentState(ctx, ref, "Failed", "CrashLimit")
	tick(t, c)
	if p := taskOf(t, c, "s").Phase; p != "Queued" {
		t.Fatal(p)
	}
	finish(t, c, "q", Result{Text: "x"})
	if a := taskOf(t, c, "s").Agent; a != "r1/writer-1" {
		t.Error(a)
	}
}

func TestTaskBudget(t *testing.T) {
	c, _ := planned(t, strings.Replace(abc, "input: One", "input: One, budget: {tokens: 3000}", 1), "")
	ref, v := at(t, c, "a")
	reserve(t, c, ref, v.UID, 2500)
	r, err := c.Reserve(ctx, ref, v.UID, spec.Budget{Tokens: 600})
	if err != nil || r.Over == nil || *r.Over != (Limit{Level: "task", Field: "tokens", Used: 2500, Max: 3000}) {
		t.Fatalf("%+v %v", r.Over, err)
	}
	if err := c.BlockTask(ctx, ref, v.UID, "BudgetExceeded", r.Over); err != nil {
		t.Fatal(err)
	}
	if a := taskOf(t, c, "a"); a.Phase != "Blocked" || a.Limit == nil || a.Limit.Level != "task" {
		t.Errorf("task %+v", a)
	}
	ref, v = at(t, c, "b")
	reserve(t, c, ref, v.UID, 5000)
}

// What a subtask used, or may still use, counts toward its parent's budget.
func TestBudgetOfParent(t *testing.T) {
	c, pool := planned(t, "  entrypoint: lead\n"+strings.Replace(abc, "input: One", "input: One, budget: {tokens: 3000}", 1), "")
	if _, err := pool.Exec(ctx, `UPDATE tasks SET budget = '{"tokens": 5000}' WHERE name = 'root'`); err != nil {
		t.Fatal(err)
	}
	refB, b := at(t, c, "b")
	reserve(t, c, refB, b.UID, 1500) // 3000 are kept for a
	r, err := c.Reserve(ctx, refB, b.UID, spec.Budget{Tokens: 600})
	if err != nil || r.Over == nil || *r.Over != (Limit{Level: "task", Task: "root", Field: "tokens", Used: 4500, Max: 5000}) {
		t.Fatalf("%+v %v", r.Over, err)
	}
	refA, a := at(t, c, "a")
	id := reserve(t, c, refA, a.UID, 2000) // within what was kept
	if err := c.CommitFailure(ctx, refA, id, false, 0); err != nil {
		t.Fatal(err)
	}
	finish(t, c, "a", Result{Text: "x"})
	reserve(t, c, refB, b.UID, 3000) // a used nothing
}

func TestCancelPlan(t *testing.T) {
	c, pool := planned(t, abc, "")
	if err := c.CancelRun(ctx, by("c"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Cancelled" || phases(t, c) != "c Cancelled, a Cancelled, b Cancelled" {
		t.Errorf("status %+v", s)
	}
	if got := strings.Join(actions(t, pool), " "); strings.Count(got, "task.finished") != 3 || strings.Count(got, "run.finished") != 1 {
		t.Error(got)
	}
}

// A8: a run keeps the definitions it started with.
func TestApplyDuringRun(t *testing.T) {
	c, _ := planned(t, abc, "")
	edited := strings.Replace(abc, "    - {name: checker, roleRef: checker}\n", "    - {name: checker, roleRef: checker}\n    - {name: editor, roleRef: editor}\n", 1)
	role := decode(t, "apiVersion: specter/v1alpha1\nkind: Role\nmetadata: {name: editor}\nspec: {description: Edits., prompt: {text: Edit.}, model: {endpointRef: scripted, name: test-model}}\n")
	apply(t, c, "edit", append(small(t, edited), role...))
	apply(t, c, "run2", decode(t, smallRun("r2", "")))
	tick(t, c)
	if n, m := len(status(t, c, "r1").Agents), len(status(t, c, "r2").Agents); n != 4 || m != 5 {
		t.Errorf("%d and %d agents", n, m)
	}
	for _, name := range []string{"a", "b", "c"} {
		finish(t, c, name, Result{Text: "x"})
	}
	if s := status(t, c, "r1"); s.Phase != "Succeeded" {
		t.Errorf("status %+v", s)
	}
}
