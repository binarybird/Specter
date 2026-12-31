package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
)

func TestDeadLetterCommands(t *testing.T) {
	c := startTeam(t, "")
	ctx := context.Background()
	wanted, err := c.Wanted(ctx)
	if err != nil || len(wanted) != 1 {
		t.Fatalf("%+v %v", wanted, err)
	}
	a, err := c.StartAgent(ctx, wanted[0].AgentUID)
	if err != nil {
		t.Fatal(err)
	}
	ref := control.AgentRef{UID: a.AgentUID, Epoch: a.Epoch}
	work, err := c.Work(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		m := control.Outgoing{ID: control.MessageID(work.Conversations[0].UID, id), To: "writer", Kind: "ask", Type: "text", Text: "Which \x1b[31mcolor?", Deadline: time.Minute}
		if _, err := c.SendMessage(ctx, ref, work.Conversations[0].UID, m, nil); err != nil {
			t.Fatal(err)
		}
	}
	want(t, specter("dead-letters", "list"), 0, "no dead letters")
	runs, err := c.ActiveRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(ctx, runs[0], time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	r := specter("dead-letters", "list", "--run", "r1")
	want(t, r, 0, "r1/m1", "r1/lead-0", "r1/writer-0", "Timeout", "specter dead-letters show")
	if strings.Contains(r.out, "color") {
		t.Error("the list shows content")
	}
	want(t, specter("dead-letters", "list", "--run", "other"), 0, "no dead letters")
	r = specter("dead-letters", "show", "r1/m1")
	want(t, r, 0, "Which", "color?", "Timeout", "specter dead-letters resend r1/m1")
	if strings.Contains(r.out, "\x1b") {
		t.Error("control characters reach the terminal")
	}
	want(t, specter("dead-letters", "resend", "r1/m1", "--deadline", "5m"), 0, "r1/m1 was sent again as r1/m", "to r1/writer-")
	want(t, specter("dead-letters", "resend", "r1/m1"), 1, "resent already")
	want(t, specter("dead-letters", "discard", "r1/m2"), 0, "r1/m2 discarded")
	want(t, specter("dead-letters", "list"), 0, "resent", "discarded")
	for _, args := range [][]string{{"dead-letters"}, {"dead-letters", "burn", "r1/m1"}, {"dead-letters", "show", "m1"}, {"dead-letters", "show", "r1/writer"}, {"dead-letters", "resend", "r1/m2", "--deadline", "soon"}} {
		if r := specter(args...); r.code != 2 {
			t.Errorf("%v: %+v", args, r)
		}
	}
}
