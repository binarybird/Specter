package control

import (
	"strings"
	"testing"

	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

func TestCommitSummary(t *testing.T) {
	c, pool, a, ref := started(t, "")
	if err := commit(c, ref, reserve(t, c, ref, a.Conv, 10), nil, reply("one"), &model.Usage{Tokens: 70, CachedTokens: 30}, 0); err != nil {
		t.Fatal(err)
	}
	r, err := c.Reserve(ctx, ref, a.Conv, spec.Budget{Tokens: 10, Turns: 1})
	if err != nil || r.Context != 100 {
		t.Fatalf("%+v %v", r, err)
	}
	m, err := c.CommitSummary(ctx, ref, r.ID, "All about one.", &model.Usage{Tokens: 40}, 0)
	if err != nil || !m.Summary || !strings.HasSuffix(m.Text, "All about one.") {
		t.Fatalf("%+v %v", m, err)
	}
	turns, err := c.Turns(ctx, a.Conv)
	if err != nil || len(turns) != 1 || turns[0].Text != m.Text || !turns[0].Summary {
		t.Errorf("%+v %v", turns, err)
	}
	if u := status(t, c, "r1").Used; u.Tokens != 110 || u.Turns != 1 || number(t, pool, `SELECT count(*) FROM turns`) != 2 {
		t.Errorf("%+v", u)
	}
	again, err := c.Reserve(ctx, ref, a.Conv, spec.Budget{Tokens: 10, Turns: 1})
	if err != nil || again.Context != 0 || again.Edits == r.Edits {
		t.Errorf("%+v after %+v, %v", again, r, err)
	}
	if _, err := c.CommitSummary(ctx, ref, r.ID, "Again.", nil, 0); err == nil {
		t.Error("stored twice")
	}
}

func TestSummaryIsScrubbed(t *testing.T) {
	c, _, a, ref := started(t, "")
	withSecret(t, c)
	r, err := c.Reserve(ctx, ref, a.Conv, spec.Budget{Tokens: 10, Turns: 1})
	if err != nil {
		t.Fatal(err)
	}
	m, err := c.CommitSummary(ctx, ref, r.ID, "The password is "+hard, nil, 0)
	if err != nil || strings.Contains(m.Text, hard) || !strings.Contains(m.Text, "[secret:") {
		t.Errorf("%+v %v", m, err)
	}
}

func TestSummaryKeepsQuestions(t *testing.T) {
	c, _ := planned(t, everyone, "")
	lead, v := at(t, c, "l")
	for _, m := range []Outgoing{{Kind: "ask", Text: "Which\ncolor?"}, {Kind: "ask", Text: "Which size?"}, {Kind: "tell", Text: "By the way."}} {
		m.To = "checker"
		mustSend(t, c, lead, v.UID, m)
	}
	ref, g := general(t, c, "r1/checker-0")
	readAll(t, c, ref, g)
	mustSend(t, c, lead, v.UID, Outgoing{To: "checker", Kind: "ask", Text: "Unread?"})
	if err := c.Reply(ctx, ref, g, 2, Outgoing{Type: "text", Text: "Big."}, false, nil); err != nil {
		t.Fatal(err)
	}
	m, err := c.CommitSummary(ctx, ref, reserve(t, c, ref, g, 10), "Said big.", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != summaryHeading+"Said big.\n\nThese messages still need your answer:\n\nMessage m1 from r1/lead-0 (ask). Answer with reply.\nWhich\ncolor?" {
		t.Error(m.Text)
	}
	if err := c.Reply(ctx, ref, g, 1, Outgoing{Type: "text", Text: "Blue."}, false, nil); err != nil {
		t.Fatal(err)
	}
	if u := unreadIn(t, c, ref, g); len(u) != 1 || !strings.Contains(u[0].Text, "Unread?") {
		t.Errorf("%+v", u)
	}
}
