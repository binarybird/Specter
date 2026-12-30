package control

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

const openRules = `  messageTypes:
    - {name: question, schema: {type: object, required: [topic], properties: {topic: {type: string}}}}
  communication:
    allow:
      - {from: [lead, writer, checker], to: [lead, writer, checker], kinds: [tell, ask], types: [text, question]}
`

// everyone has a task each: l, w0, w1 and k.
const everyone = crew + openRules + `  plan:
    - {name: l, assignee: lead, input: L}
    - {name: w0, assignee: writer, input: W0}
    - {name: w1, assignee: writer, input: W1}
    - {name: k, assignee: checker, input: K}
`

var sent atomic.Int64

func send(t *testing.T, c *Control, ref AgentRef, conversation string, m Outgoing) (Accepted, error) {
	t.Helper()
	if m.ID == "" {
		m.ID = MessageID(conversation, fmt.Sprint("call", sent.Add(1)))
	}
	if m.Type == "" {
		m.Type = "text"
	}
	return c.SendMessage(ctx, ref, conversation, m, nil)
}

func mustSend(t *testing.T, c *Control, ref AgentRef, conversation string, m Outgoing) Accepted {
	t.Helper()
	a, err := send(t, c, ref, conversation, m)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// general finds an agent's general conversation.
func general(t *testing.T, c *Control, address string) (AgentRef, string) {
	t.Helper()
	ref := refOf(t, c, address)
	for _, v := range work(t, c, ref).Conversations {
		if v.Kind == "general" {
			return ref, v.UID
		}
	}
	t.Fatalf("%s has no general conversation", address)
	return ref, ""
}

func unreadIn(t *testing.T, c *Control, ref AgentRef, conversation string) (all []Unread) {
	t.Helper()
	for _, u := range work(t, c, ref).Unread {
		if u.Conversation == conversation {
			all = append(all, u)
		}
	}
	return all
}

// readAll commits a turn that read everything unread in a conversation.
func readAll(t *testing.T, c *Control, ref AgentRef, conversation string) (nudge string) {
	t.Helper()
	var ids []string
	for _, u := range unreadIn(t, c, ref, conversation) {
		ids = append(ids, u.ID)
	}
	r, err := c.Reserve(ctx, ref, conversation, spec.Budget{Turns: 1})
	if err != nil || r.Over != nil {
		t.Fatalf("%+v %v", r, err)
	}
	out, err := c.CommitReply(ctx, ref, r.ID, nil, ids, reply("ok"), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return out.Reminder
}

func answers(t *testing.T, c *Control, ref AgentRef, conversation string, numbers ...int64) (got []Answer, done bool) {
	t.Helper()
	done, err := c.Answers(ctx, ref, conversation, numbers, func(as []Answer) model.Message {
		got = as
		return model.Message{Role: "tool"}
	})
	if err != nil {
		t.Fatal(err)
	}
	return got, done
}

func countOf(t *testing.T, pool *pgxpool.Pool, action string) (n int, last audit.Entry) {
	t.Helper()
	es, err := audit.List(ctx, pool, audit.Filter{Stream: "default", Action: action})
	if err != nil {
		t.Fatal(err)
	}
	if len(es) > 0 {
		last = es[len(es)-1]
	}
	return len(es), last
}

func TestSendAccepted(t *testing.T) {
	c, _ := planned(t, crew+openRules+`  plan:
    - {name: l, assignee: lead, input: L}
    - {name: w, assignee: writer, input: W}
`, "")
	ref, v := at(t, c, "l")
	at(t, c, "w") // writer-0 is busy
	a := mustSend(t, c, ref, v.UID, Outgoing{To: "writer", Kind: "tell", Text: "one"})
	if a.Agent != "r1/writer-1" || a.Number != 1 || a.Busy {
		t.Errorf("accepted %+v", a)
	}
	if u := unreadIn(t, c, refOf(t, c, "r1/writer-1"), second(general(t, c, "r1/writer-1"))); len(u) != 1 || u[0].Text != "Message m1 from r1/lead-0 (tell).\none" {
		t.Errorf("unread %+v", u)
	}
	// Both work now, and writer-1 has a message waiting.
	wref, g := general(t, c, "r1/writer-1")
	if _, err := c.Reserve(ctx, wref, g, spec.Budget{Turns: 1}); err != nil {
		t.Fatal(err)
	}
	if a = mustSend(t, c, ref, v.UID, Outgoing{To: "writer", Kind: "tell", Text: "two"}); a.Agent != "r1/writer-0" {
		t.Errorf("accepted %+v", a)
	}
	// A writer that messages its own member reaches the other one.
	if a = mustSend(t, c, wref, g, Outgoing{To: "r1/writer-0", Kind: "tell", Text: "x"}); a.Agent != "r1/writer-0" {
		t.Errorf("accepted %+v", a)
	}
	if a = mustSend(t, c, wref, g, Outgoing{To: "writer", Kind: "tell", Text: "x"}); a.Agent != "r1/writer-0" {
		t.Errorf("accepted %+v", a)
	}
}

func second[A, B any](_ A, b B) B { return b }

func TestSendRefused(t *testing.T) {
	c, pool := planned(t, "", "")
	ref, v := at(t, c, "root")
	limit := func(sql string) {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	for i, tt := range []struct {
		m    Outgoing
		code string
	}{
		{Outgoing{To: "writer", Kind: "tell", Type: "poem", Text: "SECRET"}, "InvalidMessage"},
		{Outgoing{To: "writer", Kind: "tell", Type: "question", Data: json.RawMessage(`{"SECRET": 1}`)}, "InvalidMessage"},
		{Outgoing{To: "writer", Kind: "tell", Text: strings.Repeat("SECRET", 50000)}, "InvalidMessage"},
		{Outgoing{To: "writer", Kind: "tell"}, "InvalidMessage"},
		{Outgoing{To: "SECRET", Kind: "tell", Text: "x"}, "UnknownRecipient"},
		{Outgoing{To: "writer-2", Kind: "tell", Text: "x"}, "UnknownRecipient"},
		{Outgoing{To: "r2/writer-0", Kind: "tell", Text: "x"}, "UnknownRecipient"},
		{Outgoing{To: "lead", Kind: "tell", Text: "x"}, "UnknownRecipient"},
		{Outgoing{To: "checker", Kind: "tell", Text: "SECRET"}, "Denied"},
		{Outgoing{To: "workers", Kind: "tell", Text: "SECRET"}, "Denied"},
		{Outgoing{To: "writer", Kind: "ask", Text: "x", Deadline: 25 * time.Hour}, "InvalidMessage"},
	} {
		_, err := send(t, c, ref, v.UID, tt.m)
		wantCode(t, err, tt.code)
		n, e := countOf(t, pool, "message.denied")
		b, _ := json.Marshal(e)
		if n != i+1 || e.Reason.Code != tt.code || e.Outcome != "denied" || strings.Contains(string(b), "SECRET") {
			t.Errorf("%d entries, last %s", n, b)
		}
	}
	var n int
	pool.QueryRow(ctx, `SELECT count(*) FROM inbox`).Scan(&n)
	if n != 0 {
		t.Errorf("%d messages were stored", n)
	}
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "x"})
	limit(`INSERT INTO inbox (id, run_uid, number, to_agent, kind, type, body, thread, depth, conversation, state, created_at)
		SELECT gen_random_uuid(), run_uid, 1 + n, to_agent, 'tell', 'text', '{}', gen_random_uuid(), 1, conversation, 'accepted', now() FROM inbox, generate_series(1, 999) n`)
	_, err := send(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "x"})
	wantCode(t, err, "InboxFull")
	if a := mustSend(t, c, ref, v.UID, Outgoing{To: "writer", Kind: "tell", Text: "x"}); a.Agent != "r1/writer-1" {
		t.Errorf("accepted %+v", a)
	}
}

func TestSendTwice(t *testing.T) {
	c, _ := planned(t, "", "")
	ref, v := at(t, c, "root")
	m := Outgoing{ID: MessageID(v.UID, "c1"), To: "writer", Kind: "ask", Text: "x"}
	a, b := mustSend(t, c, ref, v.UID, m), mustSend(t, c, ref, v.UID, m)
	if a.Number != b.Number || a.Agent != b.Agent {
		t.Errorf("%+v, then %+v", a, b)
	}
	wref, g := general(t, c, a.Agent)
	if u := unreadIn(t, c, wref, g); len(u) != 1 {
		t.Errorf("unread %+v", u)
	}
	if MessageID(v.UID, "c1") != m.ID || MessageID(v.UID, "c2") == m.ID {
		t.Error("message IDs")
	}
}

// The result of a refused call is stored with the entry about it, so that a
// crash cannot record either twice.
func TestRefusalIsRecorded(t *testing.T) {
	c, _ := planned(t, "", "")
	ref, v := at(t, c, "root")
	_, err := c.SendMessage(ctx, ref, v.UID, Outgoing{ID: MessageID(v.UID, "c1"), To: "checker", Kind: "tell", Type: "text", Text: "x"},
		func(_ Accepted, err error) *model.Message { return &model.Message{Role: "tool", Text: Code(err)} })
	wantCode(t, err, "Denied")
	if turns, _ := c.Turns(ctx, v.UID); len(turns) != 1 || turns[0].Text != "Denied" {
		t.Errorf("turns %+v", turns)
	}
}

func TestGroupAddress(t *testing.T) {
	c, _ := planned(t, "  entrypoint: lead\n"+crew+"  groups: [{name: workers, members: [writer, checker]}]\n"+
		"  communication: {allow: [{from: [lead], to: [workers], kinds: [tell], types: [text]}]}\n", "")
	ref, v := at(t, c, "root")
	if a := mustSend(t, c, ref, v.UID, Outgoing{To: "workers", Kind: "tell", Text: "x"}); a.Agent != "r1/checker-0" {
		t.Errorf("accepted %+v", a)
	}
	if a := mustSend(t, c, ref, v.UID, Outgoing{To: "workers", Kind: "tell", Text: "x"}); a.Agent != "r1/writer-0" {
		t.Errorf("accepted %+v", a)
	}
}

func TestRouting(t *testing.T) {
	c, pool := planned(t, everyone, "")
	if _, err := pool.Exec(ctx, `UPDATE tasks SET parent_uid = (SELECT uid FROM tasks WHERE name = 'l') WHERE name = 'w0'`); err != nil {
		t.Fatal(err)
	}
	lref, l := at(t, c, "l")
	wref, w := at(t, c, "w0")
	kref, k := at(t, c, "k")
	a := mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "about it"})
	if u := unreadIn(t, c, wref, w.UID); len(u) != 1 || !a.Busy {
		t.Errorf("unread %+v, accepted %+v", u, a)
	}
	mustSend(t, c, wref, w.UID, Outgoing{To: "lead", Kind: "tell", Text: "back"})
	if u := unreadIn(t, c, lref, l.UID); len(u) != 1 {
		t.Errorf("unread %+v", u)
	}
	mustSend(t, c, kref, k.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "something else"})
	_, g := general(t, c, "r1/writer-0")
	if u := unreadIn(t, c, wref, g); len(u) != 1 || len(unreadIn(t, c, wref, w.UID)) != 1 {
		t.Errorf("unread %+v", u)
	}
}

func TestReadOnce(t *testing.T) {
	c, _ := planned(t, "", "")
	ref, v := at(t, c, "root")
	a := mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "x"})
	wref, g := general(t, c, a.Agent)
	id := unreadIn(t, c, wref, g)[0].ID
	c.Reserve(ctx, wref, g, spec.Budget{Turns: 1}) // read, and then it crashes
	b, err := c.StartAgent(ctx, wref.UID)
	if err != nil {
		t.Fatal(err)
	}
	wref.Epoch = b.Epoch
	if u := unreadIn(t, c, wref, g); len(u) != 1 || u[0].ID != id {
		t.Errorf("unread %+v", u)
	}
	readAll(t, c, wref, g)
	if u := unreadIn(t, c, wref, g); len(u) != 0 {
		t.Errorf("unread %+v", u)
	}
}

func TestInOrder(t *testing.T) {
	c, _ := planned(t, "", "")
	ref, v := at(t, c, "root")
	for i := range 100 {
		mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: fmt.Sprint(i)})
	}
	wref, g := general(t, c, "r1/writer-0")
	u := unreadIn(t, c, wref, g)
	if len(u) != 100 {
		t.Fatalf("%d messages", len(u))
	}
	for i := range u {
		if !strings.HasSuffix(u[i].Text, fmt.Sprintf("\n%d", i)) {
			t.Fatalf("message %d: %s", i, u[i].Text)
		}
	}
}

func TestReply(t *testing.T) {
	c, _ := planned(t, "", "")
	ref, v := at(t, c, "root")
	ask := mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "Why?"})
	if _, done := answers(t, c, ref, v.UID, ask.Number); done {
		t.Fatal("answered already")
	}
	wref, g := general(t, c, "r1/writer-0")
	if u := unreadIn(t, c, wref, g); u[0].Text != "Message m1 from r1/lead-0 (ask). Answer with reply.\nWhy?" {
		t.Errorf("unread %+v", u)
	}
	if n := readAll(t, c, wref, g); !strings.Contains(n, "m1") {
		t.Errorf("reminder %q", n)
	}
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-1", Kind: "tell", Text: "x"})
	xref, x := general(t, c, "r1/writer-1")
	wantCode(t, c.Reply(ctx, xref, x, ask.Number, Outgoing{Type: "text", Text: "not mine"}, false, nil), "InvalidMessage")
	if err := c.Reply(ctx, wref, g, ask.Number, Outgoing{Type: "text", Text: "Because."}, false, nil); err != nil {
		t.Fatal(err)
	}
	wantCode(t, c.Reply(ctx, wref, g, ask.Number, Outgoing{Type: "text", Text: "Again."}, false, nil), "InvalidMessage")
	if n := readAll(t, c, wref, g); n != "" {
		t.Errorf("reminder %q", n)
	}
	if u := unreadIn(t, c, ref, v.UID); len(u) != 0 {
		t.Errorf("an answer that is waited for was also delivered: %+v", u)
	}
	got, done := answers(t, c, ref, v.UID, ask.Number)
	if !done || len(got) != 1 || got[0].Text != "Because." || got[0].Error != "" || got[0].From != "r1/writer-0" || got[0].Number != 1 {
		t.Errorf("answers %+v", got)
	}
	// Not waited for, so it arrives as a message.
	ask = mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "When?"})
	if err := c.Reply(ctx, wref, g, ask.Number, Outgoing{Type: "text", Text: "Not now."}, true, nil); err != nil {
		t.Fatal(err)
	}
	if u := unreadIn(t, c, ref, v.UID); len(u) != 1 || !strings.Contains(u[0].Text, fmt.Sprintf("m%d", ask.Number)) || !strings.Contains(u[0].Text, "Not now.") {
		t.Errorf("unread %+v", u)
	}
	if got, _ := answers(t, c, ref, v.UID, ask.Number); got[0].Error != "Refused" || got[0].Text != "Not now." {
		t.Errorf("answers %+v", got)
	}
	if u := unreadIn(t, c, ref, v.UID); len(u) != 0 {
		t.Errorf("unread %+v", u)
	}
}

func later(t *testing.T, c *Control, d time.Duration) {
	t.Helper()
	runs, _ := c.ActiveRuns(ctx)
	for _, r := range runs {
		if err := c.Reconcile(ctx, r, time.Now().Add(d)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAskTimesOut(t *testing.T) {
	c, pool := planned(t, "", "")
	ref, v := at(t, c, "root")
	ask := mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "Why?"})
	answers(t, c, ref, v.UID, ask.Number)
	wref, g := general(t, c, "r1/writer-0")
	readAll(t, c, wref, g)
	later(t, c, 29*time.Minute)
	if _, done := answers(t, c, ref, v.UID, ask.Number); done {
		t.Fatal("too early")
	}
	later(t, c, 31*time.Minute)
	later(t, c, 32*time.Minute)
	if got, done := answers(t, c, ref, v.UID, ask.Number); !done || got[0].Error != "Timeout" {
		t.Errorf("answers %+v", got)
	}
	if n, e := countOf(t, pool, "message.deadLettered"); n != 1 || e.Reason.Code != "Timeout" {
		t.Errorf("%d entries, last %+v", n, e)
	}
	wantCode(t, c.Reply(ctx, wref, g, ask.Number, Outgoing{Type: "text", Text: "Late."}, false, nil), "InvalidMessage")
}

func TestTellExpires(t *testing.T) {
	c, pool := planned(t, "", "")
	if _, err := pool.Exec(ctx, `UPDATE tasks SET deadline = now() + interval '3 days'`); err != nil {
		t.Fatal(err)
	}
	ref, v := at(t, c, "root")
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "x"})
	later(t, c, 25*time.Hour)
	wref, g := general(t, c, "r1/writer-0")
	if u := unreadIn(t, c, wref, g); len(u) != 0 {
		t.Errorf("unread %+v", u)
	}
	if n, e := countOf(t, pool, "message.deadLettered"); n != 1 || e.Reason.Code != "Undeliverable" {
		t.Errorf("%d entries, last %+v", n, e)
	}
}

func TestRecipientFailed(t *testing.T) {
	c, _ := planned(t, everyone, "")
	ref, v := at(t, c, "l")
	a := mustSend(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "Why?"})
	if err := c.SetAgentState(ctx, refOf(t, c, "r1/writer-0"), "Failed", "CrashLimit"); err != nil {
		t.Fatal(err)
	}
	tick(t, c)
	if got, done := answers(t, c, ref, v.UID, a.Number); !done || got[0].Error != "RecipientFailed" {
		t.Errorf("answers %+v", got)
	}
	_, err := send(t, c, ref, v.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "Why?"})
	wantCode(t, err, "RecipientFailed")
	// A general conversation that gives up on what it read.
	b := mustSend(t, c, ref, v.UID, Outgoing{To: "checker", Kind: "ask", Text: "Why?"})
	kref, g := general(t, c, "r1/checker-0")
	readAll(t, c, kref, g)
	if err := c.BlockTask(ctx, kref, g, "NoProgress", nil); err != nil {
		t.Fatal(err)
	}
	if got, done := answers(t, c, ref, v.UID, b.Number); !done || got[0].Error != "RecipientFailed" {
		t.Errorf("answers %+v", got)
	}
}

// within puts one task under another, so that messages about them meet in
// their task conversations.
func within(t *testing.T, pool *pgxpool.Pool, child, parent string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `UPDATE tasks SET parent_uid = (SELECT uid FROM tasks WHERE name = $2) WHERE name = $1`, child, parent); err != nil {
		t.Fatal(err)
	}
}

func TestWaitCycle(t *testing.T) {
	c, pool := planned(t, everyone, "")
	within(t, pool, "w0", "l")
	within(t, pool, "k", "w0")
	lref, l := at(t, c, "l")
	wref, w := at(t, c, "w0")
	kref, k := at(t, c, "k")
	mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "x", Wait: true})
	_, err := send(t, c, wref, w.UID, Outgoing{To: "lead", Kind: "ask", Text: "x", Wait: true})
	wantCode(t, err, "WaitCycle")
	open := mustSend(t, c, wref, w.UID, Outgoing{To: "lead", Kind: "ask", Text: "without waiting"})
	_, err = c.Answers(ctx, wref, w.UID, []int64{open.Number}, nil)
	wantCode(t, err, "WaitCycle")
	// l waits on w0, which waits on k, which asks w0 back.
	mustSend(t, c, wref, w.UID, Outgoing{To: "checker", Kind: "ask", Text: "x", Wait: true})
	_, err = send(t, c, kref, k.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "x", Wait: true})
	wantCode(t, err, "WaitCycle")
	// The lead would answer this one in its general conversation, which is free.
	mustSend(t, c, kref, k.UID, Outgoing{To: "lead", Kind: "ask", Text: "x", Wait: true})
}

func TestWaitCycleThroughThird(t *testing.T) {
	c, pool := planned(t, everyone, "")
	within(t, pool, "w0", "l")
	within(t, pool, "k", "w0")
	lref, l := at(t, c, "l")
	wref, w := at(t, c, "w0")
	kref, k := at(t, c, "k")
	mustSend(t, c, wref, w.UID, Outgoing{To: "lead", Kind: "ask", Text: "x", Wait: true})     // w0 on l
	mustSend(t, c, kref, k.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "x", Wait: true}) // k on w0
	within(t, pool, "k", "l")
	_, err := send(t, c, lref, l.UID, Outgoing{To: "checker", Kind: "ask", Text: "x", Wait: true}) // l on k
	wantCode(t, err, "WaitCycle")
}

func TestUnreadMovesOnFinish(t *testing.T) {
	c, pool := planned(t, everyone, "")
	within(t, pool, "w0", "l")
	lref, l := at(t, c, "l")
	wref, w := at(t, c, "w0")
	mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "ask", Text: "read"})
	readAll(t, c, wref, w.UID)
	mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "unread"})
	mustSend(t, c, wref, w.UID, Outgoing{To: "checker", Kind: "ask", Text: "never mind"})
	kref, kg := general(t, c, "r1/checker-0")
	if err := c.SetTimer(ctx, wref, w.UID, time.Minute, "x"); err != nil {
		t.Fatal(err)
	}
	if err := c.FinishTask(ctx, wref, w.UID, Result{Text: "x"}); err != nil {
		t.Fatal(err)
	}
	_, g := general(t, c, "r1/writer-0")
	if u := unreadIn(t, c, wref, g); len(u) != 1 || !strings.HasSuffix(u[0].Text, "\nunread") {
		t.Errorf("unread %+v", u)
	}
	if u := unreadIn(t, c, kref, kg); len(u) != 0 {
		t.Errorf("the withdrawn ask is still there: %+v", u)
	}
	if got, done := answers(t, c, lref, l.UID, 1); !done || got[0].Error != "RecipientFailed" {
		t.Errorf("answers %+v", got)
	}
	var timers int
	pool.QueryRow(ctx, `SELECT count(*) FROM timers`).Scan(&timers)
	if timers != 0 {
		t.Error("the timer is still set")
	}
}

func TestThreadLimits(t *testing.T) {
	c, _ := planned(t, everyone, "")
	lref, l := at(t, c, "l")
	at(t, c, "k")
	// Each answers the other's last message with a new one.
	mustSend(t, c, lref, l.UID, Outgoing{To: "checker", Kind: "tell", Text: "1"})
	kref, kg := general(t, c, "r1/checker-0")
	readAll(t, c, kref, kg)
	mustSend(t, c, kref, kg, Outgoing{To: "lead", Kind: "tell", Text: "2"})
	lref, lg := general(t, c, "r1/lead-0")
	readAll(t, c, lref, lg)
	for i := 3; i <= 16; i++ {
		if i%2 == 1 {
			mustSend(t, c, lref, lg, Outgoing{To: "checker", Kind: "tell", Text: "x"})
			readAll(t, c, kref, kg)
		} else {
			mustSend(t, c, kref, kg, Outgoing{To: "lead", Kind: "tell", Text: "x"})
			readAll(t, c, lref, lg)
		}
	}
	_, err := send(t, c, lref, lg, Outgoing{To: "checker", Kind: "tell", Text: "17"})
	wantCode(t, err, "LoopLimit")
}

func TestThreadLength(t *testing.T) {
	c, _ := planned(t, everyone, "")
	lref, l := at(t, c, "l")
	mustSend(t, c, lref, l.UID, Outgoing{To: "checker", Kind: "tell", Text: "1"})
	kref, kg := general(t, c, "r1/checker-0")
	readAll(t, c, kref, kg)
	for range 199 {
		mustSend(t, c, kref, kg, Outgoing{To: "lead", Kind: "tell", Text: "x"})
	}
	_, err := send(t, c, kref, kg, Outgoing{To: "lead", Kind: "tell", Text: "201"})
	wantCode(t, err, "LoopLimit")
	mustSend(t, c, lref, l.UID, Outgoing{To: "checker", Kind: "tell", Text: "a new thread"})
}

func TestTimer(t *testing.T) {
	c, _ := planned(t, "", "")
	ref, v := at(t, c, "root")
	if n := readAll(t, c, ref, v.UID); n == "" {
		t.Error("no reminder, though it waits for nothing")
	}
	for i := range 10 {
		if err := c.SetTimer(ctx, ref, v.UID, time.Duration(i+1)*time.Minute, fmt.Sprintf("note %d\x00", i)); err != nil {
			t.Fatal(err)
		}
	}
	wantCode(t, c.SetTimer(ctx, ref, v.UID, time.Minute, "x"), "InvalidRequest")
	if n := readAll(t, c, ref, v.UID); n != "" {
		t.Errorf("reminder %q", n)
	}
	later(t, c, 90*time.Second)
	later(t, c, 90*time.Second)
	if u := unreadIn(t, c, ref, v.UID); len(u) != 1 || !strings.Contains(u[0].Text, "Notice from Specter") || !strings.Contains(u[0].Text, "note 0") {
		t.Errorf("unread %+v", u)
	}
	wantCode(t, c.SetTimer(ctx, ref, v.UID, time.Millisecond, "x"), "InvalidRequest")
	wantCode(t, c.SetTimer(ctx, ref, v.UID, 25*time.Hour, "x"), "InvalidRequest")
}

func TestMessageResumesBlockedTask(t *testing.T) {
	c, pool := planned(t, everyone, "")
	within(t, pool, "w0", "l")
	lref, l := at(t, c, "l")
	wref, w := at(t, c, "w0")
	if err := c.BlockTask(ctx, wref, w.UID, "Which one?", nil); err != nil {
		t.Fatal(err)
	}
	mustSend(t, c, lref, l.UID, Outgoing{To: "writer-0", Kind: "tell", Text: "The first."})
	if k := taskOf(t, c, "w0"); k.Phase != "Running" || k.Reason != "" {
		t.Errorf("task %+v", k)
	}
}

func contactsOf(t *testing.T, c *Control, address, query string) ContactList {
	t.Helper()
	agents := status(t, c, "r1").Agents
	i := slices.IndexFunc(agents, func(a AgentStatus) bool { return a.Address == address })
	l, err := c.Contacts(ctx, agents[i].UID, query)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// A21: an agent finds whom it may message, and nobody else.
func TestContacts(t *testing.T) {
	c, pool := planned(t, "", "")
	ref, v := at(t, c, "root")
	mustSend(t, c, ref, v.UID, Outgoing{To: "writer-1", Kind: "tell", Text: "x"})
	if _, err := pool.Exec(ctx, `UPDATE agents SET state = 'Paused' WHERE member = 'writer' AND idx = 0`); err != nil {
		t.Fatal(err)
	}
	want := `{"contacts":[{"address":"writer","description":"Writes short texts.","allowed":[{"kind":"ask","types":["question","text"]},{"kind":"tell","types":["question","text"]}],` +
		`"agents":[{"address":"writer-0","state":"paused","waiting":0},{"address":"writer-1","state":"idle","waiting":1}]}]}`
	for _, q := range []string{"", "SHORT", "writer-1"} {
		if b, _ := json.Marshal(contactsOf(t, c, "r1/lead-0", q)); string(b) != want {
			t.Errorf("%q:\n%s\nwant\n%s", q, b, want)
		}
	}
	for _, q := range []string{"checker", "mistakes", "workers", "zzz"} {
		if l := contactsOf(t, c, "r1/lead-0", q); len(l.Contacts) != 0 || l.More {
			t.Errorf("%q: %+v", q, l)
		}
	}
	if l := contactsOf(t, c, "r1/writer-0", ""); len(l.Contacts) != 0 {
		t.Errorf("writer: %+v", l)
	}
}

func listed(l ContactList, address, kind, typ string) bool {
	for _, k := range l.Contacts {
		if k.Address == address || slices.ContainsFunc(k.Agents, func(a ContactAgent) bool { return a.Address == address }) {
			return slices.ContainsFunc(k.Allowed, func(a policy.Allowed) bool { return a.Kind == kind && slices.Contains(a.Types, typ) })
		}
	}
	return false
}

func TestContactsAgreeWithCanSend(t *testing.T) {
	c, _ := planned(t, "", "")
	for _, from := range []string{"lead", "writer", "checker"} {
		l := contactsOf(t, c, "r1/"+from+"-0", "")
		for _, to := range []string{"lead", "writer", "checker", "workers", "lead-0", "writer-1", "checker-0"} {
			for _, kind := range spec.MessageKinds {
				for _, typ := range []string{"text", "question"} {
					d, err := c.CanSend(ctx, runKey("r1"), from+"-0", to, kind, typ)
					if err != nil || d.Allowed != listed(l, to, kind, typ) {
						t.Errorf("%s to %s, %s %s: %+v, %v", from, to, kind, typ, d, err)
					}
				}
			}
		}
	}
	_, err := c.CanSend(ctx, runKey("r1"), "lead-0", "nobody", "tell", "text")
	wantCode(t, err, "UnknownRecipient")
	if d, err := c.CanSend(ctx, runKey("r1"), "lead", "r1/writer-0", "tell", "text"); err != nil || d.Rule != "communication.allow[0]" {
		t.Errorf("%+v %v", d, err)
	}

	r := rand.New(rand.NewSource(1))
	names := []string{"a", "b", "c", "g", "h"}
	some := func(from []string) (out []string) {
		for _, n := range from {
			if r.Intn(2) == 0 {
				out = append(out, n)
			}
		}
		return out
	}
	for range 200 {
		team := spec.Team{Groups: []spec.Group{{Name: "g", Members: []string{"a", "b"}}, {Name: "h", Members: []string{"b", "c"}}}}
		var agents []agentLine
		for _, m := range names[:3] {
			n := 1 + r.Intn(2)
			team.Members = append(team.Members, spec.Member{Name: m, Count: spec.Count{Initial: n, Max: n}})
			for i := range n {
				agents = append(agents, agentLine{member: m, idx: i, state: "idle"})
			}
		}
		for range 3 {
			rule := spec.Rule{From: some(names), To: some(names), Kinds: some(spec.MessageKinds), Types: some([]string{"text"})}
			if r.Intn(4) == 0 {
				team.Communication.Deny = append(team.Communication.Deny, rule)
			} else {
				team.Communication.Allow = append(team.Communication.Allow, rule)
			}
		}
		for _, from := range agents {
			l := contactList(&team, from.member, from.idx, agents, func(string) string { return "" }, "")
			for _, to := range names {
				for _, kind := range spec.MessageKinds {
					target, _ := findTarget(&team, "r1", to)
					if got := mayReach(&team, from.member, from.idx, target, kind, "text").Allowed; got != listed(l, to, kind, "text") {
						t.Fatalf("%s-%d to %s, %s: %v\n%+v", from.member, from.idx, to, kind, got, team)
					}
				}
			}
		}
	}
}

func TestContactsAreLimited(t *testing.T) {
	team := spec.Team{Members: []spec.Member{{Name: "a", Count: spec.Count{Initial: 1, Max: 1}}, {Name: "b", Count: spec.Count{Initial: 150, Max: 150}}},
		Communication: spec.Communication{Allow: []spec.Rule{{From: []string{"a"}, To: []string{"b"}, Kinds: []string{"tell"}, Types: []string{"text"}}}}}
	var agents []agentLine
	for i := range 150 {
		agents = append(agents, agentLine{member: "b", idx: i, state: "idle"})
	}
	l := contactList(&team, "a", 0, agents, func(string) string { return "" }, "")
	if !l.More || len(l.Contacts) != 1 || len(l.Contacts[0].Agents) != 99 {
		t.Errorf("%d agents, more: %v", len(l.Contacts[0].Agents), l.More)
	}
}
