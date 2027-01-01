package control

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func letters(t *testing.T, c *Control) []DeadLetter {
	t.Helper()
	all, _, err := c.DeadLetters(ctx, "default", "")
	if err != nil {
		t.Fatal(err)
	}
	return all
}

func shown(all []DeadLetter) string {
	var lines []string
	for _, d := range all {
		lines = append(lines, strings.TrimSpace(fmt.Sprintf("%s/%s %s>%s %s %s %s", d.Run, d.ID, d.From, d.To, d.Kind, d.Reason, d.ClosedBy)))
	}
	return strings.Join(lines, "\n")
}

// twoWriters has a task for each writer, one for the lead and one for the checker.
func twoWriters(t *testing.T) (*Control, *pgxpool.Pool) {
	return planned(t, alone+crew+openRules+"    deny: [{from: [writer], to: [checker], types: [text]}]\n"+
		"    onFailure: {timeout: {action: escalate}, undeliverable: {action: escalate}, refused: {action: escalate}}\n"+
		"  plan: [{name: l, assignee: lead, input: L}, {name: w0, assignee: writer, input: W0}, {name: w1, assignee: writer, input: W1}, {name: k, assignee: checker, input: K}]\n", "")
}

func letterNumber(d DeadLetter) (n int64) {
	fmt.Sscanf(d.ID, "m%d", &n)
	return n
}

func TestDeadLetters(t *testing.T) {
	c, pool := twoWriters(t)
	ref, v := at(t, c, "l")
	mustSend(t, c, ref, v.UID, Outgoing{To: "checker", Kind: "tell", Text: "old news"})
	mustSend(t, c, ref, v.UID, Outgoing{To: "checker", Kind: "ask", Text: "anyone", Deadline: time.Hour})
	denied(t, c, "w0", 1)
	if _, err := pool.Exec(ctx, `UPDATE inbox SET deadline = now() WHERE kind = 'tell'`); err != nil {
		t.Fatal(err)
	}
	inMinutes(t, c, 61)
	all := letters(t, c)
	if got := shown(all); got != "r1/m1 r1/lead-0>r1/checker-0 tell Undeliverable\nr1/m2 r1/lead-0>r1/checker-0 ask Timeout" {
		t.Fatalf("%s", got)
	}
	for _, d := range all {
		if d.Text != "" || d.Data != nil {
			t.Errorf("the list shows content: %+v", d)
		}
	}
	was := maxDeadLetters
	maxDeadLetters = 1
	some, more, err := c.DeadLetters(ctx, "default", "")
	maxDeadLetters = was
	if err != nil || !more || len(some) != 1 || some[0].ID != "m2" {
		t.Errorf("%+v %v %v", some, more, err)
	}
	d, err := c.DeadLetter(ctx, by("show"), runKey("r1"), 2)
	if err != nil || d.Text != "anyone" || d.Until.Sub(d.At) != 14*24*time.Hour {
		t.Errorf("%+v %v", d, err)
	}
	if es := entriesOf(t, pool, "message.read"); len(es) != 1 || es[0].Actor.Name != "admin" || es[0].Target.Name != "r1/m2" {
		t.Errorf("%+v", es)
	}
	if _, err := c.DeadLetter(ctx, by("other"), runKey("r1"), 99); Code(err) != "NotFound" {
		t.Error(err)
	}
	if other, _, err := c.DeadLetters(ctx, "default", "r2"); err != nil || len(other) != 0 {
		t.Errorf("%+v %v", other, err)
	}
	if _, err := pool.Exec(ctx, `UPDATE inbox SET dead_at = dead_at - interval '15 days'`); err != nil {
		t.Fatal(err)
	}
	if all := letters(t, c); len(all) != 0 {
		t.Errorf("%+v", all)
	}
	if _, err := c.DeadLetter(ctx, by("late"), runKey("r1"), 2); Code(err) != "NotFound" {
		t.Error(err)
	}
}

// timedOut has the lead ask a writer something that nobody answers.
func timedOut(t *testing.T) (*Control, *pgxpool.Pool, int64) {
	t.Helper()
	c, pool := twoWriters(t)
	ref, v := at(t, c, "l")
	m := mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "Which color?", Deadline: time.Minute})
	inMinutes(t, c, 2)
	return c, pool, m.Number
}

func TestResendAsk(t *testing.T) {
	c, pool, n := timedOut(t)
	before := status(t, c, "r1").Escalations
	a, err := c.ResendMessage(ctx, by("again"), runKey("r1"), n, 5*time.Minute)
	if err != nil || a.Agent != "r1/writer-0" || a.Number == n {
		t.Fatalf("%+v %v", a, err)
	}
	if b, err := c.ResendMessage(ctx, by("again"), runKey("r1"), n, 5*time.Minute); err != nil || b != a {
		t.Errorf("repeated: %+v %v", b, err)
	}
	if _, err := c.ResendMessage(ctx, by("twice"), runKey("r1"), n, 0); Code(err) != "InvalidRequest" || !strings.Contains(err.Error(), "resent") {
		t.Error(err)
	}
	wref, g := general(t, c, "r1/writer-0")
	if u := unreadIn(t, c, wref, g); len(u) != 1 || !strings.Contains(u[0].Text, fmt.Sprintf("Message m%d from r1/lead-0 (ask)", a.Number)) {
		t.Errorf("%+v", u)
	}
	var fresh, linked bool
	if err := pool.QueryRow(ctx, `SELECT a.id <> b.id AND a.deadline BETWEEN now() + interval '4 minutes' AND now() + interval '5 minutes', a.resend_of = b.id
		FROM inbox a, inbox b WHERE a.number = $1 AND b.number = $2`, a.Number, n).Scan(&fresh, &linked); err != nil || !fresh || !linked {
		t.Errorf("%v %v %v", fresh, linked, err)
	}
	if es := entriesOf(t, pool, "message.resent"); len(es) != 1 || es[0].Actor.Name != "admin" || es[0].Details["resendOf"] == nil {
		t.Errorf("%+v", es)
	}
	if got := notices(t, c, "l"); !strings.Contains(got, fmt.Sprintf("An operator has sent your question m%d again, as m%d.", n, a.Number)) {
		t.Errorf("%q", got)
	}
	if err := c.Reply(ctx, wref, g, a.Number, Outgoing{Type: "text", Text: "Blue."}, false, nil); err != nil {
		t.Fatal(err)
	}
	if got := notices(t, c, "l"); !strings.Contains(got, fmt.Sprintf("Answer to m%d from r1/writer-0:\nBlue.", a.Number)) {
		t.Errorf("%q", got)
	}
	if got := shown(letters(t, c)); !strings.HasSuffix(got, "Timeout resent") {
		t.Errorf("%s", got)
	}
	if after := status(t, c, "r1").Escalations; len(after) != len(before) {
		t.Errorf("%+v", after)
	}
}

// The task that asked has ended, so the answer goes to its agent.
func TestResendAfterTask(t *testing.T) {
	c, _, n := timedOut(t)
	ref, v := at(t, c, "l")
	if err := c.FinishTask(ctx, ref, v.UID, Result{Text: "Without it."}); err != nil {
		t.Fatal(err)
	}
	a, err := c.ResendMessage(ctx, by("again"), runKey("r1"), n, 0)
	if err != nil {
		t.Fatal(err)
	}
	wref, g := general(t, c, "r1/writer-0")
	if err := c.Reply(ctx, wref, g, a.Number, Outgoing{Type: "text", Text: "Blue."}, false, nil); err != nil {
		t.Fatal(err)
	}
	lref, lg := general(t, c, "r1/lead-0")
	if u := unreadIn(t, c, lref, lg); len(u) != 2 || !strings.Contains(u[1].Text, "Blue.") {
		t.Errorf("%+v", u)
	}
}

func TestResendToAnother(t *testing.T) {
	c, _, n := timedOut(t)
	fail(t, c, "r1/writer-0", "CrashLimit")
	if a, err := c.ResendMessage(ctx, by("again"), runKey("r1"), n, 0); err != nil || a.Agent != "r1/writer-1" {
		t.Errorf("%+v %v", a, err)
	}
}

func TestResendToNobody(t *testing.T) {
	c, _, n := timedOut(t)
	fail(t, c, "r1/writer-0", "CrashLimit")
	fail(t, c, "r1/writer-1", "CrashLimit")
	if _, err := c.ResendMessage(ctx, by("again"), runKey("r1"), n, 0); Code(err) != "RecipientFailed" {
		t.Error(err)
	}
	if got := shown(letters(t, c)); !strings.HasSuffix(got, "Timeout") {
		t.Errorf("%s", got)
	}
}

func TestResendIsChecked(t *testing.T) {
	c, pool, n := timedOut(t)
	if _, err := c.ResendMessage(ctx, by("long"), runKey("r1"), n, 25*time.Hour); Code(err) != "InvalidRequest" {
		t.Error(err)
	}
	// As if the run's rules had become others since.
	if _, err := pool.Exec(ctx, `UPDATE inbox SET type = 'poem' WHERE number = $1`, n); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResendMessage(ctx, by("rules"), runKey("r1"), n, 0); Code(err) != "Denied" || !strings.Contains(err.Error(), "no rule allows it") {
		t.Error(err)
	}
	if err := c.CancelRun(ctx, by("cancel"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ResendMessage(ctx, by("ended"), runKey("r1"), n, 0); Code(err) != "InvalidRequest" || !strings.Contains(err.Error(), "ended") {
		t.Error(err)
	}
}

// The operator decides, so a rate does not hold a message back, nor is it used up.
func TestResendIgnoresRate(t *testing.T) {
	c, _ := planned(t, alone+strings.Replace(rated, "rate: 2/m", "rate: 1/h", 1), "")
	ref, v := at(t, c, "w0")
	mustSend(t, c, ref, v.UID, Outgoing{To: "lead", Kind: "tell", Text: "x"})
	inMinutes(t, c, 23*60)
	if _, err := c.db.Exec(ctx, `UPDATE inbox SET deadline = now()`); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	all := letters(t, c)
	if len(all) != 1 {
		t.Fatalf("%+v", all)
	}
	if _, err := c.ResendMessage(ctx, by("again"), runKey("r1"), letterNumber(all[0]), 0); err != nil {
		t.Error(err)
	}
}

func TestDiscard(t *testing.T) {
	c, pool, n := timedOut(t)
	if err := c.CancelRun(ctx, by("cancel"), runKey("r1")); err != nil { // which does not matter here
		t.Fatal(err)
	}
	if err := c.DiscardMessage(ctx, by("discard"), runKey("r1"), n); err != nil {
		t.Fatal(err)
	}
	if err := c.DiscardMessage(ctx, by("twice"), runKey("r1"), n); Code(err) != "InvalidRequest" {
		t.Error(err)
	}
	if es := entriesOf(t, pool, "message.discarded"); len(es) != 1 || es[0].Actor.Name != "admin" {
		t.Errorf("%+v", es)
	}
	if got := shown(letters(t, c)); !strings.HasSuffix(got, "Timeout discarded") {
		t.Errorf("%s", got)
	}
}
