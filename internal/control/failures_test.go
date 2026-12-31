package control

import (
	"strings"
	"testing"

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
