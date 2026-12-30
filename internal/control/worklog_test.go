package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"specter.dev/specter/internal/model"
)

func claim(c *Control, w worker, names ...string) ([]WorkItem, error) {
	var got []WorkItem
	err := c.ClaimWork(ctx, w.AgentRef, w.conv, "notes", names, func(all []WorkItem) model.Message {
		got = all
		return model.Message{Role: "tool"}
	})
	return got, err
}

func mustClaim(t *testing.T, c *Control, w worker, names ...string) []WorkItem {
	t.Helper()
	got, err := claim(c, w, names...)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func finishWork(c *Control, w worker, name, result string) error {
	return c.FinishWork(ctx, w.AgentRef, w.conv, "notes", []Finished{{name, result}})
}

// items lists the log as "name state holder".
func items(t *testing.T, c *Control, w worker, prefix, state string) []string {
	t.Helper()
	all, _, err := c.ListWork(ctx, w.AgentRef, w.conv, "notes", prefix, state)
	if err != nil {
		t.Fatal(err)
	}
	lines := []string{}
	for _, i := range all {
		lines = append(lines, i.Name+" "+i.State+" "+i.Holder)
	}
	return lines
}

func wantItems(t *testing.T, c *Control, w worker, want ...string) {
	t.Helper()
	if got := items(t, c, w, "", ""); !slices.Equal(got, want) && len(got)+len(want) > 0 {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestClaimAtOnce(t *testing.T) {
	c, _ := sharing(t)
	ws := []worker{workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b"), workerOf(t, c, "r1", "c")}
	for round := range 20 {
		var names []string
		for i := range 10 {
			names = append(names, fmt.Sprintf("%d/%d", round, i))
		}
		answers := make([][]WorkItem, len(ws))
		var wg sync.WaitGroup
		for i, w := range ws {
			wg.Go(func() {
				mine := slices.Clone(names)
				if i == 1 {
					slices.Reverse(mine)
				}
				var err error
				if answers[i], err = claim(c, w, mine...); err != nil {
					t.Error(err)
				}
				slices.SortFunc(answers[i], func(x, y WorkItem) int { return strings.Compare(x.Name, y.Name) })
			})
		}
		wg.Wait()
		for n := range names {
			yours, holder := 0, answers[0][n].Holder
			for i := range ws {
				got := answers[i][n]
				if got.Yours {
					yours++
				}
				if got.Holder != holder || got.Yours != (got.Holder == ws[i].address) || got.State != "claimed" || got.ClaimedAt.IsZero() {
					t.Errorf("%d: %+v, and the first was told %s", i, got, holder)
				}
			}
			if yours != 1 {
				t.Errorf("%s has %d holders", names[n], yours)
			}
		}
	}
}

func TestClaimAgain(t *testing.T) {
	c, _ := sharing(t)
	a, b := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b")
	first := mustClaim(t, c, a, " /Contact ")
	again := mustClaim(t, c, a, "/contact", "/CONTACT")
	if len(again) != 1 || !again[0].Yours || again[0].Name != "/Contact" || !again[0].ClaimedAt.Equal(first[0].ClaimedAt) {
		t.Errorf("%+v, then %+v", first, again)
	}
	if got := mustClaim(t, c, b, "/contact"); got[0].Yours || got[0].Holder != a.address {
		t.Errorf("got %+v", got)
	}
	for _, names := range [][]string{nil, {""}, {"a\nb"}, {strings.Repeat("x", 201)}, make([]string, 101)} {
		_, err := claim(c, a, names...)
		wantCode(t, err, "InvalidRequest")
	}
}

func TestDone(t *testing.T) {
	c, _ := sharing(t)
	a, b, l := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b"), workerOf(t, c, "r1", "l")
	mustClaim(t, c, a, "x", "y")
	if err := finishWork(c, a, "X", "see r12"); err != nil {
		t.Fatal(err)
	}
	for _, w := range []worker{a, b} {
		if got := mustClaim(t, c, w, "x")[0]; got.State != "done" || got.Holder != a.address || got.Result != "see r12" || got.DoneAt == nil || got.Yours {
			t.Errorf("got %+v", got)
		}
	}
	wantCode(t, c.ReleaseWork(ctx, a.AgentRef, a.conv, "notes", []string{"x"}), "NotHeld")
	wantCode(t, finishWork(c, a, "x", "again"), "NotHeld")
	wantCode(t, finishWork(c, a, "y", strings.Repeat("x", maxWorkResult+1)), "InvalidRequest")
	if err := c.ReleaseWork(ctx, a.AgentRef, a.conv, "notes", []string{"y"}, model.Message{Role: "tool"}); err != nil {
		t.Fatal(err)
	}
	wantItems(t, c, l, "x done "+a.address)
	mustClaim(t, c, b, "y", "other", "%")
	if got := items(t, c, l, "", "claimed"); len(got) != 3 {
		t.Errorf("claimed: %q", got)
	}
	if got := items(t, c, l, "OTH", ""); len(got) != 1 {
		t.Errorf("by prefix: %q", got)
	}
	if got := items(t, c, l, "%", ""); len(got) != 1 {
		t.Errorf("by a prefix that means something to SQL: %q", got)
	}
}

func TestNotHeld(t *testing.T) {
	c, _ := sharing(t)
	a, b := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b")
	mustClaim(t, c, a, "x", "y")
	mustClaim(t, c, b, "z")
	e := wantCode(t, c.FinishWork(ctx, a.AgentRef, a.conv, "notes", []Finished{{"x", ""}, {"z", ""}, {"never", ""}}), "NotHeld")
	if !strings.Contains(e.Message, b.address) || !strings.Contains(e.Message, "never") {
		t.Errorf("got %s", e.Message)
	}
	wantCode(t, c.ReleaseWork(ctx, a.AgentRef, a.conv, "notes", []string{"y", "z"}), "NotHeld")
	wantItems(t, c, a, "x claimed "+a.address, "y claimed "+a.address, "z claimed "+b.address)
}

// led is the shared team with a lead, which gives the readers tasks a, b and c.
func led(t *testing.T) (*Control, func(task string) worker) {
	t.Helper()
	c, _ := sharing(t, "  entrypoint: lead\n", "  entrypoint: lead\n")
	root := workerOf(t, c, "r1", "root")
	for _, name := range []string{"a", "b", "c"} {
		if err := c.CreateTask(ctx, root.AgentRef, root.conv, NewTask{Name: name, Assignee: "reader", Text: name}); err != nil {
			t.Fatal(err)
		}
	}
	tick(t, c)
	return c, func(task string) worker { return workerOf(t, c, "r1", task) }
}

func TestTaskEndReleases(t *testing.T) {
	c, at := led(t)
	root, a, b, d := at("root"), at("a"), at("b"), at("c")
	for i, w := range []worker{a, b, d} {
		mustClaim(t, c, w, fmt.Sprint("kept", i), fmt.Sprint("freed", i))
		if err := finishWork(c, w, fmt.Sprint("kept", i), ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.FinishTask(ctx, a.AgentRef, a.conv, Result{Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	if err := c.CancelTask(ctx, root.AgentRef, root.conv, "b"); err != nil {
		t.Fatal(err)
	}
	kept := []string{"kept0 done " + a.address, "kept1 done " + b.address, "kept2 done " + d.address}
	wantItems(t, c, root, append([]string{"freed2 claimed " + d.address}, kept...)...)
	if err := c.CreateTask(ctx, root.AgentRef, root.conv, NewTask{Name: "late", Assignee: "reader", Text: "x", Deadline: time.Second}); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	mustClaim(t, c, at("late"), "freed3")
	time.Sleep(1100 * time.Millisecond)
	tick(t, c) // which fails it at its deadline
	wantItems(t, c, root, append([]string{"freed2 claimed " + d.address}, kept...)...)
	// The run ends, and with it the task of a subtask.
	if err := c.CancelRun(ctx, by("cancel"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if n := number(t, c.db, `SELECT count(*) FROM work_items WHERE state = 'claimed'`); n != 0 {
		t.Errorf("%d claims outlive the run", n)
	}
	if n := number(t, c.db, `SELECT count(*) FROM work_items`); n != 3 {
		t.Errorf("%d items are left", n)
	}
}

func TestPausedKeeps(t *testing.T) {
	c, at := led(t)
	a, b := at("a"), at("b")
	mustClaim(t, c, a, "x")
	mustClaim(t, c, b, "y")
	if err := c.SetAgentState(ctx, a.AgentRef, "Paused", "BudgetExceeded"); err != nil {
		t.Fatal(err)
	}
	if err := c.BlockTask(ctx, b.AgentRef, b.conv, "no pen", nil); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	want := []string{"x claimed " + a.address, "y claimed " + b.address}
	wantItems(t, c, at("root"), want...)
	d := at("c")
	mustClaim(t, c, d, "z")
	again, err := c.StartAgent(ctx, d.UID)
	if err != nil {
		t.Fatal(err)
	}
	d.Epoch = again.Epoch
	if got := mustClaim(t, c, d, "z"); !got[0].Yours {
		t.Errorf("after a restart: %+v", got)
	}
}

func TestFailedAgentsClaim(t *testing.T) {
	c, at := led(t)
	root, a, b := at("root"), at("a"), at("b")
	mustClaim(t, c, a, "x")
	if err := c.SetAgentState(ctx, a.AgentRef, "Failed", "CrashLoop"); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	if k := taskOf(t, c, "a"); k.Phase != "Blocked" || k.Reason != "AgentFailed" {
		t.Fatalf("task %+v", k)
	}
	if got := mustClaim(t, c, b, "x"); got[0].Yours || got[0].Holder != a.address {
		t.Errorf("got %+v", got)
	}
	if err := c.CancelTask(ctx, root.AgentRef, root.conv, "a"); err != nil {
		t.Fatal(err)
	}
	if got := mustClaim(t, c, b, "x"); !got[0].Yours {
		t.Errorf("got %+v", got)
	}
	if err := finishWork(c, b, "x", "ok"); err != nil {
		t.Fatal(err)
	}
	wantItems(t, c, root, "x done "+b.address)
}

func TestSharedLogAcrossRuns(t *testing.T) {
	const tasks = 20
	plan := "  plan:\n"
	for i := range tasks {
		plan += fmt.Sprintf("    - {name: t%d, assignee: reader, input: X}\n", i)
	}
	c, _ := sharing(t, "  entrypoint: lead\n", plan, "count: 3", "count: 20", "workspaceRef: notes\n", "workspaceRef: notes\n      isolation: none\n")
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	var names []string
	for i := range 30 {
		names = append(names, fmt.Sprintf("%02d", i))
	}
	backwards := slices.Clone(names)
	slices.Reverse(backwards)
	limited, stop := context.WithTimeout(ctx, 60*time.Second)
	defer stop()
	workers := map[string][]worker{}
	for _, run := range []string{"r1", "r2"} {
		for i := range tasks {
			workers[run] = append(workers[run], workerOf(t, c, run, fmt.Sprintf("t%d", i)))
		}
	}
	var wg sync.WaitGroup
	for run, ws := range workers {
		order := names
		if run == "r2" {
			order = backwards
		}
		for i, w := range ws {
			wg.Go(func() {
				for round := range 3 {
					if err := c.ClaimWork(limited, w.AgentRef, w.conv, "notes", order[i%5:20+i%10], nil); err != nil {
						t.Errorf("%s %d, round %d: %v", run, i, round, err)
					}
				}
				if err := c.FinishTask(limited, w.AgentRef, w.conv, Result{Text: "ok"}); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	if n := number(t, c.db, `SELECT count(*) FROM work_items`); n != 0 {
		t.Errorf("%d claims outlive their tasks", n)
	}
	if s := status(t, c, "r1"); !ended(s.Phase) {
		tick(t, c)
		if s := status(t, c, "r1"); s.Phase != "Succeeded" {
			t.Errorf("r1 is %s", s.Phase)
		}
	}
}

func TestWorkLogAccess(t *testing.T) {
	c, _ := sharing(t)
	l, k := workerOf(t, c, "r1", "l"), workerOf(t, c, "r1", "k")
	wantItems(t, c, l)
	_, err := claim(c, l, "x")
	wantCode(t, err, "Denied")
	_, _, err = c.ListWork(ctx, k.AgentRef, k.conv, "notes", "", "")
	wantCode(t, err, "Denied")
}

func TestWorkInOtherConversations(t *testing.T) {
	c, _ := planned(t, crew+openRules+`  plan:
    - {name: l, assignee: lead, input: L}
    - {name: w, assignee: writer, input: W}
  workspaces:
    - workspaceRef: notes
      access: [{members: [lead, writer], files: write, collections: write, artifacts: write, workLog: claim}]
`, "", "---\napiVersion: specter/v1alpha1\nkind: Team\n", "---\napiVersion: specter/v1alpha1\nkind: Workspace\nmetadata: {name: notes}\nspec: {}\n---\napiVersion: specter/v1alpha1\nkind: Team\n")
	l := workerOf(t, c, "r1", "l")
	busy := workerOf(t, c, "r1", "w")
	mustSend(t, c, l.AgentRef, l.conv, Outgoing{To: "writer", Kind: "ask", Text: "one"})
	ref, conv := general(t, c, "r1/writer-1")
	g := worker{ref, conv, "r1/writer-1"}
	_, err := claim(c, g, "x")
	wantCode(t, err, "InvalidRequest")
	_, err = save(c, g, "x", "x", "")
	wantCode(t, err, "InvalidRequest")
	_, err = keep(c, g, "x", "x")
	wantCode(t, err, "InvalidRequest")
	wantItems(t, c, g)
	mustClaim(t, c, busy, "x")
	wantItems(t, c, g, "x claimed "+busy.address)
}
