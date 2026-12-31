package host

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/spec"
)

// A14: every message is read once and in order, though answers to its sender
// are lost and the recipient crashes.
func TestA14(t *testing.T) {
	team := "  interactive: true\n  entrypoint: lead\n" + crew + "  communication: {allow: [{from: [lead], to: [writer, checker], kinds: [tell, ask], types: [text]}]}\n"
	r := startSmall(t, done, team, reacting())
	r.until("the lead waits", func(*control.RunStatus) bool { return len(r.model.requests()) > 0 })
	agent := func(address string) control.AgentStatus {
		all := r.status().Agents
		return all[slices.IndexFunc(all, func(a control.AgentStatus) bool { return a.Address == address })]
	}
	lead := agent("r1/lead-0")
	ref := control.AgentRef{UID: lead.UID, Epoch: lead.Epoch}
	work, err := r.Work(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	from := work.Conversations[0].UID
	servers := []*control.Control{r.Control, control.New(r.pool, t.TempDir())}
	random := rand.New(rand.NewPCG(14, 0))
	lost := 0
	send := func(m control.Outgoing) (a control.Accepted) {
		for {
			a, err := servers[random.IntN(2)].SendMessage(ctx, ref, from, m, nil)
			if err == nil && random.IntN(3) == 0 {
				lost++
				err = errors.New("the answer was lost")
			}
			if err == nil {
				return a
			}
			if control.Code(err) != "" {
				t.Fatal(err)
			}
		}
	}
	numbered := func(i int) control.Outgoing {
		return control.Outgoing{ID: control.MessageID(from, fmt.Sprint(i)), To: "writer-0", Kind: "tell", Type: spec.TextType, Text: fmt.Sprintf("number %d.", i)}
	}
	for i := 1; i <= 100; i++ {
		send(numbered(i))
		if i == 33 || i == 66 {
			r.host.kill(agent("r1/writer-0").UID)
		}
	}
	number := regexp.MustCompile(`number (\d+)\.`)
	var read []int
	r.until("all are read", func(*control.RunStatus) bool {
		all, err := r.Transcripts(ctx, by(fmt.Sprint(time.Now().UnixNano())), run1, "writer-0")
		if err != nil {
			t.Fatal(err)
		}
		read = nil
		for _, v := range all {
			for _, m := range v.Turns {
				for _, found := range number.FindAllStringSubmatch(m.Text, -1) {
					n, _ := strconv.Atoi(found[1])
					read = append(read, n)
				}
			}
		}
		return len(read) >= 100
	})
	for i, n := range read {
		if n != i+1 {
			t.Fatalf("after %d lost answers, read %v", lost, read)
		}
	}
	if len(read) != 100 || lost < 20 || agent("r1/writer-0").Epoch != 3 {
		t.Errorf("%d read, %d answers lost, epoch %d", len(read), lost, agent("r1/writer-0").Epoch)
	}
	before := r.number(`SELECT count(*) FROM inbox`)
	send(numbered(1))
	if n := r.number(`SELECT count(*) FROM inbox`); n != before {
		t.Errorf("an old message was delivered again: %d, not %d", n, before)
	}

	if err := r.PauseAgent(ctx, by("pause"), run1, "checker-0"); err != nil {
		t.Fatal(err)
	}
	old := send(control.Outgoing{ID: control.MessageID(from, "ask"), To: "checker-0", Kind: "ask", Type: spec.TextType, Text: "Well?", Deadline: time.Second})
	r.until("it is a dead letter", func(*control.RunStatus) bool {
		all, err := r.DeadLetters(ctx, "default", "r1")
		return err == nil && len(all) == 1 && all[0].ID == fmt.Sprintf("m%d", old.Number)
	})
	a, err := r.ResendMessage(ctx, by("resend"), run1, old.Number, 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if n := r.number(fmt.Sprintf(`SELECT count(*) FROM inbox a JOIN inbox b ON b.id = a.resend_of
		WHERE a.number = %d AND b.number = %d AND a.id <> b.id AND a.deadline > now() + interval '4 minutes' AND b.deadline < now()`, a.Number, old.Number)); n != 1 {
		t.Errorf("m%d is not a new message in place of m%d", a.Number, old.Number)
	}
}
