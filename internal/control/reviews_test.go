package control

import (
	"encoding/json"
	"strings"
	"testing"

	"specter.dev/specter/internal/spec"
)

// reviewed is a plan whose first task must be approved by the checker.
const reviewed = crew + openRules + `  hierarchy:
    - {supervisor: checker, over: [writer], powers: [review]}
  plan:
    - {name: a, assignee: writer, input: Write, review: {by: checker, maxRounds: 3}}
    - {name: b, assignee: writer, input: After, dependsOn: [a]}
`

// reviewOf finds the open review of a task, and the reviewer.
func reviewOf(t *testing.T, c *Control, task, reviewer string) (AgentRef, Conversation) {
	t.Helper()
	ref := refOf(t, c, reviewer)
	for _, v := range work(t, c, ref).Conversations {
		if v.Kind == "review" && v.Task.Name == task {
			return ref, v
		}
	}
	t.Fatalf("%s has no review of %s", reviewer, task)
	return ref, Conversation{}
}

func decide(t *testing.T, c *Control, task string, approve bool, reasons string) {
	t.Helper()
	ref, v := reviewOf(t, c, task, "r1/checker-0")
	if err := c.DecideReview(ctx, ref, v.UID, approve, reasons); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
}

func TestApproved(t *testing.T) {
	c, pool := planned(t, reviewed, "")
	finish(t, c, "a", Result{Text: "Mine."})
	if got := phases(t, c); got != "a InReview, b Pending" {
		t.Fatal(got)
	}
	decide(t, c, "a", true, "")
	if got := phases(t, c); got != "a Succeeded, b Running" {
		t.Fatal(got)
	}
	if _, v := at(t, c, "b"); len(v.Task.Input.Results) != 1 || v.Task.Input.Results[0].Result.Text != "Mine." {
		t.Errorf("input %+v", v.Task.Input)
	}
	if n, e := countOf(t, pool, "review.requested"); n != 1 || e.Actor.Name != "r1/writer-0" || e.Target.Name != "a" {
		t.Errorf("%d entries, last %+v", n, e)
	}
	if n, e := countOf(t, pool, "review.decided"); n != 1 || e.Actor.Name != "r1/checker-0" || e.Details["decision"] != "approved" {
		t.Errorf("%d entries, last %+v", n, e)
	}
}

func TestRejectedThenApproved(t *testing.T) {
	c, _ := planned(t, reviewed, "")
	_, first := at(t, c, "a")
	finish(t, c, "a", Result{Text: "One."})
	_, v1 := reviewOf(t, c, "a", "r1/checker-0")
	decide(t, c, "a", false, "Too short.\x00")
	ref, v := at(t, c, "a")
	if v.UID != first.UID || taskOf(t, c, "a").Phase != "Running" {
		t.Errorf("conversation %+v", v)
	}
	if got := notices(t, c, "a"); !strings.Contains(got, "rejected") || !strings.Contains(got, "Too short.") {
		t.Error(got)
	}
	readAll(t, c, ref, v.UID)
	finish(t, c, "a", Result{Text: "Two."})
	_, v2 := reviewOf(t, c, "a", "r1/checker-0")
	if v2.UID == v1.UID || v2.Review.Round != 2 || v2.Review.Result.Text != "Two." || strings.Join(v2.Review.Earlier, "|") != "Too short." {
		t.Errorf("review %+v", v2.Review)
	}
	decide(t, c, "a", true, "")
	if a := taskOf(t, c, "a"); a.Phase != "Succeeded" || a.Result.Text != "Two." {
		t.Errorf("task %+v", a)
	}
}

func TestMaxRounds(t *testing.T) {
	c, _ := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a", Review: &spec.Review{By: "checker", MaxRounds: 3}})
	for round := 1; round <= 3; round++ {
		finish(t, c, "a", Result{Text: "x"})
		if got := notices(t, c, "root"); got != "" {
			t.Fatalf("round %d: %s", round, got)
		}
		decide(t, c, "a", false, "No good.")
	}
	if a := taskOf(t, c, "a"); a.Phase != "Blocked" || a.Reason != "ReviewRejected" {
		t.Fatalf("task %+v", a)
	}
	if got := notices(t, c, "root"); strings.Count(got, "Task a") != 1 || !strings.Contains(got, "rejected 3 times") || !strings.Contains(got, "No good.") {
		t.Error(got)
	}
	// Help gives it as many rounds again.
	ref, v := at(t, c, "root")
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "Try this."})
	wref, w := at(t, c, "a")
	if got := unreadIn(t, c, wref, w.UID); len(got) != 4 || !strings.Contains(got[3].Text, "Try this.") {
		t.Errorf("unread %+v", got)
	}
	finish(t, c, "a", Result{Text: "y"})
	decide(t, c, "a", false, "Almost.")
	if p := taskOf(t, c, "a").Phase; p != "Running" {
		t.Error(p)
	}
}

func TestReviewStalls(t *testing.T) {
	c, _ := planned(t, reviewed, "")
	finish(t, c, "a", Result{Text: "x"})
	ref, v := reviewOf(t, c, "a", "r1/checker-0")
	if v.Reminder == "" {
		t.Error("the reviewer is not reminded")
	}
	if err := c.BlockTask(ctx, ref, v.UID, "NoProgress", nil); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	if a := taskOf(t, c, "a"); a.Phase != "Blocked" || a.Reason != "ReviewStalled" {
		t.Errorf("task %+v", a)
	}
	if n := len(work(t, c, ref).Conversations); n != 0 {
		t.Errorf("%d open conversations", n)
	}
}

func TestOnlyTheReviewerDecides(t *testing.T) {
	c, _ := planned(t, reviewed, "")
	wref, w := at(t, c, "a")
	finish(t, c, "a", Result{Text: "x"})
	ref, v := reviewOf(t, c, "a", "r1/checker-0")
	wantCode(t, c.DecideReview(ctx, wref, v.UID, true, ""), "NotFound")
	wantCode(t, c.DecideReview(ctx, wref, w.UID, true, ""), "InvalidRequest")
	wantCode(t, c.FinishTask(ctx, wref, w.UID, Result{Text: "again"}), "InvalidRequest")
	wantCode(t, c.BlockTask(ctx, wref, w.UID, "x", nil), "InvalidRequest")
	wantCode(t, c.DecideReview(ctx, ref, v.UID, false, " "), "InvalidRequest")
	if err := c.DecideReview(ctx, ref, v.UID, true, ""); err != nil {
		t.Fatal(err)
	}
	wantCode(t, c.DecideReview(ctx, ref, v.UID, false, "x"), "ConversationEnded")
}

// A review does not wait for unrelated work, and moves on from a failed agent.
func TestReviewPlacement(t *testing.T) {
	c, _ := planned(t, reviewed+"    - {name: k, assignee: checker, input: K}\n", "")
	ref, _ := at(t, c, "k")
	finish(t, c, "a", Result{Text: "x"})
	reviewOf(t, c, "a", "r1/checker-0")
	if err := c.SetAgentState(ctx, ref, "Failed", "CrashLimit"); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	if a := taskOf(t, c, "a"); a.Phase != "Blocked" || a.Reason != "ReviewStalled" {
		t.Errorf("task %+v", a)
	}
}

func TestReviewedInputs(t *testing.T) {
	c, _ := planned(t, reviewed, "")
	finish(t, c, "a", Result{Text: "Mine.", Data: json.RawMessage(`{"n": 1}`)})
	_, v := reviewOf(t, c, "a", "r1/checker-0")
	if r := v.Review; r == nil || r.Round != 1 || r.Result.Text != "Mine." || string(r.Result.Data) != `{"n":1}` || len(r.Earlier) != 0 || v.Task.Input.Text != "Write" {
		t.Errorf("review %+v of %+v", v.Review, v.Task)
	}
}

// The reviewer's calls count toward the run, but not toward the task.
func TestReviewBudget(t *testing.T) {
	c, _ := planned(t, strings.Replace(reviewed, "input: Write,", "input: Write, budget: {tokens: 100},", 1), "")
	finish(t, c, "a", Result{Text: "x"})
	ref, v := reviewOf(t, c, "a", "r1/checker-0")
	reserve(t, c, ref, v.UID, 5000)
	if u := status(t, c, "r1").Used; u.Tokens != 5000 {
		t.Errorf("used %+v", u)
	}
}

// Nobody would read a question to a task that is under review.
func TestAskDuringReview(t *testing.T) {
	c, _ := planned(t, reviewed, "")
	wref, w := at(t, c, "a")
	finish(t, c, "a", Result{Text: "x"})
	ref, v := reviewOf(t, c, "a", "r1/checker-0")
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "Why?", Wait: true})
	if _, g := general(t, c, "r1/writer-0"); len(unreadIn(t, c, wref, g)) != 1 || len(unreadIn(t, c, wref, w.UID)) != 0 {
		t.Error("the question did not reach the general conversation")
	}
}

func TestCancelDuringReview(t *testing.T) {
	c, _ := planned(t, reviewed, "")
	finish(t, c, "a", Result{Text: "x"})
	ref, _ := reviewOf(t, c, "a", "r1/checker-0")
	if err := c.CancelRun(ctx, by("c"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if n := len(work(t, c, ref).Conversations); n != 0 || taskOf(t, c, "a").Phase != "Cancelled" {
		t.Errorf("%d open conversations", n)
	}
}

// A message that arrived just before is a reason to go on, not to block.
func TestBlockWithUnread(t *testing.T) {
	c, _ := planned(t, everyone, "")
	ref, v := at(t, c, "l")
	wref, w := at(t, c, "w0")
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "Help"})
	_, g := general(t, c, "r1/writer-0")
	if len(unreadIn(t, c, wref, g)) != 1 {
		t.Fatal("the message is elsewhere")
	}
	// Give it to the task itself, as a related task's message would be.
	if _, err := c.db.Exec(ctx, `UPDATE inbox SET conversation = $1`, w.UID); err != nil {
		t.Fatal(err)
	}
	if err := c.BlockTask(ctx, wref, w.UID, "Stuck", nil); err != nil {
		t.Fatal(err)
	}
	if p := taskOf(t, c, "w0").Phase; p != "Running" || len(unreadIn(t, c, wref, w.UID)) != 1 {
		t.Errorf("the task is %s", p)
	}
}
