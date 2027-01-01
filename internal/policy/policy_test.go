package policy

import (
	"os"
	"reflect"
	"testing"

	"specter/internal/spec"
)

func small(t *testing.T) *spec.Team {
	t.Helper()
	f, err := os.Open("../spec/testdata/small-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	objs, problems := spec.Decode("x", f)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	return objs[len(objs)-1].Spec.(*spec.Team)
}

func TestMessage(t *testing.T) {
	team := small(t)
	check := func(from, to, kind, typ string, allowed bool, rule string) {
		t.Helper()
		if d := Message(team, from, to, kind, typ); d.Allowed != allowed || d.Rule != rule {
			t.Errorf("%s to %s, %s %s: %+v", from, to, kind, typ, d)
		}
	}
	check("lead", "writer", "ask", "question", true, "communication.allow[0]")
	check("lead", "writer", "ask", "poem", false, NoRule)
	check("writer", "lead", "tell", "text", false, NoRule)
	check("lead", "checker", "tell", "text", false, NoRule)

	rules := &team.Communication
	rules.Allow = append(rules.Allow, spec.Rule{From: []string{"workers"}, To: []string{"workers"}, Kinds: []string{"tell"}, Types: []string{"text"}})
	check("writer", "checker", "tell", "text", true, "communication.allow[1]")
	check("writer", "writer", "tell", "text", true, "communication.allow[1]")
	rules.Deny = []spec.Rule{{From: []string{"checker"}, To: []string{"lead"}}, {From: []string{"lead"}, To: []string{"workers"}}}
	check("lead", "writer", "tell", "text", false, "communication.deny[1]")
	check("lead", "writer", "ask", "question", false, "communication.deny[1]")
	check("writer", "checker", "tell", "text", true, "communication.allow[1]")
}

func TestPermitted(t *testing.T) {
	team := small(t)
	want := []Allowed{{Kind: "ask", Types: []string{"question", "text"}}, {Kind: "tell", Types: []string{"question", "text"}}}
	if got := Permitted(team, "lead", []string{"writer"}); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v", got)
	}
	team.Communication.Deny = []spec.Rule{{From: []string{"lead"}, Kinds: []string{"ask"}, Types: []string{"question"}}, {Kinds: []string{"tell"}}}
	if got := Permitted(team, "lead", []string{"writer"}); !reflect.DeepEqual(got, []Allowed{{Kind: "ask", Types: []string{"text"}}}) {
		t.Errorf("got %+v", got)
	}
	if got := Permitted(team, "writer", []string{"lead"}); len(got) != 0 {
		t.Errorf("got %+v", got)
	}
}

func TestPower(t *testing.T) {
	team := small(t)
	for _, tt := range []struct {
		supervisor, member, power string
		want                      bool
	}{{"lead", "writer", "assign", true}, {"lead", "checker", "cancel", true}, {"checker", "writer", "review", true},
		{"checker", "writer", "assign", false}, {"lead", "writer", "review", false}, {"writer", "lead", "assign", false}} {
		if got := team.HasPower(tt.supervisor, tt.member, tt.power); got != tt.want {
			t.Errorf("%+v: %v", tt, got)
		}
	}
}

func TestRateOfRule(t *testing.T) {
	team := small(t)
	team.Communication.Allow = append(team.Communication.Allow,
		spec.Rule{From: []string{"workers"}, To: []string{"lead"}, Kinds: []string{"tell"}, Types: []string{"text"}, Rate: "2/m"})
	if d := Message(team, "writer", "lead", "tell", "text"); d.Index != 1 || d.Rate != "2/m" {
		t.Errorf("%+v", d)
	}
	if d := Message(team, "lead", "writer", "tell", "text"); d.Index != 0 || d.Rate != "" {
		t.Errorf("%+v", d)
	}
}
