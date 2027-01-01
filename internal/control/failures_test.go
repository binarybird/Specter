package control

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/spec"
)

// age makes everything in a table happen earlier, which is as if time had passed.
func age(t *testing.T, pool *pgxpool.Pool, table, by string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE `+table+` SET created_at = created_at - $1::interval`, by); err != nil {
		t.Fatal(err)
	}
}

const rated = crew + `  communication:
    allow:
      - {from: [writer], to: [lead], kinds: [tell], types: [text], rate: 2/m}
      - {from: [writer], to: [checker], kinds: [tell], types: [text], rate: 1/h}
  plan:
    - {name: w0, assignee: writer, input: W0}
    - {name: w1, assignee: writer, input: W1}
    - {name: l, assignee: lead, input: L}
`

func TestRate(t *testing.T) {
	c, pool := planned(t, rated, "")
	ref, v := at(t, c, "w0")
	tell := func(to string) error {
		t.Helper()
		_, err := send(t, c, ref, v.UID, Outgoing{To: to, Kind: "tell", Text: "x"})
		return err
	}
	limited := func(err error, wait string) {
		t.Helper()
		if Code(err) != "RateLimited" || !strings.Contains(err.Error(), wait) {
			t.Errorf("%v", err)
		}
	}
	first := Outgoing{ID: MessageID(v.UID, "first"), To: "lead", Kind: "tell", Text: "x"}
	mustSend(t, c, ref, v.UID, first)
	mustSend(t, c, ref, v.UID, first) // which is the same message
	if err := tell("nobody"); Code(err) != "UnknownRecipient" {
		t.Fatal(err)
	}
	if err := tell("lead"); err != nil {
		t.Fatal(err)
	}
	limited(tell("lead"), "2 such messages a minute")
	limited(tell("lead"), " seconds")
	if err := tell("checker"); err != nil { // by another rule
		t.Error(err)
	}
	limited(tell("checker"), "1 such message an hour")
	limited(tell("checker"), " minutes")

	other, w := at(t, c, "w1")
	if _, err := send(t, c, other, w.UID, Outgoing{To: "lead", Kind: "tell", Text: "x"}); err != nil {
		t.Errorf("another agent is limited too: %v", err)
	}
	age(t, pool, "inbox", "61 seconds")
	if err := tell("lead"); err != nil {
		t.Error(err)
	}
	limited(tell("checker"), "1 such message an hour")
	if n := len(entriesOf(t, pool, "message.denied")); n != 6 {
		t.Errorf("%d entries", n)
	}
}

func TestRateFromGroup(t *testing.T) {
	c, _ := planned(t, strings.Replace(rated, "    - {name: l, assignee: lead, input: L}\n", "", 1)+"  groups:\n    - {name: others, members: [checker, lead]}\n", "")
	ref, v := at(t, c, "w0")
	seen := map[string]int{}
	for range 4 {
		a, err := send(t, c, ref, v.UID, Outgoing{To: "others", Kind: "tell", Text: "x"})
		if err != nil {
			if Code(err) != "RateLimited" {
				t.Fatal(err)
			}
			break
		}
		seen[a.Agent]++
	}
	if seen["r1/lead-0"] > 2 || seen["r1/checker-0"] != 1 {
		t.Errorf("%v", seen)
	}
}

func TestCanSendShowsRate(t *testing.T) {
	c, _ := planned(t, rated, "")
	if d, err := c.CanSend(ctx, runKey("r1"), "writer-0", "lead", "tell", "text"); err != nil || !d.Allowed || d.Rate != "2/m" {
		t.Errorf("%+v %v", d, err)
	}
}

// watched has a lead that supervises the writers, and a checker that supervises
// them too but comes second. onFailure is added to it.
const watched = alone + "  entrypoint: lead\n" + crew + openRules + `    deny: [{from: [writer], to: [checker], types: [text]}]
    onFailure: {%s}
  hierarchy:
    - {supervisor: lead, over: [writer], powers: [assign]}
    - {supervisor: checker, over: [writer], powers: [review]}
`

func watching(t *testing.T, policy string) (*Control, *pgxpool.Pool) {
	t.Helper()
	return planned(t, strings.Replace(watched, "%s", policy, 1), "")
}

// denied has an agent send what it may not.
func denied(t *testing.T, c *Control, task string, times int) {
	t.Helper()
	for range times {
		ref, v := at(t, c, task)
		if _, err := send(t, c, ref, v.UID, Outgoing{To: "checker", Kind: "tell", Text: "SECRET PLAN"}); Code(err) != "Denied" {
			t.Fatal(err)
		}
	}
}

func told(t *testing.T, c *Control, task string) int {
	t.Helper()
	return strings.Count(notices(t, c, task), "refused")
}

func TestClassOf(t *testing.T) {
	for code, want := range map[string]string{
		"Denied": "denied", "InvalidMessage": "invalid", "UnknownRecipient": "invalid", "RateLimited": "limited", "InboxFull": "limited", "LoopLimit": "limited",
		"WaitCycle": "limited", "BudgetExceeded": "limited", "Undeliverable": "undeliverable", "RecipientFailed": "undeliverable", "Timeout": "timeout", "Refused": "refused",
		"AuditUnavailable": "", "StaleEpoch": "", "ConversationEnded": "",
	} {
		if got := classOf(code); got != want {
			t.Errorf("%s: %q", code, got)
		}
	}
}

func TestEscalateAfter(t *testing.T) {
	c, pool := watching(t, "denied: {action: return, escalateAfter: 3}")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	denied(t, c, "a", 2)
	if n := told(t, c, "root"); n != 0 {
		t.Errorf("told %d times after 2", n)
	}
	denied(t, c, "a", 1)
	got := notices(t, c, "root")
	if !strings.Contains(got, "had 3 messages refused within an hour. The last reason: Denied.") || strings.Contains(got, "SECRET") || strings.Contains(got, "checker") {
		t.Errorf("%q", got)
	}
	denied(t, c, "a", 7)
	if n := told(t, c, "root"); n != 1 {
		t.Errorf("told %d times after 10", n)
	}
	age(t, pool, "message_failures", "61 minutes")
	age(t, pool, "escalations", "61 minutes")
	denied(t, c, "a", 2)
	if n := told(t, c, "root"); n != 1 {
		t.Errorf("told %d times: old failures count", n)
	}
	denied(t, c, "a", 1)
	if n := told(t, c, "root"); n != 2 {
		t.Errorf("told %d times", n)
	}
	es := entriesOf(t, pool, "failure.escalated")
	if len(es) != 2 || es[0].Details["class"] != "denied" || es[0].Details["told"] != "r1/lead-0" || es[0].Reason.Code != "Denied" {
		t.Errorf("%+v", es)
	}
	s := status(t, c, "r1")
	if len(s.Escalations) != 2 || s.Escalations[0].Told != "r1/lead-0" || !strings.HasPrefix(s.Escalations[0].Agent, "r1/writer-") || s.Escalations[0].Failures != 3 || s.Escalations[0].Class != "denied" {
		t.Errorf("%+v", s.Escalations)
	}
}

func fail(t *testing.T, c *Control, address, reason string) {
	t.Helper()
	if err := c.SetAgentState(ctx, refOf(t, c, address), "Failed", reason); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
}

// A question fails when its recipient does.
func TestEscalateAtOnce(t *testing.T) {
	c, _ := watching(t, "undeliverable: {action: escalate}")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	ref, v := at(t, c, "a")
	m := mustSend(t, c, ref, v.UID, Outgoing{To: "checker", Kind: "ask", Type: "question", Data: []byte(`{"topic": "x"}`), Text: "x"})
	fail(t, c, "r1/checker-0", "CrashLimit")
	if got, done := answers(t, c, ref, v.UID, m.Number); !done || got[0].Error != "RecipientFailed" {
		t.Errorf("%+v", got)
	}
	if got := notices(t, c, "root"); strings.Count(got, "had a message that was not delivered. The reason: RecipientFailed.") != 1 {
		t.Errorf("%q", got)
	}
}

func TestSupervisorOrder(t *testing.T) {
	noRoot := strings.Replace(strings.Replace(watched, "%s", "denied: {action: escalate}", 1), "  entrypoint: lead\n", "", 1) + "  plan: [{name: w, assignee: writer, input: W}]\n"
	c, pool := planned(t, noRoot, "")
	if _, err := pool.Exec(ctx, `UPDATE agents SET state = 'Failed' WHERE member = 'lead'`); err != nil { // it has no work to fail at
		t.Fatal(err)
	}
	denied(t, c, "w", 1)
	ref, g := general(t, c, "r1/checker-0")
	if u := unreadIn(t, c, ref, g); len(u) != 1 || !strings.Contains(u[0].Text, "had a message refused") {
		t.Errorf("%+v", u)
	}
	fail(t, c, "r1/checker-0", "CrashLimit")
	ref, v := at(t, c, "w")
	if _, err := send(t, c, ref, v.UID, Outgoing{To: "nobody", Kind: "tell", Text: "x"}); Code(err) != "UnknownRecipient" {
		t.Fatal(err)
	}
	denied(t, c, "w", 1)
	if e := status(t, c, "r1").Escalations; len(e) != 2 || e[0].Class != "denied" || e[1].Class != AgentClass {
		t.Errorf("told more than once an hour: %+v", e)
	}
}

func TestNobodyToTell(t *testing.T) {
	c, _ := watching(t, "invalid: {action: escalate}")
	ref, v := at(t, c, "root")
	if _, err := send(t, c, ref, v.UID, Outgoing{To: "nobody", Kind: "tell", Text: "x"}); Code(err) != "UnknownRecipient" {
		t.Fatal(err)
	}
	if e := status(t, c, "r1").Escalations; len(e) != 1 || e[0].Told != "" || e[0].Agent != "r1/lead-0" || e[0].Code != "UnknownRecipient" {
		t.Errorf("%+v", e)
	}
}

// What fails because its sender's work is over is nobody's concern.
func TestEndingIsNoFailure(t *testing.T) {
	c, pool := watching(t, "undeliverable: {action: escalate}, timeout: {action: escalate}, refused: {action: escalate}")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	create(t, c, NewTask{Name: "b", Assignee: "writer", Text: "b"})
	rootRef, rootTalk := at(t, c, "root")
	ref, v := at(t, c, "a")
	mustSend(t, c, ref, v.UID, Outgoing{To: "lead", Kind: "ask", Text: "x"})
	readAll(t, c, rootRef, rootTalk.UID)
	mustSend(t, c, rootRef, rootTalk.UID, Outgoing{To: refAddress(t, c, "b"), Kind: "ask", Text: "Ready?"})
	bref, b := at(t, c, "b")
	readAll(t, c, bref, b.UID)
	if err := c.CancelRun(ctx, by("cancel"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if e := status(t, c, "r1").Escalations; len(e) != 0 || len(entriesOf(t, pool, "failure.escalated")) != 0 {
		t.Errorf("%+v", e)
	}
}

// The same when the run goes on. The subtask ends first, and with it the
// question from the task that ends next.
func TestEndingTogetherIsNoFailure(t *testing.T) {
	team := strings.Replace(strings.Replace(watched, "%s", "undeliverable: {action: escalate}", 1), "  entrypoint: lead\n", "", 1) +
		"  plan: [{name: top, assignee: lead, input: L}, {name: k, assignee: checker, input: K}]\n"
	c, _ := planned(t, team, "")
	ref, v := at(t, c, "top")
	if err := c.CreateTask(ctx, ref, v.UID, NewTask{Name: "a", Assignee: "writer", Text: "a"}); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	mustSend(t, c, ref, v.UID, Outgoing{To: refAddress(t, c, "a"), Kind: "ask", Text: "Ready?"})
	aref, a := at(t, c, "a")
	readAll(t, c, aref, a.UID)
	if err := c.CancelTaskAs(ctx, by("cancel"), runKey("r1"), "top"); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); len(s.Escalations) != 0 || ended(s.Phase) {
		t.Errorf("%s, %+v", s.Phase, s.Escalations)
	}
}

// Specter itself gives up a creator's question so that it can help.
func TestFreedCreatorHasNotFailed(t *testing.T) {
	c, _ := planned(t, strings.Replace(watched, "%s", "undeliverable: {action: escalate}", 1), "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	ref, v := at(t, c, "root")
	mustSend(t, c, ref, v.UID, Outgoing{To: refAddress(t, c, "a"), Kind: "ask", Text: "Ready?"})
	aref, a := at(t, c, "a")
	readAll(t, c, aref, a.UID)
	block(t, c, "a", "Which style?", nil)
	if e := status(t, c, "r1").Escalations; len(e) != 0 {
		t.Errorf("%+v", e)
	}
}

func TestNoPolicyNoRows(t *testing.T) {
	c, pool := watching(t, "timeout: {action: return}")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	denied(t, c, "a", 5)
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM message_failures`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d rows, %v", n, err)
	}
}

func TestTimeoutAndRefusedCount(t *testing.T) {
	c, _ := watching(t, "timeout: {action: escalate}, refused: {action: escalate}")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	ref, v := at(t, c, "a")
	rootRef, rootTalk := at(t, c, "root")
	m := mustSend(t, c, ref, v.UID, Outgoing{To: "lead", Kind: "ask", Text: "x"})
	if err := c.Reply(ctx, rootRef, rootTalk.UID, m.Number, Outgoing{Type: "text", Text: "No."}, true, nil); err != nil {
		t.Fatal(err)
	}
	mustSend(t, c, ref, v.UID, Outgoing{To: "lead", Kind: "ask", Text: "y", Deadline: time.Minute})
	if err := c.Reconcile(ctx, status(t, c, "r1").UID, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range status(t, c, "r1").Escalations {
		got[e.Class] = e.Code
	}
	if got["refused"] != "Refused" || got["timeout"] != "Timeout" {
		t.Errorf("%v", got)
	}
}

// refAddress is the agent of a task, as others in its team name it.
func refAddress(t *testing.T, c *Control, task string) string {
	return strings.TrimPrefix(taskOf(t, c, task).Agent, "r1/")
}

// pausing is a team in which two refusals pause a writer, and the lead may let
// it go on.
const pausing = `  entrypoint: lead
` + crew + openRules + `    deny: [{from: [writer], to: [checker], types: [text]}]
    onFailure: {denied: {action: pause, escalateAfter: 2}}
  hierarchy:
    - {supervisor: checker, over: [writer], powers: [review]}
    - {supervisor: lead, over: [writer], powers: [assign, resume]}
`

// paused starts such a run, and has the writer of task a paused.
func paused(t *testing.T, team string) (*Control, *pgxpool.Pool) {
	t.Helper()
	c, pool := planned(t, team, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	denied(t, c, "a", 2)
	return c, pool
}

func agentOf(t *testing.T, c *Control, address string) AgentStatus {
	t.Helper()
	for _, a := range status(t, c, "r1").Agents {
		if a.Address == address {
			return a
		}
	}
	t.Fatalf("no agent %s", address)
	return AgentStatus{}
}

func isPaused(t *testing.T, c *Control, address string) {
	t.Helper()
	if a := agentOf(t, c, address); a.State != "Paused" || a.Reason != failurePolicy {
		t.Errorf("%+v", a)
	}
}

func TestPolicyPauses(t *testing.T) {
	c, pool := paused(t, alone+pausing)
	name := taskOf(t, c, "a").Agent
	isPaused(t, c, name)
	got := notices(t, c, "root")
	if want := name + " had 2 messages refused within an hour. The last reason: Denied. It is paused. Let it go on with agent_resume, or its work fails in 10 minutes."; !strings.Contains(got, want) {
		t.Errorf("%q", got)
	}
	if es := entriesOf(t, pool, "agent.paused"); len(es) != 1 || es[0].Reason.Code != failurePolicy {
		t.Errorf("%+v", es)
	}
	if e := status(t, c, "r1").Escalations; len(e) != 1 || !e[0].Paused || e[0].Told != "r1/lead-0" {
		t.Errorf("%+v", e)
	}
}

func resume(t *testing.T, c *Control, task, agent string) error {
	t.Helper()
	ref, v := at(t, c, task)
	return c.ResumeAgentAs(ctx, ref, v.UID, agent)
}

func TestSupervisorResumes(t *testing.T) {
	c, pool := paused(t, alone+pausing)
	name := taskOf(t, c, "a").Agent
	ref, v := at(t, c, "root")
	mustSend(t, c, ref, v.UID, Outgoing{To: refAddress(t, c, "a"), Kind: "tell", Text: "Ask me instead."})
	if err := resume(t, c, "root", refAddress(t, c, "a")); err != nil {
		t.Fatal(err)
	}
	if a := agentOf(t, c, name); a.State != "Pending" || a.Reason != "" {
		t.Errorf("%+v", a)
	}
	if es := entriesOf(t, pool, "agent.resumed"); len(es) != 1 || es[0].Actor.Name != "r1/lead-0" {
		t.Errorf("%+v", es)
	}
	if got := notices(t, c, "a"); !strings.Contains(got, "Ask me instead.") {
		t.Errorf("%q", got)
	}
	denied(t, c, "a", 1)
	if a := agentOf(t, c, name); a.State != "Active" {
		t.Errorf("one failure paused it again: %+v", a)
	}
	denied(t, c, "a", 1)
	isPaused(t, c, name)
	if e := status(t, c, "r1").Escalations; len(e) != 2 {
		t.Errorf("a second pause was not told: %+v", e)
	}
}

func TestResumeNeedsPower(t *testing.T) {
	c, pool := planned(t, alone+strings.Replace(pausing, "  entrypoint: lead\n", "", 1)+
		"  plan: [{name: l, assignee: lead, input: L}, {name: a, assignee: writer, input: A}, {name: k, assignee: checker, input: K}]\n", "")
	denied(t, c, "a", 2)
	name := taskOf(t, c, "a").Agent
	writer := strings.TrimPrefix(name, "r1/")
	if err := resume(t, c, "k", writer); Code(err) != "Denied" {
		t.Error(err)
	}
	if err := resume(t, c, "l", "nobody-0"); Code(err) != "NotFound" {
		t.Error(err)
	}
	isPaused(t, c, name)
	for _, reason := range []string{byOperator, "BudgetExceeded", "RunPaused"} {
		if _, err := pool.Exec(ctx, `UPDATE agents SET reason = $1 WHERE state = 'Paused'`, reason); err != nil {
			t.Fatal(err)
		}
		if err := resume(t, c, "l", writer); Code(err) != "InvalidRequest" {
			t.Errorf("%s: %v", reason, err)
		}
		if a := agentOf(t, c, name); a.State != "Paused" || a.Reason != reason {
			t.Errorf("%+v", a)
		}
	}
	if err := resume(t, c, "l", "checker-0"); Code(err) != "Denied" {
		t.Error(err)
	}
}

func inMinutes(t *testing.T, c *Control, n int) {
	t.Helper()
	if err := c.Reconcile(ctx, status(t, c, "r1").UID, time.Now().Add(time.Duration(n)*time.Minute)); err != nil {
		t.Fatal(err)
	}
}

func TestPauseEnds(t *testing.T) {
	t.Run("nobody resumes it", func(t *testing.T) {
		c, _ := paused(t, alone+pausing)
		inMinutes(t, c, 9)
		isPaused(t, c, taskOf(t, c, "a").Agent)
		inMinutes(t, c, 11)
		if a := taskOf(t, c, "a"); a.Phase != "Failed" || a.Reason != failurePolicy || !strings.Contains(a.Note, "2 messages refused") {
			t.Errorf("%+v", a)
		}
	})
	t.Run("nobody may resume it", func(t *testing.T) {
		c, _ := paused(t, alone+strings.Replace(pausing, "[assign, resume]", "[assign]", 1))
		tick(t, c)
		if a := taskOf(t, c, "a"); a.Phase != "Failed" || a.Reason != failurePolicy {
			t.Errorf("%+v", a)
		}
	})
	t.Run("who may has failed", func(t *testing.T) {
		team := strings.Replace(pausing, "  entrypoint: lead\n", "", 1) + "  plan: [{name: a, assignee: writer, input: A}, {name: l, assignee: lead, input: L}]\n"
		c, _ := planned(t, alone+team, "")
		denied(t, c, "a", 2)
		isPaused(t, c, taskOf(t, c, "a").Agent)
		fail(t, c, "r1/lead-0", "CrashLimit")
		if s := status(t, c, "r1"); s.Phase != "Failed" {
			t.Errorf("%+v", s)
		}
	})
	t.Run("the paused run waits", func(t *testing.T) {
		c, pool := paused(t, alone+pausing)
		if err := c.PauseRun(ctx, by("pause"), runKey("r1")); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE agents SET paused_at = now() - interval '1 hour' WHERE reason = $1`, failurePolicy); err != nil {
			t.Fatal(err)
		}
		tick(t, c)
		isPaused(t, c, taskOf(t, c, "a").Agent)
		run := decode(t, smallRun("r1", ", paused: false"))
		apply(t, c, "go on", run) // unlike ResumeRun, this lets nobody else go on
		isPaused(t, c, taskOf(t, c, "a").Agent)
	})
	t.Run("interactive", func(t *testing.T) {
		c, _ := paused(t, strings.Replace(pausing, "[assign, resume]", "[assign]", 1))
		inMinutes(t, c, 11)
		isPaused(t, c, taskOf(t, c, "a").Agent)
		ref, g := general(t, c, "r1/checker-0") // which comes first, as nobody holds resume
		if u := unreadIn(t, c, ref, g); len(u) != 1 || !strings.Contains(u[0].Text, "It is paused until an operator lets it go on.") {
			t.Errorf("%+v", u)
		}
		if err := c.ResumeAgent(ctx, by("resume"), runKey("r1"), refAddress(t, c, "a")); err != nil {
			t.Fatal(err)
		}
	})
}

func set(t *testing.T, c *Control, address, state, reason string) {
	t.Helper()
	if err := c.SetAgentState(ctx, refOf(t, c, address), state, reason, Halt{Message: "the provider's own words"}); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
}

// planOnly gives the writer work that its supervisor did not create.
const planOnly = "  plan: [{name: l, assignee: lead, input: L}, {name: a, assignee: writer, input: A}, {name: k, assignee: checker, input: K}]\n"

func unled(policy string) string {
	return strings.Replace(strings.Replace(watched, "%s", policy, 1), "  entrypoint: lead\n", "", 1) + planOnly
}

func TestSupervisorHearsOfFailure(t *testing.T) {
	for _, reason := range []string{"CrashLimit", "ModelError", "TooManyRefusals"} {
		t.Run(reason, func(t *testing.T) {
			c, pool := planned(t, unled(""), "")
			name := taskOf(t, c, "a").Agent
			state := "Paused" // which fails it, without people
			if reason == "CrashLimit" {
				state = "Failed"
			}
			set(t, c, name, state, reason)
			ref, g := general(t, c, "r1/lead-0")
			if u := unreadIn(t, c, ref, g); len(u) != 1 || !strings.Contains(u[0].Text, name+" has failed: "+reason+".") || strings.Contains(u[0].Text, "own words") {
				t.Errorf("%+v", u)
			}
			if e := status(t, c, "r1").Escalations; len(e) != 1 || e[0].Class != AgentClass || e[0].Code != reason || e[0].Told != "r1/lead-0" || e[0].Paused {
				t.Errorf("%+v", e)
			}
			if es := entriesOf(t, pool, "failure.escalated"); len(es) != 1 || es[0].Actor.Kind != "system" {
				t.Errorf("%+v", es)
			}
		})
	}
}

func TestToldOnce(t *testing.T) {
	c, _ := watching(t, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	set(t, c, taskOf(t, c, "a").Agent, "Failed", "CrashLimit")
	if got := notices(t, c, "root"); strings.Count(got, "CrashLimit") != 1 || !strings.Contains(got, "Task a has failed") {
		t.Errorf("%q", got)
	}
	if e := status(t, c, "r1").Escalations; len(e) != 1 || e[0].Told != "r1/lead-0" {
		t.Errorf("%+v", e)
	}
}

func TestSupervisorFails(t *testing.T) {
	c, _ := planned(t, unled(""), "")
	set(t, c, "r1/lead-0", "Failed", "CrashLimit") // whom nobody supervises
	set(t, c, taskOf(t, c, "a").Agent, "Failed", "CrashLimit")
	e := status(t, c, "r1").Escalations
	if len(e) != 2 || e[0].Told != "" || e[1].Told != "r1/checker-0" {
		t.Errorf("%+v", e)
	}
	set(t, c, "r1/checker-0", "Failed", "CrashLimit")
	if s := status(t, c, "r1"); s.Phase != "Failed" {
		t.Errorf("%+v", s)
	}
}

func TestInteractivePauseIsTold(t *testing.T) {
	team := strings.Replace(unled(""), alone, "", 1)
	c, _ := planned(t, team, "")
	name := taskOf(t, c, "a").Agent
	set(t, c, name, "Paused", "ModelError")
	ref, g := general(t, c, "r1/lead-0")
	if u := unreadIn(t, c, ref, g); len(u) != 1 || !strings.Contains(u[0].Text, name+" is paused: ModelError. Only an operator can let it go on.") {
		t.Errorf("%+v", u)
	}
	if e := status(t, c, "r1").Escalations; len(e) != 1 || !e[0].Paused {
		t.Errorf("%+v", e)
	}
	set(t, c, "r1/checker-0", "Paused", auditUnavailable)
	if err := c.PauseRun(ctx, by("pause"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if e := status(t, c, "r1").Escalations; len(e) != 1 {
		t.Errorf("%+v", e)
	}
}

// asking is watched with a lead that waits for the writer's answer about a.
func asking(t *testing.T, policy string, wait bool) (c *Control, pool *pgxpool.Pool, n int64) {
	t.Helper()
	c, pool = planned(t, strings.Replace(strings.Replace(watched, "%s", policy, 1), "powers: [assign]", "powers: [assign, cancel, resume]", 1), "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a"})
	ref, v := at(t, c, "root")
	n = mustSend(t, c, ref, v.UID, Outgoing{To: taskOf(t, c, "a").Agent[len("r1/"):], Kind: "ask", Text: "How far?", Deadline: time.Minute, Wait: wait}).Number
	wref, w := at(t, c, "a")
	readAll(t, c, wref, w.UID)
	return c, pool, n
}

// A conversation that waits for an answer reads nothing else, so its agent hears
// elsewhere of a pause that it can end.
func TestWaitingSupervisorHears(t *testing.T) {
	for name, late := range map[string]bool{"waits already": false, "waits afterwards": true} {
		t.Run(name, func(t *testing.T) {
			c, _, n := asking(t, "denied: {action: pause}", !late)
			denied(t, c, "a", 1)
			ref, v := at(t, c, "root")
			if late { // it begins to wait just after it was told
				if _, done := answers(t, c, ref, v.UID, n); done {
					t.Fatal("there is an answer")
				}
			}
			tick(t, c)
			tick(t, c)
			ref, g := general(t, c, "r1/lead-0")
			if u := unreadIn(t, c, ref, g); len(u) != 1 || !strings.Contains(u[0].Text, "It is paused") {
				t.Errorf("late %v: %+v", late, u)
			}
			if _, done := answers(t, c, ref, v.UID, n); done {
				t.Error("the question was given up")
			}
		})
	}
}

// With nowhere else to hear of it, the wait for the paused agent itself ends.
func TestGeneralWaitEnds(t *testing.T) {
	c, _ := planned(t, strings.Replace(unled("denied: {action: pause}, undeliverable: {action: pause}"), "powers: [assign]", "powers: [assign, resume]", 1), "")
	name := taskOf(t, c, "a").Agent
	aref, a := at(t, c, "a")
	mustSend(t, c, aref, a.UID, Outgoing{To: "lead", Kind: "tell", Text: "Hello"})
	ref, g := general(t, c, "r1/lead-0")
	readAll(t, c, ref, g)
	n := mustSend(t, c, ref, g, Outgoing{To: name[len("r1/"):], Kind: "ask", Text: "What is it?", Wait: true}).Number
	denied(t, c, "a", 1)
	tick(t, c)
	if got, done := answers(t, c, ref, g, n); !done || got[0].Error != "RecipientFailed" {
		t.Errorf("%+v %v", got, done)
	}
	if u := unreadIn(t, c, ref, g); len(u) != 1 || !strings.Contains(u[0].Text, "It is paused") {
		t.Errorf("%+v", u)
	}
	if l := agentOf(t, c, "r1/lead-0"); l.State == "Paused" || l.State == "Failed" {
		t.Errorf("the lead did nothing wrong: %+v", l)
	}
}

// Who asked about a task has done nothing wrong when that is cancelled or fails.
func TestEndedTaskIsNoFailure(t *testing.T) {
	for name, end := range map[string]func(*testing.T, *Control){
		"by its creator": func(t *testing.T, c *Control) {
			ref, v := at(t, c, "root")
			if err := c.CancelTask(ctx, ref, v.UID, "a"); err != nil {
				t.Fatal(err)
			}
		},
		"by an operator": func(t *testing.T, c *Control) {
			if err := c.CancelTaskAs(ctx, by("cancel"), runKey("r1"), "a"); err != nil {
				t.Fatal(err)
			}
		},
		"with its agent": func(t *testing.T, c *Control) { fail(t, c, taskOf(t, c, "a").Agent, "CrashLimit") },
	} {
		t.Run(name, func(t *testing.T) {
			c, _, n := asking(t, "undeliverable: {action: pause}", false)
			end(t, c)
			tick(t, c)
			if s := status(t, c, "r1"); s.Phase != "Running" || agentOf(t, c, "r1/lead-0").State == "Failed" {
				t.Fatalf("%+v", s)
			}
			ref, v := at(t, c, "root")
			if got, done := answers(t, c, ref, v.UID, n); !done || got[0].Error != "RecipientFailed" {
				t.Errorf("%+v %v", got, done)
			}
		})
	}
}

// An agent is not told when a question to it expires.
func TestLateAnswerIsNoFailure(t *testing.T) {
	c, pool, n := asking(t, "invalid: {action: pause}", false)
	inMinutes(t, c, 2)
	ref, v := at(t, c, "a")
	reply := func(n int64) {
		t.Helper()
		if err := c.Reply(ctx, ref, v.UID, n, Outgoing{Type: "text", Text: "Half."}, false, nil); Code(err) != "InvalidMessage" {
			t.Fatal(err)
		}
	}
	reply(n)
	name := taskOf(t, c, "a").Agent
	if a := agentOf(t, c, name); a.State == "Paused" || a.State == "Failed" {
		t.Errorf("%+v", a)
	}
	if es := entriesOf(t, pool, "message.denied"); len(es) != 1 {
		t.Errorf("%+v", es)
	}
	reply(n + 99) // which it made up
	if a := agentOf(t, c, name); a.State != "Paused" && a.State != "Failed" {
		t.Errorf("%+v", a)
	}
}

// What Specter told a general conversation outlives it, but not what its model
// was shown when it refused.
func TestDropTalkKeepsNotices(t *testing.T) {
	c, _ := planned(t, unled("denied: {action: escalate}"), "")
	denied(t, c, "a", 1)
	ref, g := general(t, c, "r1/lead-0")
	seen := []string{unreadIn(t, c, ref, g)[0].ID}
	set(t, c, taskOf(t, c, "a").Agent, "Failed", "CrashLimit")
	if err := c.StopTask(ctx, ref, g, ModelRefused, seen); err != nil {
		t.Fatal(err)
	}
	_, next := general(t, c, "r1/lead-0")
	if u := unreadIn(t, c, ref, next); next == g || len(u) != 1 || !strings.Contains(u[0].Text, "CrashLimit") {
		t.Errorf("%+v", u)
	}
}

// A result under review stays there when its agent fails, so the notice about
// the agent is the only one.
func TestToldDuringReview(t *testing.T) {
	c, _ := watching(t, "")
	create(t, c, NewTask{Name: "a", Assignee: "writer", Text: "a", Review: &spec.Review{By: "checker"}})
	name := taskOf(t, c, "a").Agent
	finish(t, c, "a", Result{Text: "Done."})
	if p := taskOf(t, c, "a").Phase; p != "InReview" {
		t.Fatal(p)
	}
	set(t, c, name, "Failed", "CrashLimit")
	if got := notices(t, c, "root"); !strings.Contains(got, name+" has failed: CrashLimit.") {
		t.Errorf("%q", got)
	}
}
