package control

import (
	"os"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/spec"
)

// alone is a team that never waits for a person.
const alone = "  interactive: false\n"

func TestInteractiveIsPinned(t *testing.T) {
	c, pool := setup(t)
	set := func(key string, yes bool) {
		objs := example(t)
		for _, o := range objs {
			if team, ok := o.Spec.(*spec.Team); ok {
				team.Interactive = yes
			}
		}
		apply(t, c, key, objs)
	}
	set("a", false)
	apply(t, c, "r1", decode(t, runYAML("r1", "")))
	set("b", true)
	apply(t, c, "r2", decode(t, runYAML("r2", "")))
	if status(t, c, "r1").Interactive || !status(t, c, "r2").Interactive {
		t.Error("a run does not keep what its team said when it started")
	}
	got := map[any]bool{}
	for _, e := range entriesOf(t, pool, "run.created") {
		got[e.Details["interactive"]] = true
	}
	if !got[true] || !got[false] {
		t.Errorf("audited %v", got)
	}
}

func TestMigrateKeepsRunsInteractive(t *testing.T) {
	sql, err := os.ReadFile("testdata/m1.sql")
	if err != nil {
		t.Fatal(err)
	}
	pool := dbtest.Upgraded(t, "0002_agent_limit.sql", string(sql)+"\nUPDATE tasks SET phase = 'Blocked', reason = 'No pen' WHERE phase IN ('Queued', 'Running');")
	c := New(pool, t.TempDir())
	s := status(t, c, "r2")
	if err := c.Reconcile(ctx, s.UID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s = status(t, c, "r2"); !s.Interactive || root(s).Phase != "Blocked" && !strings.Contains(root(s).Reason, "Deadline") {
		t.Errorf("%+v", s)
	}
}

func block(t *testing.T, c *Control, task, reason string, over *Limit) {
	t.Helper()
	ref, v := at(t, c, task)
	if err := c.BlockTask(ctx, ref, v.UID, reason, over); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
}

func wantFailed(t *testing.T, c *Control, task, reason string) Task {
	t.Helper()
	k := taskOf(t, c, task)
	if k.Phase != "Failed" || k.Reason != reason {
		t.Fatalf("task %+v", k)
	}
	return k
}

func TestRootFails(t *testing.T) {
	c, pool := planned(t, alone+delegating, "")
	block(t, c, "root", "No pen", nil)
	if k := wantFailed(t, c, "root", "AgentBlocked"); k.Note != "No pen" {
		t.Errorf("note %q", k.Note)
	}
	if s := status(t, c, "r1"); s.Phase != "Failed" || s.Reason != "AgentBlocked" {
		t.Errorf("run %s %s", s.Phase, s.Reason)
	}
	var open int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM conversations WHERE open`).Scan(&open); err != nil || open != 0 {
		t.Errorf("%d open conversations, %v", open, err)
	}
}

func TestStopReasonsFail(t *testing.T) {
	for _, reason := range []string{ModelRefused, ReplyTooLong, ContextFull, ToolUnavailable, noProgress} {
		t.Run(reason, func(t *testing.T) {
			c, _ := planned(t, alone+delegating, "")
			ref, v := at(t, c, "root")
			var err error
			if reason == noProgress {
				err = c.BlockTask(ctx, ref, v.UID, reason, nil)
			} else {
				err = c.StopTask(ctx, ref, v.UID, reason)
			}
			if err != nil {
				t.Fatal(err)
			}
			wantFailed(t, c, "root", reason)
		})
	}
}

func TestCreatorHelps(t *testing.T) {
	c, _ := planned(t, alone+delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	ref, v := at(t, c, "root")
	for round := 1; round <= maxBlocks; round++ {
		block(t, c, "a", "Which style?", nil)
		if a := taskOf(t, c, "a"); a.Phase != "Blocked" {
			t.Fatalf("round %d: %+v", round, a)
		}
		if got := notices(t, c, "root"); !strings.Contains(got, "Task a is blocked: Which style?") {
			t.Error(got)
		}
		mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "Plain."})
		if a := taskOf(t, c, "a"); a.Phase != "Running" {
			t.Fatalf("round %d: %+v", round, a)
		}
		wref, w := at(t, c, "a")
		readAll(t, c, wref, w.UID)
	}
	block(t, c, "a", "Which style?", nil)
	wantFailed(t, c, "a", "AgentBlocked")
	if s := status(t, c, "r1"); s.Phase != "Running" {
		t.Errorf("the run is %s", s.Phase)
	}
}

func TestCreatorCannotReach(t *testing.T) {
	quiet := strings.Replace(delegating, "from: [lead, writer, checker]", "from: [writer, checker]", 1)
	c, _ := planned(t, alone+quiet, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	block(t, c, "a", "Which style?", nil)
	wantFailed(t, c, "a", "AgentBlocked")
	if got := notices(t, c, "root"); !strings.Contains(got, "Task a has failed: Which style?") {
		t.Error(got)
	}
}

func TestLimitFails(t *testing.T) {
	c, _ := planned(t, alone+delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	block(t, c, "a", "BudgetExceeded", &Limit{Level: "task", Field: "turns", Used: 10, Max: 10})
	if k := wantFailed(t, c, "a", "BudgetExceeded"); k.Limit == nil || k.Limit.Max != 10 {
		t.Errorf("limit %+v", k.Limit)
	}
	if got := notices(t, c, "root"); !strings.Contains(got, "Task a has failed: it reached the task's limit of 10 turns") {
		t.Error(got)
	}
}

func TestReviewsFail(t *testing.T) {
	t.Run("rejected", func(t *testing.T) {
		c, _ := planned(t, alone+reviewed, "")
		for range 3 {
			finish(t, c, "a", Result{Text: "x"})
			decide(t, c, "a", false, "No good.")
		}
		wantFailed(t, c, "a", reviewRejected)
		wantFailed(t, c, "b", "DependencyFailed")
		if s := status(t, c, "r1"); s.Phase != "Failed" {
			t.Error(s.Phase)
		}
	})
	t.Run("stalled", func(t *testing.T) {
		c, _ := planned(t, alone+reviewed, "")
		finish(t, c, "a", Result{Text: "x"})
		ref, v := reviewOf(t, c, "a", "r1/checker-0")
		if err := c.BlockTask(ctx, ref, v.UID, noProgress, nil); err != nil {
			t.Fatal(err)
		}
		tick(t, c)
		wantFailed(t, c, "a", reviewStalled)
	})
}

// What others had to do with a task does not hang when it fails.
func TestFailedTaskLetsGo(t *testing.T) {
	c, pool := planned(t, alone+everyone, "")
	within(t, pool, "w0", "l")
	lref, l := at(t, c, "l")
	wref, w := at(t, c, "w0")
	q := mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "Ready?"})
	readAll(t, c, wref, w.UID)
	mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "Hurry."})
	block(t, c, "w0", "BudgetExceeded", &Limit{Level: "role", Field: "turns", Used: 10, Max: 10})
	wantFailed(t, c, "w0", "BudgetExceeded")
	if got, done := answers(t, c, lref, l.UID, q.Number); !done || len(got) != 1 || got[0].Error != "RecipientFailed" {
		t.Errorf("answers %+v", got)
	}
	gref, g := general(t, c, "r1/writer-0")
	if got := unreadIn(t, c, gref, g); len(got) != 1 || !strings.Contains(got[0].Text, "Hurry.") {
		t.Errorf("unread %+v", got)
	}
}

func TestFailedTaskFreesClaims(t *testing.T) {
	c, _ := sharing(t, "  entrypoint: lead\n", alone+"  entrypoint: lead\n")
	root := workerOf(t, c, "r1", "root")
	if err := c.CreateTask(ctx, root.AgentRef, root.conv, NewTask{Name: "a", Assignee: "reader", Text: "a"}); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	mustClaim(t, c, workerOf(t, c, "r1", "a"), "page")
	block(t, c, "a", "BudgetExceeded", &Limit{Level: "role", Field: "turns", Used: 10, Max: 10})
	wantFailed(t, c, "a", "BudgetExceeded")
	var held int
	if err := c.db.QueryRow(ctx, `SELECT count(*) FROM work_items WHERE state = 'claimed'`).Scan(&held); err != nil || held != 0 {
		t.Errorf("%d claims, %v", held, err)
	}
}

// A lead that does nothing about a blocked subtask is stuck itself.
func TestIdleCreatorFails(t *testing.T) {
	c, _ := planned(t, alone+delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	block(t, c, "a", "Which style?", nil)
	ref, v := at(t, c, "root")
	if n := readAll(t, c, ref, v.UID); !strings.Contains(n, "Blocked subtasks: a") {
		t.Fatalf("reminder %q", n)
	}
	block(t, c, "root", noProgress, nil) // as the engine does after a reminder
	wantFailed(t, c, "root", noProgress)
	wantFailed(t, c, "a", noProgress)
}

func TestPauseBecomesFailure(t *testing.T) {
	for _, reason := range []string{"ModelError", "TooManyRefusals", "SecretNotSet"} {
		t.Run(reason, func(t *testing.T) {
			c, _ := planned(t, alone+delegating, "")
			for _, name := range []string{"a", "b"} {
				create(t, c, NewTask{Name: name, Assignee: "writer-0", Text: name})
			}
			ref, _ := at(t, c, "a")
			if err := c.SetAgentState(ctx, ref, "Paused", reason, Halt{Message: "It said no."}); err != nil {
				t.Fatal(err)
			}
			tick(t, c)
			wantFailed(t, c, "a", reason)
			wantFailed(t, c, "b", agentFailed) // it waited for that agent
			for _, a := range status(t, c, "r1").Agents {
				if a.Address == "r1/writer-0" && (a.State != "Failed" || a.Reason != reason || a.Message != "It said no.") {
					t.Errorf("agent %+v", a)
				}
			}
			if got := notices(t, c, "root"); !strings.Contains(got, "Task a has failed: "+reason) {
				t.Error(got)
			}
		})
	}
}

// A blocked task cannot be helped any more once its agent has failed.
func TestBlockedTaskOfFailedAgent(t *testing.T) {
	c, _ := planned(t, alone+delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	block(t, c, "a", "Which style?", nil)
	ref := refOf(t, c, "r1/writer-0")
	if err := c.SetAgentState(ctx, ref, "Failed", "CrashLimit"); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	wantFailed(t, c, "a", "CrashLimit")
}

func TestRunBudgetEndsRun(t *testing.T) {
	for name, team := range map[string]string{"entrypoint": delegating, "plan": everyone} {
		t.Run(name, func(t *testing.T) {
			c, pool := planned(t, alone+team, "")
			ref := refOf(t, c, "r1/lead-0")
			if err := c.SetAgentState(ctx, ref, "Paused", "BudgetExceeded", Halt{Limit: &Limit{Level: "run", Field: "tokens", Used: 9, Max: 9}}); err != nil {
				t.Fatal(err)
			}
			s := status(t, c, "r1")
			if s.Phase != "Failed" || s.Reason != "BudgetExceeded: 9 tokens" {
				t.Errorf("run %s, %s", s.Phase, s.Reason)
			}
			for _, k := range s.Tasks {
				if k.Phase != "Failed" {
					t.Errorf("task %+v", k)
				}
			}
			if n, _ := countOf(t, pool, "run.finished"); n != 1 {
				t.Errorf("%d run.finished entries", n)
			}
		})
	}
}

func TestQueueWithoutAgents(t *testing.T) {
	for name, second := range map[string]string{"failed": "Failed", "paused by an operator": "Queued"} {
		t.Run(name, func(t *testing.T) {
			c, _ := planned(t, alone+delegating, "")
			create(t, c, NewTask{Name: "a", Assignee: "writer-0", Text: "a"})
			create(t, c, NewTask{Name: "b", Assignee: "writer-1", Text: "b"})
			create(t, c, NewTask{Name: "waits", Assignee: "writer", Text: "waits"})
			ref, _ := at(t, c, "a")
			ref1, _ := at(t, c, "b")
			if err := c.SetAgentState(ctx, ref, "Failed", "CrashLimit"); err != nil {
				t.Fatal(err)
			}
			var err error
			if second == "Failed" {
				err = c.SetAgentState(ctx, ref1, "Failed", "CrashLimit")
			} else {
				err = c.PauseAgent(ctx, by("p"), runKey("r1"), "writer-1")
			}
			if err != nil {
				t.Fatal(err)
			}
			tick(t, c)
			if k := taskOf(t, c, "waits"); k.Phase != second {
				t.Errorf("task %+v", k)
			}
		})
	}
}

func TestSecretNotSetFailsRun(t *testing.T) {
	c, _ := opened(t)
	objs := example(t)
	for i, o := range objs {
		if o.Kind == "ModelEndpoint" {
			objs[i] = decode(t, keyed)[1]
		}
		if team, ok := o.Spec.(*spec.Team); ok {
			team.Interactive = false
		}
	}
	apply(t, c, "defs", append(objs, decode(t, keyed)[0]))
	apply(t, c, "run", decode(t, runYAML("r1", "")))
	if s := status(t, c, "r1"); s.Phase != "Failed" || !strings.HasPrefix(s.Reason, "SecretNotSet: k.") || root(s).Phase != "Failed" || root(s).Reason != "SecretNotSet" {
		t.Errorf("run %s, %s, root %+v", s.Phase, s.Reason, root(s))
	}
}

func TestAuditPauseEnds(t *testing.T) {
	c, _ := planned(t, alone+delegating, "")
	ref, _ := at(t, c, "root")
	if err := c.SetAgentState(ctx, ref, "Paused", auditUnavailable); err != nil {
		t.Fatal(err)
	}
	uid := status(t, c, "r1").UID
	if err := c.Reconcile(ctx, uid, time.Now().Add(59*time.Second)); err != nil {
		t.Fatal(err)
	}
	state := func() string {
		a, err := c.Agent(ctx, ref.UID)
		if err != nil {
			t.Fatal(err)
		}
		return a.State
	}
	if s := state(); s != "Paused" {
		t.Errorf("after 59 seconds it is %s", s)
	}
	if err := c.Reconcile(ctx, uid, time.Now().Add(61*time.Second)); err != nil {
		t.Fatal(err)
	}
	if s := state(); s != "Pending" {
		t.Errorf("after 61 seconds it is %s", s)
	}
}
