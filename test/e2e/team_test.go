package e2e

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

const r1 = "/v1/projects/default/teamruns/r1"

// applyRun applies definitions and starts a run of a team, named r1.
func (d *daemon) applyRun(definitions, team string) {
	d.Helper()
	d.apply(definitions + "\n---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: " + team + ", task: {input: {text: A marine clock}}}\n")
}

func (d *daemon) apply(definitions string) {
	d.Helper()
	objs, problems := spec.Decode("x", strings.NewReader(definitions))
	if len(problems) != 0 {
		d.Fatal(problems)
	}
	body, _ := json.Marshal(map[string]any{"objects": objs})
	d.request("POST", "/v1/apply", string(body))
}

func fetch[T any](d *daemon, path string) (v T) {
	d.Helper()
	if err := json.Unmarshal([]byte(d.request("GET", path, "")), &v); err != nil {
		d.Fatal(err)
	}
	return v
}

type list[T any] struct{ Items []T }

type run struct{ Status control.RunStatus }

func (d *daemon) wait(what string, ok func() bool) {
	d.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if ok() {
			return
		}
	}
	d.Fatalf("never %s: %s", what, d.request("GET", r1, ""))
}

func (d *daemon) entries() []audit.Entry {
	d.Helper()
	return fetch[list[audit.Entry]](d, "/v1/projects/default/audit").Items
}

func (d *daemon) transcripts(agent string) []control.Transcript {
	d.Helper()
	return fetch[list[control.Transcript]](d, r1+"/agents/"+agent+"/transcript").Items
}

func write(t *testing.T, dir, text string) string {
	t.Helper()
	path := filepath.Join(dir, "script.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// smallTeam is the small team's file with another team.
func smallTeam(t *testing.T, teamSpec string) string {
	t.Helper()
	b, err := os.ReadFile("../../internal/spec/testdata/small-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if teamSpec == "" {
		return string(b)
	}
	return string(b[:strings.Index(string(b), "kind: Team\n")]) + "kind: Team\nmetadata: {name: small}\nspec:\n" + teamSpec
}

// The order and refusal of A12.
func TestVisitOrder(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	d := specterd(t, data, write(t, data, `replies:
  - {match: [You are r1/writer-1, Visit], toolCalls: [{name: send, args: {to: writer-2, text: Hello}}]}
  - {match: Visit, delay: 700ms, toolCalls: [{name: task_complete, args: {text: Seen.}}]}
  - {match: [You are r1/writer-1, Visit], delay: 700ms, toolCalls: [{name: task_complete, args: {text: Seen.}}]}
  - {match: [You are r1/checker-0, Seen.], toolCalls: [{name: task_complete, args: {text: Checked.}}]}
`))
	defer d.stop()
	d.applyRun(smallTeam(t, `  members:
    - {name: lead, roleRef: lead}
    - {name: writer, roleRef: writer, count: 3}
    - {name: checker, roleRef: checker}
  communication: {allow: [{from: [writer], to: [lead], kinds: [tell], types: [text]}]}
  plan:
    - {name: one, assignee: writer, input: Visit one}
    - {name: two, assignee: writer, input: Visit two}
    - {name: three, assignee: writer, input: Visit three}
    - {name: check, assignee: checker, input: Check, dependsOn: [one, two, three]}
`), "small")
	d.until(r1, `"phase":"Succeeded","budget"`)
	var order []string
	denied := 0
	for _, e := range d.entries() {
		switch e.Action {
		case "agent.started":
			order = append(order, "start "+strings.TrimRight(strings.TrimPrefix(e.Target.Name, "r1/"), "0123456789"))
		case "task.finished":
			name := "visit"
			if e.Target.Name == "check" {
				name = "check"
			}
			order = append(order, "end "+name)
		case "message.denied":
			denied++
		}
	}
	want := "start writer-, start writer-, start writer-, end visit, end visit, end visit, start checker-, end check"
	if got := strings.Join(order, ", "); got != want {
		t.Errorf("order: %s", got)
	}
	if denied != 1 {
		t.Errorf("%d messages denied", denied)
	}
	for _, v := range d.transcripts("writer-2") {
		if v.Kind == "general" {
			t.Errorf("the denied message arrived: %+v", v)
		}
	}
}

// A21: what an agent sees, what an operator sees and what can-send says agree.
func TestContactsAcceptance(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	d := specterd(t, data, write(t, data, `replies:
  - {toolCalls: [{name: contacts}, {name: contacts, args: {query: checker}}, {name: contacts, args: {query: zebra}}]}
  - {delay: 2s, toolCalls: [{name: contacts}]}
  - {delay: 1s, toolCalls: [{name: task_complete, args: {text: Done.}}]}
`))
	defer d.stop()
	d.applyRun(smallTeam(t, ""), "small")
	var results []string
	d.wait("four listings", func() bool {
		results = nil
		for _, m := range d.transcripts("lead-0")[0].Turns {
			for _, r := range m.ToolResults {
				results = append(results, r.Text)
			}
		}
		if len(results) == 3 && !strings.Contains(d.request("GET", r1, ""), "PausedByOperator") {
			d.request("POST", r1+"/agents/writer-1/pause", "")
		}
		return len(results) == 4
	})
	if results[1] != `{"contacts":[]}` || results[1] != results[2] {
		t.Errorf("searches gave %s and %s", results[1], results[2])
	}
	parse := func(s string) (l control.ContactList) {
		if err := json.Unmarshal([]byte(s), &l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	first, second := parse(results[0]), parse(results[3])
	if len(first.Contacts) != 1 || first.Contacts[0].Address != "writer" || len(first.Contacts[0].Agents) != 2 || first.Contacts[0].Agents[1].State != "idle" {
		t.Errorf("first listing: %s", results[0])
	}
	if s := second.Contacts[0].Agents[1]; s.Address != "writer-1" || s.State != "paused" {
		t.Errorf("second listing: %s", results[3])
	}
	addresses := []string{"lead", "writer", "checker", "workers", "lead-0", "writer-0", "writer-1", "checker-0"}
	for _, from := range []string{"lead-0", "writer-0", "writer-1", "checker-0"} {
		listed := map[string]bool{}
		for _, c := range fetch[control.ContactList](d, r1+"/agents/"+from+"/contacts").Contacts {
			for _, a := range c.Allowed {
				for _, typ := range a.Types {
					listed[c.Address+a.Kind+typ] = true
					for _, one := range c.Agents {
						listed[one.Address+a.Kind+typ] = true
					}
				}
			}
		}
		for _, to := range addresses {
			for _, kind := range []string{"tell", "ask"} {
				for _, typ := range []string{"text", "question"} {
					q := url.Values{"from": {from}, "to": {to}, "kind": {kind}, "type": {typ}}
					if got := fetch[policy.Decision](d, r1+"/can-send?"+q.Encode()); got.Allowed != listed[to+kind+typ] {
						t.Errorf("%s to %s, %s %s: can-send says %+v, contacts say %v", from, to, kind, typ, got, listed[to+kind+typ])
					}
				}
			}
		}
	}
}

// A crash at any moment loses nothing, and nothing happens twice.
func TestKillAnywhere(t *testing.T) {
	t.Parallel()
	team, err := os.ReadFile("../../examples/small-team/team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, 0))
	slots := make(chan struct{}, 4) // each has a PostgreSQL of its own
	for i := range 10 {
		moment := time.Duration(random.Int64N(int64(2800 * time.Millisecond)))
		t.Run(fmt.Sprintf("%d at %s", i, moment.Round(time.Millisecond)), func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			data := t.TempDir()
			const script = "../../examples/small-team/script.yaml"
			d := specterd(t, data, script)
			d.applyRun(string(team), "notes")
			time.Sleep(moment)
			d.cmd.Process.Kill()
			d.cmd.Wait()
			d = specterd(t, data, script)
			defer d.stop()
			d.wait("ended", func() bool {
				s := fetch[run](d, r1).Status
				for _, a := range s.Agents {
					if a.State == "Paused" || a.State == "Failed" {
						t.Fatalf("%s is %s: %s", a.Address, a.State, a.Reason)
					}
				}
				return s.Phase != "Running"
			})
			d.checkExample()
		})
	}
}

func (d *daemon) checkExample() {
	d.Helper()
	s := fetch[run](d, r1).Status
	if s.Phase != "Succeeded" || s.Result == nil || !strings.HasPrefix(s.Result.Text, "Built in 1735 for keeping time at sea.") || len(s.Tasks) != 4 {
		d.Fatalf("status %+v", s)
	}
	counts := map[string]int{}
	var last int64
	for _, e := range d.entries() {
		if e.Sequence <= last { // a kill may leave a gap, where a transaction was not committed
			d.Errorf("entry %d follows %d", e.Sequence, last)
		}
		last = e.Sequence
		counts[e.Action]++
		if key := e.Action + " " + e.Target.Name; strings.HasPrefix(e.Action, "task.") {
			if counts[key]++; counts[key] > 1 {
				d.Errorf("%s happened %d times", key, counts[key])
			}
		}
	}
	for action, want := range map[string]int{"run.created": 1, "run.finished": 1, "task.created": 4, "task.finished": 4, "review.requested": 2, "review.decided": 2, "message.denied": 0, "tool.denied": 0} {
		if counts[action] != want {
			d.Errorf("%d %s entries, not %d", counts[action], action, want)
		}
	}
	var texts []string // everything that agents were told
	for _, a := range s.Agents {
		for _, v := range d.transcripts(strings.TrimPrefix(a.Address, "r1/")) {
			answered := map[string]int{}
			for _, m := range v.Turns {
				if m.Role != "assistant" {
					texts = append(texts, m.Text)
				}
				for _, c := range m.ToolCalls {
					answered[c.ID]++
				}
				for _, r := range m.ToolResults {
					texts = append(texts, r.Text)
					answered[r.CallID] += 10
				}
			}
			for id, n := range answered {
				if n != 11 {
					d.Errorf("%s %s: call %s has code %d, not one call and one result", a.Address, v.Kind, id, n)
				}
			}
		}
	}
	all := strings.Join(texts, "\n")
	for _, once := range []string{"How exact is it?", "Answer to m", "Your result was rejected"} {
		if n := strings.Count(all, once); n != 1 {
			d.Errorf("%q was read %d times", once, n)
		}
	}
	numbers := regexp.MustCompile(`(?:Message|Answer to) m\d+`).FindAllString(all, -1)
	slices.Sort(numbers)
	if len(slices.Compact(slices.Clone(numbers))) != len(numbers) {
		d.Errorf("messages read: %v", numbers)
	}
}
