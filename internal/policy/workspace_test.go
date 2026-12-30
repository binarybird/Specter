package policy

import (
	"os"
	"slices"
	"testing"

	"specter.dev/specter/internal/spec"
)

func shared(t *testing.T) *spec.Team {
	t.Helper()
	f, err := os.Open("../spec/testdata/shared-work.yaml")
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

func TestWorkspaceAccess(t *testing.T) {
	team := shared(t)
	check := func(member, workspace string, part Part, level string, want bool) {
		t.Helper()
		if got := Workspace(team, member, workspace, part, level); got != want {
			t.Errorf("%s %s %s: %v", member, part, level, got)
		}
	}
	check("reader", "notes", Collections, "read", true) // append includes read
	check("reader", "notes", Collections, "append", true)
	check("reader", "notes", Collections, "write", false)
	check("reader", "notes", WorkLog, "claim", true)
	check("reader", "notes", Files, "write", false)
	check("checker", "notes", Collections, "append", true)
	check("checker", "notes", Files, "read", false)
	check("lead", "notes", Files, "write", true) // the most permissive entry wins
	check("lead", "notes", WorkLog, "claim", false)
	check("outsider", "notes", Files, "read", false)
	check("reader", "other", Files, "read", false)
	check("reader", "notes", Files, "nonsense", false)
	check("outsider", "notes", Files, "none", false) // not something to ask for

	team.Groups = []spec.Group{{Name: "all", Members: []string{"outsider", "reader"}}}
	team.Workspaces[0].Access = append(team.Workspaces[0].Access, spec.Access{Members: []string{"all"}, Artifacts: "read"})
	check("outsider", "notes", Artifacts, "read", true)
	check("reader", "notes", Artifacts, "write", true)
}

func TestPathAccess(t *testing.T) {
	team := shared(t)
	for _, tt := range []struct {
		member, level, path string
		want                bool
	}{{"lead", "write", "reports/a.md", true}, {"lead", "write", "reports", true}, {"lead", "read", "x.md", true}, {"lead", "read", "reports/a.md", true},
		{"lead", "write", "x.md", false}, {"lead", "write", "reports2/a.md", false}, {"reader", "read", "x.md", true}, {"outsider", "read", "x.md", false}} {
		if got := Path(team, tt.member, "notes", tt.level, tt.path); got != tt.want {
			t.Errorf("%+v: %v", tt, got)
		}
	}
	if all, _ := Prefixes(team, "lead", "notes", "read"); !all {
		t.Error("lead reads everything")
	}
	if all, prefixes := Prefixes(team, "lead", "notes", "write"); all || !slices.Equal(prefixes, []string{"reports"}) {
		t.Errorf("lead writes %v %v", all, prefixes)
	}
	if all, prefixes := Prefixes(team, "outsider", "notes", "read"); all || len(prefixes) != 0 {
		t.Errorf("outsider reads %v %v", all, prefixes)
	}
}
