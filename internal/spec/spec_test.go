package spec

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func example(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/one-agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func none(Key) (*Object, bool) { return nil, false }

func TestDecodeExample(t *testing.T) {
	objs, problems := Decode("team.yaml", strings.NewReader(example(t)))
	problems = append(problems, Validate(objs, none)...)
	if len(objs) != 4 || len(problems) != 0 {
		t.Fatalf("got %d objects, problems %v", len(objs), problems)
	}
	for _, o := range objs {
		if o.Metadata.Project != "default" {
			t.Errorf("%s: project %q", o.Kind, o.Metadata.Project)
		}
	}
	role := objs[2].Spec.(*Role)
	if role.MaxConcurrentTasks != 1 || role.Context.CompactAt != 0.8 ||
		role.Restart != (Restart{MaxRestarts: 5, Window: Duration(10 * time.Minute)}) {
		t.Errorf("role defaults: %+v", role)
	}
	team := objs[3].Spec.(*Team)
	if team.Members[0].Count != (Count{Initial: 1, Max: 1}) {
		t.Errorf("count: %+v", team.Members[0].Count)
	}
	if objs[3].Pos != "team.yaml:25" {
		t.Errorf("pos: %s", objs[3].Pos)
	}
}

// What is stored must decode to the same thing.
func TestJSONRoundTrip(t *testing.T) {
	objs, _ := Decode("team.yaml", strings.NewReader(example(t)))
	for _, o := range objs {
		b, err := json.Marshal(o)
		if err != nil {
			t.Fatal(err)
		}
		again, problems := Decode("", strings.NewReader(string(b)))
		if len(problems) != 0 || len(again) != 1 {
			t.Fatalf("%s: %v", b, problems)
		}
		b2, _ := json.Marshal(again[0])
		if string(b) != string(b2) {
			t.Errorf("changed:\n%s\n%s", b, b2)
		}
		var direct Object
		if err := json.Unmarshal(b, &direct); err != nil {
			t.Fatal(err)
		}
		b3, _ := json.Marshal(&direct)
		if string(b) != string(b3) {
			t.Errorf("changed by UnmarshalJSON:\n%s\n%s", b, b3)
		}
	}
}

func TestDecodeEmptyDocument(t *testing.T) {
	for _, in := range []string{"", "---\n---\n", "---\n# only a comment\n---\n"} {
		objs, problems := Decode("x", strings.NewReader(in))
		if len(objs) != 0 || len(problems) != 0 {
			t.Errorf("%q: %v %v", in, objs, problems)
		}
	}
}

func TestProblems(t *testing.T) {
	const run = `
---
apiVersion: specter/v1alpha1
kind: TeamRun
metadata: {name: r1}
spec:
  teamRef: solo
  task: {input: {text: hi}}
`
	workspace := "---\napiVersion: specter/v1alpha1\nkind: Workspace\nmetadata: {name: w}\nspec: {}\n"
	role2 := "---\napiVersion: specter/v1alpha1\nkind: Role\nmetadata: {name: writer}\nspec:\n  description: again\n  prompt: {text: x}\n  model: {endpointRef: scripted, name: test-model}\n"
	teamField := func(s string) [2]string {
		return [2]string{"  entrypoint: writer\n", "  entrypoint: writer\n  " + s + "\n"}
	}
	roleField := func(s string) [2]string {
		return [2]string{"  ruleSets: [house-rules]\n", "  ruleSets: [house-rules]\n  " + s + "\n"}
	}
	runField := func(s string) [2]string { return [2]string{"  teamRef: solo\n", "  teamRef: solo\n  " + s + "\n"} }
	tests := []struct {
		name            string
		replace         [2]string
		add             string
		code, field, in string
	}{
		{"typo", [2]string{"prompt: {text", "promt: {text"}, "", "UnknownField", "spec.promt", ""},
		{"nested typo", [2]string{"budget: {turns", "budget: {turn"}, "", "UnknownField", "spec.budget.turn", ""},
		{"typo in list", [2]string{"roleRef: writer", "rolRef: writer"}, "", "UnknownField", "spec.members[0].rolRef", ""},
		{"wrong type", [2]string{"turns: 10", "turns: many"}, "", "InvalidValue", "spec.budget.turns", ""},
		{"negative", [2]string{"turns: 10", "turns: -1"}, "", "InvalidValue", "spec.budget.turns", ""},
		{"zero budget", [2]string{"turns: 10", "turns: 0"}, "", "InvalidValue", "spec.budget.turns", "leave it out"},
		{"zero count", [2]string{"roleRef: writer}", "roleRef: writer, count: 0}"}, "", "InvalidValue", "spec.members[0].count", ""},
		{"zero deadline", [2]string{"{input: {text: hi}}", "{input: {text: hi}, deadline: 0s}"}, run, "InvalidValue", "spec.task.deadline", ""},
		{"bad duration", roleField("restart: {window: 10}"), "", "InvalidValue", "spec.restart.window", ""},
		{"name", [2]string{"metadata: {name: writer}", "metadata: {name: Writer}"}, "", "InvalidName", "metadata.name", ""},
		{"no name", [2]string{"metadata: {name: writer}", "metadata: {}"}, "", "InvalidName", "metadata.name", ""},
		{"duplicate", [2]string{}, role2, "DuplicateObject", "metadata.name", "x.yaml:15 and x.yaml:34"},
		{"unknown role", [2]string{"roleRef: writer", "roleRef: nobody"}, "", "NotFound", "spec.members[0].roleRef", ""},
		{"unknown endpoint", [2]string{"endpointRef: scripted", "endpointRef: nope"}, "", "NotFound", "spec.model.endpointRef", ""},
		{"unknown model", [2]string{"scripted, name: test-model", "scripted, name: nope"}, "", "NotFound", "spec.model.name", ""},
		{"unknown rules", [2]string{"[house-rules]", "[nope]"}, "", "NotFound", "spec.ruleSets[0]", ""},
		{"no entrypoint", [2]string{"  entrypoint: writer\n", ""}, "", "MissingEntrypoint", "spec", ""},
		{"wrong entrypoint", [2]string{"entrypoint: writer", "entrypoint: other"}, "", "NotFound", "spec.entrypoint", ""},
		{"same member", [2]string{"  runBudget", "    - {name: writer, roleRef: writer}\n  runBudget"}, "", "DuplicateName", "spec.members[1].name", ""},
		{"reserved", [2]string{"{name: writer, roleRef", "{name: operator, roleRef"}, "", "ReservedName", "spec.members[0].name", ""},
		{"required", [2]string{"  description: Writes short texts.\n", ""}, "", "Required", "spec.description", ""},
		{"run without task", [2]string{"  task: {input: {text: hi}}\n", ""}, run, "Required", "spec.task", ""},
		{"run without input", [2]string{"{input: {text: hi}}", "{deadline: 1h}"}, run, "Required", "spec.task.input", ""},
		{"run of no team", [2]string{"teamRef: solo", "teamRef: other"}, run, "NotFound", "spec.teamRef", ""},
		{"bad schema", [2]string{"{input: {text: hi}}", "{input: {text: hi}, resultSchema: {type: 5}}"}, run, "InvalidValue", "spec.task.resultSchema", ""},
		{"api version", [2]string{"specter/v1alpha1\nkind: Team", "specter/v2\nkind: Team"}, "", "InvalidValue", "apiVersion", ""},
		{"unknown kind", [2]string{"kind: Team", "kind: Teem"}, "", "UnknownKind", "kind", ""},
		{"later kind", [2]string{}, workspace, "NotYetSupported", "kind", ""},
		{"hierarchy", teamField("hierarchy: [{supervisor: writer, over: [writer], powers: [assign]}]"), "", "NotYetSupported", "spec.hierarchy", ""},
		{"communication", teamField("communication: {allow: []}"), "", "NotYetSupported", "spec.communication", ""},
		{"plan", teamField("plan: [{name: a, assignee: writer, input: x}]"), "", "NotYetSupported", "spec.plan", ""},
		{"workspaces", teamField("workspaces: [{workspaceRef: w}]"), "", "NotYetSupported", "spec.workspaces", ""},
		{"two members", [2]string{"  runBudget", "    - {name: other, roleRef: writer}\n  runBudget"}, "", "NotYetSupported", "spec.members", ""},
		{"count", [2]string{"roleRef: writer}", "roleRef: writer, count: 2}"}, "", "NotYetSupported", "spec.members[0].count", ""},
		{"tools", roleField("tools: [{serverRef: b, allow: [x]}]"), "", "NotYetSupported", "spec.tools", ""},
		{"sandbox", roleField("sandbox: {profileRef: p}"), "", "NotYetSupported", "spec.sandbox", ""},
		{"secrets", roleField("secrets: []"), "", "NotYetSupported", "spec.secrets", ""},
		{"compaction", roleField("context: {compactAt: 0.5}"), "", "NotYetSupported", "spec.context.compactAt", ""},
		{"service", runField("mode: service"), run, "NotYetSupported", "spec.mode", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := example(t) + tt.add
			if tt.replace[0] != "" {
				if !strings.Contains(text, tt.replace[0]) {
					t.Fatalf("nothing to replace: %q", tt.replace[0])
				}
				text = strings.ReplaceAll(text, tt.replace[0], tt.replace[1])
			}
			objs, problems := Decode("x.yaml", strings.NewReader(text))
			problems = append(problems, Validate(objs, none)...)
			for _, p := range problems {
				if p.Code == tt.code && p.Field == tt.field && strings.Contains(p.Message, tt.in) {
					if !strings.HasPrefix(p.Pos, "x.yaml:") {
						t.Errorf("no position: %+v", p)
					}
					return
				}
			}
			t.Errorf("want %s %s, got %+v", tt.code, tt.field, problems)
		})
	}
}

func TestProblemPosition(t *testing.T) {
	text := strings.Replace(example(t), "  prompt: {text", "  promt: {text", 1)
	_, problems := Decode("team.yaml", strings.NewReader(text))
	if len(problems) == 0 || problems[0].String() != "team.yaml:20: spec.promt: unknown field" {
		t.Errorf("got %v", problems)
	}
}

func TestStoredReferences(t *testing.T) {
	objs, _ := Decode("x", strings.NewReader(example(t)))
	stored := func(k Key) (*Object, bool) {
		for _, o := range objs {
			if o.Key() == k {
				return o, true
			}
		}
		return nil, false
	}
	if p := Validate(objs[3:], stored); len(p) != 0 {
		t.Errorf("stored role not used: %v", p)
	}
	if p := Validate(objs[3:], none); len(p) == 0 {
		t.Error("missing role accepted")
	}
}

func TestSyntaxError(t *testing.T) {
	_, problems := Decode("x.yaml", strings.NewReader("a: [1"))
	if len(problems) != 1 || problems[0].Code != "InvalidYAML" {
		t.Errorf("got %v", problems)
	}
}

func TestDuration(t *testing.T) {
	for in, want := range map[string]time.Duration{"30s": 30 * time.Second, "10m": 10 * time.Minute, "4h": 4 * time.Hour, "90d": 90 * 24 * time.Hour} {
		d, err := ParseDuration(in)
		if err != nil || time.Duration(d) != want || d.String() != in {
			t.Errorf("%s: %v %v", in, d, err)
		}
	}
	for _, in := range []string{"10", "-1s", "1.5h", "", "5", "s", "1w", "99999999999999999999d", "200000d", "0s"} {
		if d, err := ParseDuration(in); err == nil {
			t.Errorf("%q accepted as %v", in, d)
		}
	}
}

// PostgreSQL cannot store NUL in JSON, so it must be refused with a reason.
func TestNULRefused(t *testing.T) {
	for old, field := range map[string]string{
		"text: Write in plain English.": "spec.text",
		"metadata: {name: house-rules}": "metadata.labels.a",
	} {
		text := map[string]string{"spec.text": `text: "a\0b"`, "metadata.labels.a": `metadata: {name: house-rules, labels: {a: "\0"}}`}[field]
		_, problems := Decode("x", strings.NewReader(strings.Replace(example(t), old, text, 1)))
		if len(problems) != 1 || problems[0].Field != field || !strings.Contains(problems[0].Message, "NUL") {
			t.Errorf("%s: %v", field, problems)
		}
	}
	if _, problems := DecodeJSON([]byte(`{"apiVersion":"specter/v1alpha1","kind":"RuleSet","metadata":{"name":"a"},"spec":{"text":"\u0000"}}`)); len(problems) != 1 {
		t.Errorf("%v", problems)
	}
}

// Measured times are sent in statuses, so clients must be able to read them.
// In a spec they are still refused.
func TestMeasuredTimeRoundTrip(t *testing.T) {
	for _, d := range []time.Duration{0, 3 * time.Millisecond, 3001 * time.Millisecond, 90500 * time.Millisecond, 48 * time.Hour} {
		b, _ := json.Marshal(Duration(d))
		var got Duration
		if err := json.Unmarshal(b, &got); err != nil || time.Duration(got) != d {
			t.Errorf("%s read as %v, %v", b, time.Duration(got), err)
		}
	}
	for _, v := range []string{`"3ms"`, `"1.5h"`, `"0s"`, `30`} {
		if _, problems := DecodeBudget([]byte(`{"activeTime": ` + v + `}`)); len(problems) != 1 || problems[0].Field != "spec.budget.activeTime" {
			t.Errorf("%s: %v", v, problems)
		}
	}
}
