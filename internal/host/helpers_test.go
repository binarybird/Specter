package host

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"specter/internal/control"
	"specter/internal/model"
	"specter/internal/spec"
)

// startSmall runs the small team. If teamSpec is not empty, it takes the
// place of the team's spec.
func startSmall(t *testing.T, script, teamSpec string, edit func(*Options)) *rig {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/small-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	if teamSpec != "" {
		text = text[:strings.Index(text, "kind: Team\n")] + "kind: Team\nmetadata: {name: small}\nspec:\n" + teamSpec
	}
	if edit == nil {
		edit = func(*Options) {}
	}
	return startDefs(t, script, text+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: small, task: {input: {text: Say hello}}}\n", edit)
}

// A task that nobody can help ends its run.
func TestBlockedTaskEndsRun(t *testing.T) {
	r := startSmall(t, `  - {toolCalls: [{name: task_block, args: {reason: No pen}}]}`, alone+"  entrypoint: lead\n"+crew, nil)
	s := r.until("Failed", func(s *control.RunStatus) bool { return s.Phase == "Failed" })
	if k := root(s); k.Phase != "Failed" || k.Reason != "AgentBlocked" || k.Note != "No pen" {
		t.Errorf("root %+v", k)
	}
	for _, a := range s.Agents {
		if a.State != "Stopped" {
			t.Errorf("%s is %s", a.Address, a.State)
		}
	}
}

const crew = `  members:
    - {name: lead, roleRef: lead}
    - {name: writer, roleRef: writer, count: 2}
    - {name: checker, roleRef: checker}
`

func textOf(q model.Request) string {
	var b strings.Builder
	b.WriteString(q.System)
	for _, m := range q.Messages {
		b.WriteString("\n" + m.Text)
		for _, r := range m.ToolResults {
			b.WriteString("\n" + r.Error + " " + r.Text)
		}
	}
	return b.String()
}

// reaction is a tool call that a model makes once in a conversation, when what
// it is shown holds both texts.
type reaction struct{ who, seen, tool, args string }

// reacting replaces the script by a model that goes by what it is shown, and
// not by how many replies it has given. The first reaction that fits and has not
// been used is next. Without one, the model stops.
func reacting(all ...reaction) func(*Options) {
	return func(o *Options) {
		p, _ := o.Providers(spec.ModelEndpoint{})
		p.(*recorder).Provider = reactions(all)
	}
}

type reactions []reaction

func (all reactions) Call(_ context.Context, q model.Request) (model.Message, *model.Usage, error) {
	used, text := map[string]bool{}, textOf(q)
	for _, m := range q.Messages {
		for _, c := range m.ToolCalls {
			used[c.ID] = true
		}
	}
	for i, r := range all {
		if id := fmt.Sprint("reaction-", i); !used[id] && strings.Contains(text, r.who) && strings.Contains(text, r.seen) {
			return model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: id, Name: r.tool, Args: r.args}}}, &model.Usage{}, nil
		}
	}
	return model.Message{Role: "assistant", Text: "Waiting."}, &model.Usage{}, nil
}

// waiting is a model that does not answer while its run is not ready for it.
type waiting struct {
	model.Provider
	not func(model.Request) bool
}

func (w waiting) Call(ctx context.Context, q model.Request) (model.Message, *model.Usage, error) {
	for w.not(q) {
		select {
		case <-time.After(5 * time.Millisecond):
		case <-ctx.Done():
			return model.Message{}, nil, ctx.Err()
		}
	}
	return w.Provider.Call(ctx, q)
}

// heldBack delays replies for as long as hold says, so that the order of events
// does not depend on how fast the machine is.
func heldBack(o *Options, hold func(model.Request) bool) func(spec.ModelEndpoint) (model.Provider, error) {
	made := o.Providers
	return func(e spec.ModelEndpoint) (model.Provider, error) {
		p, err := made(e)
		return waiting{p, hold}, err
	}
}
