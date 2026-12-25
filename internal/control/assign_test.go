package control

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/spec"
)

// delegating is a team whose lead may assign to and cancel the others.
const delegating = "  entrypoint: lead\n" + crew + openRules + "  hierarchy:\n    - {supervisor: lead, over: [writer, checker], powers: [assign, cancel]}\n    - {supervisor: checker, over: [writer], powers: [review]}\n"

func create(t *testing.T, c *Control, n NewTask) {
	t.Helper()
	ref, v := at(t, c, "root")
	if err := c.CreateTask(ctx, ref, v.UID, n); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
}

func TestCreateTask(t *testing.T) {
	c, pool := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "Write a", Data: json.RawMessage(`{"x": "\u0000"}`), ResultSchema: json.RawMessage(`{"title": "\u0000"}`)})
	a, root := taskOf(t, c, "a"), taskOf(t, c, "root")
	if a.Parent != "root" || a.Phase != "Running" || !a.Deadline.Equal(root.Deadline) || a.Input.Text != "Write a" {
		t.Errorf("task %+v", a)
	}
	if _, e := countOf(t, pool, "task.created"); e.Actor.Kind != "agent" || e.Actor.Name != "r1/lead-0" || e.Target.Name != "a" {
		t.Errorf("entry %+v", e)
	}
	create(t, c, NewTask{Name: "b", Assignee: "writer-0", Text: "b", Deadline: time.Hour, DependsOn: []string{"a"}})
	if b := taskOf(t, c, "b"); b.Phase != "Pending" || time.Until(b.Deadline) > time.Hour {
		t.Errorf("task %+v", b)
	}
	create(t, c, NewTask{Name: "c", Assignee: "r1/writer-1", Text: "c"})
	create(t, c, NewTask{Name: "d", Assignee: "writer-1", Text: "d"})
	if x, d := taskOf(t, c, "c"), taskOf(t, c, "d"); x.Agent != "r1/writer-1" || d.Phase != "Queued" {
		t.Errorf("tasks %+v, %+v", x, d)
	}
}

func TestCreateTaskRefused(t *testing.T) {
	c, pool := planned(t, delegating, "")
	if _, err := pool.Exec(ctx, `UPDATE tasks SET budget = '{"tokens": 5000}'`); err != nil {
		t.Fatal(err)
	}
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a", Budget: spec.Budget{Tokens: 3000}})
	ref, v := at(t, c, "root")
	wref, w := at(t, c, "a")
	wantCode(t, c.CreateTask(ctx, wref, w.UID, NewTask{Name: "x", Assignee: "checker", Text: "x"}), "Denied")
	for _, tt := range []struct {
		n    NewTask
		code string
	}{
		{NewTask{Name: "x", Assignee: "nobody"}, "NotFound"},
		{NewTask{Name: "x", Assignee: "lead"}, "Denied"},
		{NewTask{Name: "a", Assignee: "writer"}, "InvalidRequest"},
		{NewTask{Name: "root", Assignee: "writer"}, "InvalidRequest"},
		{NewTask{Name: "Not a name", Assignee: "writer"}, "InvalidRequest"},
		{NewTask{Name: "x", Assignee: "writer", DependsOn: []string{"y"}}, "NotFound"},
		{NewTask{Name: "x", Assignee: "writer", DependsOn: []string{"root"}}, "NotFound"}, // it would wait for itself
		{NewTask{Name: "x", Assignee: "writer", Budget: spec.Budget{Tokens: 2001}}, "BudgetExceeded"},
		{NewTask{Name: "x", Assignee: "writer", Deadline: 48 * time.Hour}, "InvalidRequest"},
		{NewTask{Name: "x", Assignee: "writer", ResultSchema: json.RawMessage(`{"type": 5}`)}, "InvalidRequest"},
		{NewTask{Name: "x", Assignee: "writer", Review: &spec.Review{By: "lead"}}, "InvalidRequest"}, // it has no review power
		{NewTask{Name: "x", Assignee: "checker", Review: &spec.Review{By: "nobody"}}, "InvalidRequest"},
	} {
		tt.n.Text = "x"
		if err := c.CreateTask(ctx, ref, v.UID, tt.n); Code(err) != tt.code {
			t.Errorf("%+v: %v, want %s", tt.n, err, tt.code)
		}
	}
	if n := len(status(t, c, "r1").Tasks); n != 2 {
		t.Errorf("%d tasks", n)
	}
	create(t, c, NewTask{Name: "x", Assignee: "writer", Text: "x", Budget: spec.Budget{Tokens: 2000}})
}

func TestCannotFinishWithSubtasks(t *testing.T) {
	c, _ := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	create(t, c, NewTask{Name: "b", Assignee: "writer", Text: "b"})
	ref, v := at(t, c, "root")
	e := wantCode(t, c.FinishTask(ctx, ref, v.UID, Result{Text: "x"}), "SubtasksOpen")
	if !strings.Contains(e.Message, "a, b") || taskOf(t, c, "root").Phase != "Running" {
		t.Errorf("%s", e.Message)
	}
	if n := readAll(t, c, ref, v.UID); n != "" {
		t.Errorf("reminded while subtasks are running: %q", n)
	}
	finish(t, c, "a", Result{Text: "x"})
	finish(t, c, "b", Result{Text: "x"})
	finish(t, c, "root", Result{Text: "x"})
	if s := status(t, c, "r1"); s.Phase != "Succeeded" {
		t.Errorf("status %+v", s)
	}
}

func notices(t *testing.T, c *Control, task string) string {
	t.Helper()
	ref, v := at(t, c, task)
	var all []string
	for _, u := range unreadIn(t, c, ref, v.UID) {
		all = append(all, u.Text)
	}
	return strings.Join(all, "\n---\n")
}

func TestCreatorIsTold(t *testing.T) {
	c, pool := planned(t, delegating, "")
	for _, name := range []string{"a", "b"} {
		create(t, c, NewTask{Name: name, Assignee: "writer", Text: name})
	}
	finish(t, c, "a", Result{Text: "Text of a.", Data: json.RawMessage(`{"n":1}`)})
	if got := notices(t, c, "root"); got != "Notice from Specter:\nTask a has succeeded. Its result:\nText of a.\n\nData:\n{\"n\":1}" {
		t.Error(got)
	}
	ref, v := at(t, c, "root")
	readAll(t, c, ref, v.UID)
	wref, w := at(t, c, "b")
	if err := c.BlockTask(ctx, wref, w.UID, "Which style?", nil); err != nil {
		t.Fatal(err)
	}
	if got := notices(t, c, "root"); strings.Count(got, "Task b") != 1 || !strings.Contains(got, "blocked: Which style?") {
		t.Error(got)
	}
	if n := readAll(t, c, ref, v.UID); !strings.Contains(n, "Blocked subtasks: b") {
		t.Errorf("reminder %q", n)
	}
	expire(t, c, pool, "b")
	if got := notices(t, c, "root"); !strings.Contains(got, "Task b has failed: DeadlineExceeded") {
		t.Error(got)
	}
}

// A subtask that waits for a blocked one is not a reason to wait as well.
func TestPendingBehindBlocked(t *testing.T) {
	c, _ := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	create(t, c, NewTask{Name: "b", Assignee: "writer", Text: "b", DependsOn: []string{"a"}})
	ref, v := at(t, c, "root")
	if n := readAll(t, c, ref, v.UID); n != "" {
		t.Errorf("reminder %q", n)
	}
	wref, w := at(t, c, "a")
	c.BlockTask(ctx, wref, w.UID, "Help", nil)
	if n := readAll(t, c, ref, v.UID); n == "" {
		t.Error("no reminder, though nothing can go on")
	}
}

func TestCancelCascades(t *testing.T) {
	c, pool := planned(t, delegating, "")
	for _, name := range []string{"a", "b", "c"} {
		create(t, c, NewTask{Name: name, Assignee: "checker", Text: name})
	}
	within(t, pool, "b", "a")
	within(t, pool, "c", "b")
	ref, v := at(t, c, "root")
	wantCode(t, c.CancelTask(ctx, ref, v.UID, "b"), "NotFound") // not its own subtask
	if err := c.CancelTask(ctx, ref, v.UID, "a"); err != nil {
		t.Fatal(err)
	}
	if got := phases(t, c); got != "root Running, a Cancelled, b Cancelled, c Cancelled" {
		t.Error(got)
	}
	if n, e := countOf(t, pool, "task.finished"); n != 3 || e.Actor.Name != "r1/lead-0" {
		t.Errorf("%d entries, last %+v", n, e)
	}
	if got := notices(t, c, "root"); got != "" {
		t.Errorf("the lead was told what it did itself: %s", got)
	}
	wantCode(t, c.CancelTask(ctx, ref, v.UID, "a"), "InvalidRequest")
}

func TestTaskStatus(t *testing.T) {
	c, _ := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	create(t, c, NewTask{Name: "b", Assignee: "checker", Text: "b"})
	names := func(ref AgentRef, conversation string) string {
		ts, err := c.TaskStatus(ctx, ref, conversation)
		if err != nil {
			t.Fatal(err)
		}
		var all []string
		for _, k := range ts {
			all = append(all, k.Name)
		}
		return strings.Join(all, " ")
	}
	ref, v := at(t, c, "root")
	wref, w := at(t, c, "a")
	if x, y := names(ref, v.UID), names(wref, w.UID); x != "root a b" || y != "a" {
		t.Errorf("%q, %q", x, y)
	}
	kref, k := at(t, c, "b")
	mustSend(t, c, wref, w.UID, Outgoing{To: "checker", Kind: "tell", Text: "x"})
	mustSend(t, c, kref, k.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "x"})
	_, g := general(t, c, "r1/writer-0")
	if got := names(wref, g); got != "a" {
		t.Errorf("%q", got)
	}
}

// A lead that waits for its subtasks can take another task.
func TestLeadIsNotLockedUp(t *testing.T) {
	c, pool := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	another := func(name string) {
		if _, err := pool.Exec(ctx, `INSERT INTO tasks (uid, run_uid, name, position, member, parent_uid, phase, input, deadline, created_at)
			SELECT gen_random_uuid(), run_uid, $1, 9, 'lead', uid, 'Queued', '{}', deadline, now() FROM tasks WHERE name = 'a'`, name); err != nil {
			t.Fatal(err)
		}
		tick(t, c)
	}
	another("x")
	if p := taskOf(t, c, "x").Phase; p != "Queued" {
		t.Fatalf("x is %s though the lead is at work", p)
	}
	ref, v := at(t, c, "root")
	readAll(t, c, ref, v.UID)
	tick(t, c)
	if p := taskOf(t, c, "x").Phase; p != "Running" {
		t.Errorf("x is %s though the lead only waits", p)
	}
}

// A limit is fixed, so a message cannot make the task go on.
func TestBudgetStaysBlocked(t *testing.T) {
	c, pool := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	wref, w := at(t, c, "a")
	limit := &Limit{Level: "role", Field: "turns", Used: 10, Max: 10}
	for range 2 {
		if err := c.BlockTask(ctx, wref, w.UID, "BudgetExceeded", limit); err != nil {
			t.Fatal(err)
		}
	}
	if got := notices(t, c, "root"); strings.Count(got, "Task a") != 1 || !strings.Contains(got, "role's limit of 10 turns") {
		t.Error(got)
	}
	ref, v := at(t, c, "root")
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "Go on"})
	if a := taskOf(t, c, "a"); a.Phase != "Blocked" || len(unreadIn(t, c, wref, w.UID)) != 0 {
		t.Errorf("task %+v", a)
	}
	if n, _ := countOf(t, pool, "task.blocked"); n != 1 {
		t.Errorf("%d task.blocked entries", n)
	}
}
