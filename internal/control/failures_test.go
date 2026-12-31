package control

import (
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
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
	if e := status(t, c, "r1").Escalations; len(e) != 1 {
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
