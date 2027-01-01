package spec

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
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
	secret := "---\napiVersion: specter/v1alpha1\nkind: PolicyHook\nmetadata: {name: s}\nspec: {}\n"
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
		{"later kind", [2]string{}, secret, "NotYetSupported", "kind", ""},
		{"exports", teamField("exports: [{name: w}]"), "", "NotYetSupported", "spec.exports", ""},
		{"tools", roleField("tools: [{serverRef: b, allow: [x]}]"), "", "NotFound", "spec.tools[0].serverRef", ""},
		{"sandbox", roleField("sandbox: {profileRef: p}"), "", "NotYetSupported", "spec.sandbox", ""},
		{"secrets", roleField("secrets: []"), "", "NotYetSupported", "spec.secrets", ""},
		{"compaction", roleField("context: {compactAt: 0.95}"), "", "InvalidValue", "spec.context.compactAt", ""},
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

func smallTeam(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/small-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDecodeSmallTeam(t *testing.T) {
	objs, problems := Decode("x", strings.NewReader(smallTeam(t)))
	if problems = append(problems, Validate(objs, none)...); len(problems) != 0 {
		t.Fatal(problems)
	}
	team := objs[4].Spec.(*Team)
	if team.Communication.Limits != (MessageLimits{16, 200, 1000}) || team.Members[1].Count != (Count{2, 2}) {
		t.Errorf("got %+v", team)
	}
	b, _ := json.Marshal(objs[4])
	var again Object
	if err := json.Unmarshal(b, &again); err != nil || !reflect.DeepEqual(again.Spec, objs[4].Spec) {
		t.Errorf("changed in a round trip: %v\n%s", err, b)
	}
}

func TestTeamProblems(t *testing.T) {
	const run = "---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec:\n  teamRef: small\n  task: {input: {text: hi}}\n"
	add := func(s string) [2]string {
		return [2]string{"  entrypoint: lead\n", "  entrypoint: lead\n  " + s + "\n"}
	}
	allow := "{from: [lead], to: [writer], kinds: [tell, ask], types: [text, question]}"
	rule := func(s string) [2]string { return [2]string{allow, s} }
	const required = "    - {name: site, description: x}\n"
	tests := []struct {
		name        string
		replace     [2]string
		add         string
		code, field string
	}{
		{"entrypoint count", [2]string{"roleRef: lead}", "roleRef: lead, count: 2}"}, "", "InvalidValue", "spec.members[0].count"},
		{"too many agents", [2]string{"count: 2", "count: 501"}, "", "InvalidValue", "spec.members"},
		{"group as member", [2]string{"{name: workers", "{name: lead"}, "", "DuplicateName", "spec.groups[0].name"},
		{"unknown in group", [2]string{"members: [writer, checker]", "members: [nobody]"}, "", "NotFound", "spec.groups[0].members[0]"},
		{"unknown over", [2]string{"over: [workers]", "over: [nobody]"}, "", "NotFound", "spec.hierarchy[0].over[0]"},
		{"unknown supervisor", [2]string{"supervisor: checker", "supervisor: nobody"}, "", "NotFound", "spec.hierarchy[1].supervisor"},
		{"unknown sender", rule("{from: [nobody], to: [writer], kinds: [tell], types: [text]}"), "", "NotFound", "spec.communication.allow[0].from[0]"},
		{"unknown recipient", rule("{from: [lead], to: [nobody], kinds: [tell], types: [text]}"), "", "NotFound", "spec.communication.allow[0].to[0]"},
		{"incomplete rule", rule("{from: [lead], to: [writer], kinds: [tell]}"), "", "Required", "spec.communication.allow[0].types"},
		{"unknown type", rule("{from: [lead], to: [writer], kinds: [tell], types: [poem]}"), "", "NotFound", "spec.communication.allow[0].types[0]"},
		{"gather", rule("{from: [lead], to: [writer], kinds: [gather], types: [text]}"), "", "NotYetSupported", "spec.communication.allow[0].kinds[0]"},
		{"bad kind", rule("{from: [lead], to: [writer], kinds: [shout], types: [text]}"), "", "InvalidValue", "spec.communication.allow[0].kinds[0]"},
		{"rate", rule("{from: [lead], to: [writer], kinds: [tell], types: [text], rate: 30/d}"), "", "InvalidValue", "spec.communication.allow[0].rate"},
		{"rate of a denial", rule("{from: [lead], to: [writer], kinds: [tell], types: [text]}\n    deny:\n      - {from: [writer], rate: 30/m}"), "", "InvalidValue", "spec.communication.deny[0].rate"},
		{"ephemeral", rule("{from: [lead], to: [writer], kinds: [tell], types: [text], durability: ephemeral}"), "", "NotYetSupported", "spec.communication.allow[0].durability"},
		{"zero limit", [2]string{"  communication:\n", "  communication:\n    limits: {depth: 0}\n"}, "", "InvalidValue", "spec.communication.limits.depth"},
		{"failure class", [2]string{"  communication:\n", "  communication:\n    onFailure: {shouted: {action: return}}\n"}, "", "UnknownField", "spec.communication.onFailure.shouted"},
		{"audit failure", [2]string{"  communication:\n", "  communication:\n    onFailure: {unavailable: {action: escalate}}\n"}, "", "UnknownField", "spec.communication.onFailure.unavailable"},
		{"failure action", [2]string{"  communication:\n", "  communication:\n    onFailure: {denied: {action: shout}}\n"}, "", "InvalidValue", "spec.communication.onFailure.denied.action"},
		{"no failure action", [2]string{"  communication:\n", "  communication:\n    onFailure: {denied: {escalateAfter: 2}}\n"}, "", "Required", "spec.communication.onFailure.denied.action"},
		{"negative count", [2]string{"  communication:\n", "  communication:\n    onFailure: {denied: {action: return, escalateAfter: -1}}\n"}, "", "InvalidValue", "spec.communication.onFailure.denied.escalateAfter"},
		{"self", [2]string{"over: [workers]", "over: [lead]"}, "", "HierarchyCycle", "spec.hierarchy[0]"},
		{"cycle", [2]string{"over: [writer], powers: [review]", "over: [lead], powers: [review]"}, "", "HierarchyCycle", "spec.hierarchy[1]"},
		{"spawn", [2]string{"powers: [assign, cancel]", "powers: [spawn]"}, "", "NotYetSupported", "spec.hierarchy[0].powers[0]"},
		{"bad power", [2]string{"powers: [assign, cancel]", "powers: [fly]"}, "", "InvalidValue", "spec.hierarchy[0].powers[0]"},
		{"spawnable count", [2]string{"count: 2", "count: {initial: 1, max: 3}"}, "", "NotYetSupported", "spec.members[1].count"},
		{"topics", add("topics: [{name: a}]"), "", "NotYetSupported", "spec.topics"},
		{"type named text", [2]string{"- name: question", "- name: text"}, "", "ReservedName", "spec.messageTypes[0].name"},
		{"type schema", [2]string{"schema: {type: object", "schema: {type: 5"}, "", "InvalidValue", "spec.messageTypes[0].schema"},
		{"task named root", add("plan: [{name: root, assignee: writer, input: x}]"), "", "ReservedName", "spec.plan[0].name"},
		{"unknown assignee", add("plan: [{name: a, assignee: nobody, input: x}]"), "", "NotFound", "spec.plan[0].assignee"},
		{"unknown dependency", add("plan: [{name: a, assignee: writer, input: x, dependsOn: [b]}]"), "", "NotFound", "spec.plan[0].dependsOn[0]"},
		{"dependency cycle", add("plan: [{name: a, assignee: writer, input: x, dependsOn: [b]}, {name: b, assignee: writer, input: x, dependsOn: [a]}]"), "", "DependencyCycle", "spec.plan[0].dependsOn"},
		{"reviewer without power", add("plan: [{name: a, assignee: writer, input: x, review: {by: lead}}]"), "", "MissingPower", "spec.plan[0].review.by"},
		{"zero rounds", add("plan: [{name: a, assignee: writer, input: x, review: {by: checker, maxRounds: 0}}]"), "", "InvalidValue", "spec.plan[0].review.maxRounds"},
		{"on failure", add("plan: [{name: a, assignee: writer, input: x, onDependencyFailure: retry}]"), "", "InvalidValue", "spec.plan[0].onDependencyFailure"},
		{"template", add("plan: [{name: a, assignee: writer, input: \"{{foo}}\"}]"), "", "InvalidTemplate", "spec.plan[0].input"},
		{"template parameter", add("plan: [{name: a, assignee: writer, input: \"{{param.nope}}\"}]"), "", "InvalidTemplate", "spec.plan[0].input"},
		{"missing parameter", [2]string{"  parameters:\n", "  parameters:\n" + required}, run, "Required", "spec.parameters.site"},
		{"undeclared parameter", [2]string{"  teamRef: small\n", "  teamRef: small\n  parameters: {nope: x}\n"}, run, "NotFound", "spec.parameters.nope"},
		{"run template", [2]string{"{text: hi}", "{text: \"{{param.nope}}\"}"}, run, "InvalidTemplate", "spec.task.input.text"},
		{"schema without root", [2]string{"  entrypoint: lead\n", "  plan: [{name: a, assignee: writer, input: x}]\n"},
			strings.Replace(run, "{text: hi}", "{text: hi}, resultSchema: {type: object}", 1), "InvalidValue", "spec.task.resultSchema"},
		{"cluster", [2]string{"metadata: {name: lead}", "metadata: {name: lead, project: cluster}"}, "", "ReservedName", "metadata.project"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := smallTeam(t) + tt.add
			if !strings.Contains(text, tt.replace[0]) {
				t.Fatalf("nothing to replace: %q", tt.replace[0])
			}
			objs, problems := Decode("x.yaml", strings.NewReader(strings.Replace(text, tt.replace[0], tt.replace[1], 1)))
			problems = append(problems, Validate(objs, none)...)
			for _, p := range problems {
				if p.Code == tt.code && p.Field == tt.field && strings.HasPrefix(p.Pos, "x.yaml:") {
					return
				}
			}
			t.Errorf("want %s %s, got %+v", tt.code, tt.field, problems)
		})
	}
}

func TestPlanWithoutEntrypoint(t *testing.T) {
	text := strings.Replace(smallTeam(t), "  entrypoint: lead\n",
		"  plan: [{name: a, assignee: writer, input: \"{{run.input}} in a {{param.tone}} tone\", review: {by: checker}}]\n", 1)
	objs, problems := Decode("x", strings.NewReader(text))
	if problems = append(problems, Validate(objs, none)...); len(problems) != 0 {
		t.Fatal(problems)
	}
	p := objs[4].Spec.(*Team).Plan[0]
	if p.Review.MaxRounds != 3 || p.OnDependencyFailure != "fail" {
		t.Errorf("defaults: %+v %+v", p, p.Review)
	}
}

func TestFill(t *testing.T) {
	params := map[string]string{"a": "{{param.b}}", "b": "B"}
	input := "use {{param.b}}"
	for _, tt := range []struct {
		text     string
		runInput *string
		want     string
		ok       bool
	}{
		{"{{param.a}} {{ param.b }}", nil, "{{param.b}} B", true},
		{"use {{braces}} and {{run.input}}", nil, "use {{braces}} and {{run.input}}", true},
		{"{{param.c}}", nil, "", false},
		{"do: {{run.input}}", &input, "do: use {{param.b}}", true},
		{"use {{braces}}", &input, "", false},
		{"one { and }} are fine", &input, "one { and }} are fine", true},
	} {
		got, err := Fill(tt.text, params, tt.runInput)
		if got != tt.want || (err == nil) != tt.ok {
			t.Errorf("%q: %q, %v", tt.text, got, err)
		}
	}
}

func TestParseRate(t *testing.T) {
	for s, want := range map[string]time.Duration{"30/m": time.Minute, "1/s": time.Second, "1000/h": time.Hour} {
		n, per, err := ParseRate(s)
		if err != nil || per != want || !strings.HasPrefix(s, fmt.Sprint(n)+"/") {
			t.Errorf("%s: %d in %s, %v", s, n, per, err)
		}
	}
	for _, s := range []string{"", "0/m", "30", "30/d", "-1/m", "+1/m", "01/m", "100001/m", "30/", "30/m "} {
		if _, _, err := ParseRate(s); err == nil {
			t.Errorf("%q is accepted", s)
		}
	}
}

func TestUnsupervisedWarning(t *testing.T) {
	warn := func(policy string) (all []string) {
		b, err := os.ReadFile("testdata/small-team.yaml")
		if err != nil {
			t.Fatal(err)
		}
		text := strings.Replace(string(b), "    allow:\n", "    onFailure: {"+policy+"}\n    allow:\n      - {from: [workers], to: [lead], kinds: [tell], types: [text]}\n", 1)
		text = strings.Replace(text, "{supervisor: lead, over: [workers]", "{supervisor: lead, over: [writer]", 1)
		objs, problems := Decode("x", strings.NewReader(text))
		if len(problems) != 0 {
			t.Fatal(problems)
		}
		for _, p := range objs[len(objs)-1].Warnings() {
			all = append(all, p.Message)
		}
		return all
	}
	if got := warn("denied: {action: return}"); len(got) != 0 {
		t.Errorf("%q", got)
	}
	for _, policy := range []string{"denied: {action: escalate}", "denied: {action: return, escalateAfter: 3}"} {
		if got := warn(policy); len(got) != 1 || !strings.Contains(got[0], "checker") || strings.Contains(got[0], "writer") {
			t.Errorf("%q", got)
		}
	}
}
