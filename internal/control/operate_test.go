package control

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"specter/api"
	"specter/internal/model"
)

func TestTaskResume(t *testing.T) {
	c, pool := planned(t, reviewed, "")
	resume := func(key, text string) error { return c.ResumeTask(ctx, by(key), runKey("r1"), "a", text) }
	wantCode(t, resume("1", "Go"), "InvalidRequest") // it is not blocked
	ref, v := at(t, c, "a")
	if err := c.BlockTask(ctx, ref, v.UID, "No pen", nil); err != nil {
		t.Fatal(err)
	}
	wantCode(t, resume("2", " "), "InvalidRequest")
	wantCode(t, c.ResumeTask(ctx, by("3"), runKey("r1"), "zzz", "Go"), "NotFound")
	if err := resume("4", "Use a pencil."); err != nil {
		t.Fatal(err)
	}
	if got := notices(t, c, "a"); !strings.Contains(got, "The operator says:\nUse a pencil.") || taskOf(t, c, "a").Phase != "Running" {
		t.Error(got)
	}
	if n, e := countOf(t, pool, "task.resumed"); n != 1 || e.Actor.Kind != "user" || e.Target.Name != "a" {
		t.Errorf("%d entries, last %+v", n, e)
	}
	// After too many rejections it gets all its rounds again.
	for range 3 {
		finish(t, c, "a", Result{Text: "x"})
		decide(t, c, "a", false, "No.")
	}
	if a := taskOf(t, c, "a"); a.Reason != "ReviewRejected" {
		t.Fatalf("task %+v", a)
	}
	if err := resume("5", "Again."); err != nil {
		t.Fatal(err)
	}
	finish(t, c, "a", Result{Text: "x"})
	decide(t, c, "a", false, "No.")
	if p := taskOf(t, c, "a").Phase; p != "Running" {
		t.Error(p)
	}
	// Text does not raise a limit, or restart an agent.
	if err := c.BlockTask(ctx, ref, v.UID, "BudgetExceeded", &Limit{Level: "role", Field: "turns", Used: 10, Max: 10}); err != nil {
		t.Fatal(err)
	}
	if e := wantCode(t, resume("6", "Go"), "InvalidRequest"); !strings.Contains(e.Message, "10 turns") {
		t.Error(e.Message)
	}
}

func TestResumeTaskOfFailedAgent(t *testing.T) {
	c, _ := planned(t, abc, "")
	ref, _ := at(t, c, "a")
	c.SetAgentState(ctx, ref, "Failed", "CrashLimit")
	tick(t, c)
	if e := wantCode(t, c.ResumeTask(ctx, by("1"), runKey("r1"), "a", "Go"), "InvalidRequest"); !strings.Contains(e.Message, "specter agent resume r1/writer-0") {
		t.Error(e.Message)
	}
	if err := c.ResumeAgent(ctx, by("2"), runKey("r1"), "writer-0"); err != nil {
		t.Fatal(err)
	}
	if a := taskOf(t, c, "a"); a.Phase != "Running" {
		t.Errorf("task %+v", a)
	}
}

func TestTaskCancel(t *testing.T) {
	c, pool := planned(t, delegating, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	if e := wantCode(t, c.CancelTaskAs(ctx, by("1"), runKey("r1"), "root"), "InvalidRequest"); !strings.Contains(e.Message, "specter run cancel r1") {
		t.Error(e.Message)
	}
	if err := c.CancelTaskAs(ctx, by("2"), runKey("r1"), "a"); err != nil {
		t.Fatal(err)
	}
	if got := phases(t, c); got != "root Running, a Cancelled" {
		t.Error(got)
	}
	if got := notices(t, c, "root"); !strings.Contains(got, "Task a was cancelled") {
		t.Error(got)
	}
	if _, e := countOf(t, pool, "task.finished"); e.Actor.Kind != "user" {
		t.Errorf("entry %+v", e)
	}
	wantCode(t, c.CancelTaskAs(ctx, by("3"), runKey("r1"), "a"), "InvalidRequest")
}

func TestCancelPlannedTask(t *testing.T) {
	c, _ := planned(t, abc, "")
	if err := c.CancelTaskAs(ctx, by("1"), runKey("r1"), "a"); err != nil {
		t.Fatal(err)
	}
	if got := phases(t, c); got != "c Failed, a Cancelled, b Running" {
		t.Error(got)
	}
}

func TestAgentPause(t *testing.T) {
	c, pool := planned(t, everyone, "")
	pause := func(key, agent string) error { return c.PauseAgent(ctx, by(key), runKey("r1"), agent) }
	stateOf := func(address string) string {
		for _, a := range status(t, c, "r1").Agents {
			if a.Address == address {
				return withReason(a)
			}
		}
		return ""
	}
	finish(t, c, "w0", Result{Text: "x"})
	if err := pause("1", "writer-0"); err != nil {
		t.Fatal(err)
	}
	wantCode(t, pause("2", "writer-0"), "InvalidRequest")
	wantCode(t, pause("3", "writer-7"), "NotFound")
	lref, l := at(t, c, "l")
	mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "Hello"})
	for _, key := range []string{"4", "5"} { // also after a pause of the whole run
		if err := c.ResumeRun(ctx, by(key), runKey("r1")); err != nil && Code(err) != "InvalidRequest" {
			t.Fatal(err)
		}
		if got := stateOf("r1/writer-0"); got != "Paused PausedByOperator" {
			t.Errorf("writer-0 is %s", got)
		}
		if err := c.PauseRun(ctx, by(key+"p"), runKey("r1")); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.ResumeAgent(ctx, by("6"), runKey("r1"), "writer-0"); err != nil {
		t.Fatal(err)
	}
	if got := stateOf("r1/writer-0"); got != "Paused RunPaused" {
		t.Errorf("writer-0 is %s though the run is paused", got)
	}
	if err := c.ResumeRun(ctx, by("7"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	ref, g := general(t, c, "r1/writer-0")
	if len(unreadIn(t, c, ref, g)) != 1 {
		t.Error("the message was lost")
	}
	wantCode(t, c.ResumeAgent(ctx, by("8"), runKey("r1"), "writer-0"), "InvalidRequest")
	if n, _ := countOf(t, pool, "agent.resumed"); n != 1 {
		t.Errorf("%d agent.resumed entries", n)
	}
}

func withReason(a AgentStatus) string { return strings.TrimSpace(a.State + " " + a.Reason) }

func TestPausedAgentTakesNoTask(t *testing.T) {
	c, _ := planned(t, delegating, "")
	for _, agent := range []string{"writer-0", "writer-1"} {
		if err := c.PauseAgent(ctx, by(agent), runKey("r1"), agent); err != nil {
			t.Fatal(err)
		}
	}
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	if p := taskOf(t, c, "a").Phase; p != "Queued" {
		t.Fatal(p)
	}
	if err := c.ResumeAgent(ctx, by("r"), runKey("r1"), "writer-1"); err != nil {
		t.Fatal(err)
	}
	if a := taskOf(t, c, "a").Agent; a != "r1/writer-1" {
		t.Error(a)
	}
}

func TestTranscripts(t *testing.T) {
	c, pool := planned(t, reviewed, "")
	ref, v := at(t, c, "a")
	if err := commit(c, ref, reserve(t, c, ref, v.UID, 10), nil, reply("Hm."), &model.Usage{Tokens: 1}, 0); err != nil {
		t.Fatal(err)
	}
	finish(t, c, "a", Result{Text: "x"})
	ref, v = reviewOf(t, c, "a", "r1/checker-0")
	if err := commit(c, ref, reserve(t, c, ref, v.UID, 10), nil, reply("Let me see."), &model.Usage{Tokens: 1}, 0); err != nil {
		t.Fatal(err)
	}
	all, err := c.Transcripts(ctx, by("t"), runKey("r1"), "checker-0")
	if err != nil || len(all) != 1 || all[0].Kind != "review" || all[0].Task != "a" || len(all[0].Turns) != 1 || all[0].Turns[0].Text != "Let me see." {
		t.Errorf("%+v %v", all, err)
	}
	if n, e := countOf(t, pool, "transcript.read"); n != 1 || e.Target.Kind != "Agent" || e.Target.Name != "r1/checker-0" {
		t.Errorf("%d entries, last %+v", n, e)
	}
	if _, err := c.Transcripts(ctx, by("t"), runKey("r1"), "nobody-0"); Code(err) != "NotFound" {
		t.Error(err)
	}
}

// Whoever is alone at an address cannot write to itself, whatever the rules say.
func TestCanSendToOneself(t *testing.T) {
	c, _ := planned(t, everyone, "")
	d, err := c.CanSend(ctx, runKey("r1"), "lead-0", "lead", "tell", "text")
	if err != nil || d.Allowed {
		t.Errorf("%+v %v", d, err)
	}
	d, err = c.CanSend(ctx, runKey("r1"), "writer-0", "writer", "tell", "text")
	if err != nil || !d.Allowed {
		t.Errorf("%+v %v", d, err)
	}
}

// unreadBy lists what an agent has not read, each after the kind of its conversation.
func unreadBy(t *testing.T, c *Control, pool *pgxpool.Pool, address string) string {
	t.Helper()
	rows, err := pool.Query(ctx, `SELECT v.kind || coalesce(' ' || t.name, '') || ': ' || (i.body->>'text') FROM inbox i JOIN conversations v ON v.uid = i.conversation
		LEFT JOIN tasks t ON t.uid = v.task_uid JOIN agents a ON a.uid = i.to_agent JOIN objects o ON o.uid = a.run_uid
		WHERE i.state = 'accepted' AND o.name || '/' || a.member || '-' || a.idx = $1 ORDER BY i.number`, address)
	if err != nil {
		t.Fatal(err)
	}
	all, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(all, " | ")
}

func TestOperatorMessage(t *testing.T) {
	const says = "The operator says:\n"
	tell := func(c *Control, key, agent, text string) (api.Sent, error) {
		return c.MessageAgent(ctx, by(key), runKey("r1"), agent, text)
	}
	t.Run("a running task", func(t *testing.T) {
		c, pool := planned(t, abc, "")
		withSecret(t, c)
		at(t, c, "a")
		sent, err := tell(c, "1", "writer-0", "Use v2, not "+hard)
		if err != nil || sent.Task != "a" || sent.ID != "m1" {
			t.Fatalf("%+v, %v", sent, err)
		}
		if again, err := tell(c, "1", "writer-0", "Use v2, not "+hard); err != nil || again != sent {
			t.Errorf("the same key: %+v, %v", again, err)
		}
		if _, err := tell(c, "1", "writer-0", "Another"); Code(err) != "IdempotencyConflict" {
			t.Errorf("the same key for another text: %v", err)
		}
		if got := unreadBy(t, c, pool, "r1/writer-0"); got != "task a: "+says+"Use v2, not "+hidden {
			t.Error(got)
		}
		nowhere(t, c, pool, hard)
		n, e := countOf(t, pool, "operator.messaged")
		if b, _ := json.Marshal(e); n != 1 || e.Actor.Name != "admin" || e.Target.Name != "r1/writer-0" || e.Details["message"] != "m1" || strings.Contains(string(b), "v2") {
			t.Errorf("%d entries, last %s", n, b)
		}
	})
	t.Run("an idle agent", func(t *testing.T) {
		c, pool := planned(t, abc, "")
		sent, err := tell(c, "1", "checker-0", "Get ready.")
		if err != nil || sent.Task != "" {
			t.Fatalf("%+v, %v", sent, err)
		}
		if got := unreadBy(t, c, pool, "r1/checker-0"); got != "general: "+says+"Get ready." {
			t.Error(got)
		}
		if !slices.ContainsFunc(assignments(t, c), func(a Assignment) bool { return a.Address == "r1/checker-0" }) {
			t.Error("it does not wake")
		}
		if _, err := tell(c, "2", "checker-0", "More."); err != nil {
			t.Fatal(err)
		}
		if n := rows(t, pool, "conversations WHERE kind = 'general'"); n != 1 {
			t.Errorf("%d general conversations", n)
		}
	})
	t.Run("a blocked task", func(t *testing.T) {
		c, _ := planned(t, abc, "")
		ref, v := at(t, c, "a")
		if err := c.BlockTask(ctx, ref, v.UID, "No pen", nil); err != nil {
			t.Fatal(err)
		}
		if sent, err := tell(c, "1", "writer-0", "Use a pencil."); err != nil || sent.Task != "a" || taskOf(t, c, "a").Phase != "Running" {
			t.Errorf("%+v, %v, %+v", sent, err, taskOf(t, c, "a"))
		}
	})
	t.Run("a task in review or over its limit", func(t *testing.T) {
		c, pool := planned(t, reviewed, "")
		finish(t, c, "a", Result{Text: "x"})
		if sent, err := tell(c, "1", "writer-0", "One."); err != nil || sent.Task != "" || taskOf(t, c, "a").Phase != "InReview" {
			t.Errorf("%+v, %v", sent, err)
		}
		decide(t, c, "a", false, "No.")
		ref, v := at(t, c, "a")
		if err := c.BlockTask(ctx, ref, v.UID, "BudgetExceeded", &Limit{Level: "role", Field: "turns", Used: 10, Max: 10}); err != nil {
			t.Fatal(err)
		}
		if sent, err := tell(c, "2", "writer-0", "Two."); err != nil || sent.Task != "" || taskOf(t, c, "a").Phase != "Blocked" {
			t.Errorf("%+v, %v", sent, err)
		}
		if got := unreadBy(t, c, pool, "r1/writer-0"); !strings.Contains(got, "general: "+says+"One. | ") || !strings.HasSuffix(got, "general: "+says+"Two.") {
			t.Error(got)
		}
	})
	t.Run("a task that ends first", func(t *testing.T) {
		c, pool := planned(t, abc, "")
		at(t, c, "a")
		if sent, err := tell(c, "1", "writer-0", "Use v2."); err != nil || sent.Task != "a" {
			t.Fatalf("%+v, %v", sent, err)
		}
		finish(t, c, "a", Result{Text: "Written without it."})
		if got := unreadBy(t, c, pool, "r1/writer-0"); got != "general: "+says+"Use v2." {
			t.Errorf("unread: %q", got)
		}
	})
	t.Run("a message that no model can read", func(t *testing.T) {
		c, pool := planned(t, alone+abc, "")
		if _, err := tell(c, "1", "checker-0", "Something refused."); err != nil {
			t.Fatal(err)
		}
		ref := refOf(t, c, "r1/checker-0")
		v := work(t, c, ref).Conversations[0]
		if err := c.StopTask(ctx, ref, v.UID, ModelRefused, unreadIDs(unreadIn(t, c, ref, v.UID))); err != nil {
			t.Fatal(err)
		}
		if got := unreadBy(t, c, pool, "r1/checker-0"); got != "" {
			t.Errorf("it comes again and again: %q", got)
		}
	})
	t.Run("a paused agent", func(t *testing.T) {
		c, pool := planned(t, abc, "")
		at(t, c, "a")
		if err := c.PauseAgent(ctx, by("p"), runKey("r1"), "writer-0"); err != nil {
			t.Fatal(err)
		}
		if _, err := tell(c, "1", "writer-0", "Later."); err != nil {
			t.Fatal(err)
		}
		tick(t, c)
		if a, err := findAgent(ctx, c.db, status(t, c, "r1").RunState, "writer-0"); err != nil || a.State != "Paused" || unreadBy(t, c, pool, "r1/writer-0") == "" {
			t.Errorf("%+v, %v", a, err)
		}
	})
	t.Run("nobody is left", func(t *testing.T) {
		c, _ := planned(t, abc, "")
		for _, text := range []string{"", " \n", strings.Repeat("x", maxBody+1)} {
			_, err := tell(c, "0", "writer-0", text)
			wantCode(t, err, "InvalidRequest")
		}
		_, err := tell(c, "0", "nobody-0", "x")
		wantCode(t, err, "NotFound")
		ref, _ := at(t, c, "a")
		c.SetAgentState(ctx, ref, "Failed", "CrashLimit")
		_, err = tell(c, "1", "writer-0", "x")
		wantCode(t, err, "RecipientFailed")
		if err := c.CancelRun(ctx, by("c"), runKey("r1")); err != nil {
			t.Fatal(err)
		}
		_, err = tell(c, "2", "checker-0", "x")
		wantCode(t, err, "RecipientFailed")
	})
}

func unreadIDs(all []Unread) (ids []string) {
	for _, u := range all {
		ids = append(ids, u.ID)
	}
	return ids
}
