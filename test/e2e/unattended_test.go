package e2e

import (
	"os"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
)

// A22: nobody is there. Every run ends by itself and says why.
func TestUnattended(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir()) // no container runtime is found
	b, err := os.ReadFile("../../internal/spec/testdata/small-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	roles := string(b)[:strings.Index(string(b), "kind: Team\n")]
	roles = roles[:strings.LastIndex(roles, "apiVersion")]
	const (
		crew   = "  members: [{name: lead, roleRef: lead}, {name: writer, roleRef: writer}, {name: checker, roleRef: checker}]\n"
		powers = "  hierarchy: [{supervisor: lead, over: [writer], powers: [assign, cancel]}, {supervisor: checker, over: [writer], powers: [review]}]\n"
		talks  = "  communication: {allow: [{from: [lead], to: [writer], kinds: [tell], types: [text]}]}\n"
		single = "  entrypoint: lead\n" + crew
		hello  = "[{name: task_complete, args: {text: Hello.}}]"
		assign = "[{name: task_create, args: {name: part, assignee: writer, text: Write}}]"
	)
	const more = `---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: thrifty}
spec:
  description: Works briefly.
  prompt: {text: Be brief.}
  model: {endpointRef: scripted, name: test-model}
  budget: {turns: 1}
---
apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: unset}
spec: {keys: [apiKey]}
---
apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: locked}
spec: {provider: anthropic, auth: {secretRef: {name: unset, key: apiKey}}, models: [{name: test-model, contextWindow: 200000}]}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: keyless}
spec: {description: Has no key., prompt: {text: Work.}, model: {endpointRef: locked, name: test-model}}
---
apiVersion: specter/v1alpha1
kind: SandboxProfile
metadata: {name: box}
spec: {image: "example.com/tools:latest", resources: {cpu: 1, memory: 256Mi, disk: 64Mi, pids: 100}}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: inside}
spec: {local: {profileRef: box}}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: equipped}
spec: {description: Has tools., prompt: {text: Work.}, model: {endpointRef: scripted, name: test-model}, tools: [{serverRef: inside, allow: ["*"]}]}
`
	reviewed := func(rounds string) string {
		return crew + powers + "  plan:\n    - {name: part, assignee: writer, input: Write, review: {by: checker, maxRounds: " + rounds + "}}\n"
	}
	runs := []struct {
		name, team, extra string // extra belongs to the run's spec
		replies           string // $ is the run's name
		phase, task       string
		reason            string // of the task
	}{
		{"blocks", single, "", "{match: You are $/, toolCalls: [{name: task_block, args: {reason: No pen}}]}", "Failed", "root", "AgentBlocked"},
		{"refused", single, "", "{match: You are $/, error: refused}", "Failed", "root", "ModelRefused"},
		{"rejected", single, "", "{match: You are $/, error: permanent}", "Failed", "root", "ModelError"},
		{"task-budget", strings.Replace(single, "roleRef: lead", "roleRef: thrifty", 1), "", "", "Failed", "root", "BudgetExceeded"},
		{"run-budget", single, ", budget: {turns: 1}", "", "Failed", "root", "BudgetExceeded"},
		{"team-budget", single + "  runBudget: {turns: 1}\n", "", "", "Failed", "root", "BudgetExceeded"},
		{"no-secret", strings.Replace(single, "roleRef: lead", "roleRef: keyless", 1), "", "", "Failed", "root", "SecretNotSet"},
		{"no-server", strings.Replace(single, "roleRef: lead", "roleRef: equipped", 1), "", "", "Failed", "root", "ToolUnavailable"},
		{"bad-results", reviewed("2"), "", "{match: You are $/writer, toolCalls: " + hello + "}\n  - {match: You are $/writer, toolCalls: " + hello + "}\n  - {match: You are $/checker, toolCalls: [{name: task_review, args: {decision: reject, reasons: Too short.}}]}", "Failed", "part", "ReviewRejected"},
		{"no-decision", reviewed("2"), "", "{match: You are $/writer, toolCalls: " + hello + "}", "Failed", "part", "ReviewStalled"},
		{"helped", single + powers + talks, "", "{match: You are $/lead, toolCalls: " + assign + "}\n" +
			"  - {match: You are $/lead, text: I wait.}\n" +
			"  - {match: [You are $/lead, Which color], toolCalls: [{name: send, args: {to: writer, text: In blue}}]}\n" +
			"  - {match: You are $/lead, text: I wait again.}\n" +
			"  - {match: [You are $/lead, Hello.], toolCalls: " + hello + "}\n" +
			"  - {match: You are $/writer, toolCalls: [{name: task_block, args: {reason: Which color}}]}\n" +
			"  - {match: [You are $/writer, In blue], toolCalls: " + hello + "}", "Succeeded", "part", ""},
	}
	script, defs := "replies:\n", roles+strings.TrimPrefix(more, "---\n")
	for _, r := range runs {
		if r.replies != "" {
			script += "  - " + strings.ReplaceAll(r.replies, "$", r.name) + "\n"
		}
		defs += "---\napiVersion: specter/v1alpha1\nkind: Team\nmetadata: {name: " + r.name + "}\nspec:\n" + r.team +
			"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: " + r.name + "}\nspec: {teamRef: " + r.name + ", task: {deadline: 1d, input: {text: Go}}" + r.extra + "}\n"
	}
	script += strings.Repeat("  - {text: Hm.}\n", 30)
	data := t.TempDir()
	d := specterd(t, data, write(t, data, script))
	defer d.stop()
	d.apply(defs)

	began := time.Now()
	for _, r := range runs {
		path := "/v1/projects/default/teamruns/" + r.name
		var s control.RunStatus
		for s = fetch[run](d, path).Status; s.Phase == "Pending" || s.Phase == "Running"; s = fetch[run](d, path).Status {
			if time.Since(began) > 60*time.Second {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		reason, note := "no such task", ""
		for _, k := range s.Tasks {
			if k.Name == r.task {
				reason, note = k.Reason, k.Note
			}
		}
		if r.name == "rejected" && !strings.Contains(note, "the script says: permanent") {
			t.Errorf("%s: the note is %q", r.name, note)
		}
		if s.Phase != r.phase || reason != r.reason {
			t.Errorf("%s: run %s (%s), task %s: %s\n%s", r.name, s.Phase, s.Reason, r.task, reason, d.request("GET", path, ""))
		}
		for _, a := range s.Agents {
			if a.State == "Active" || a.State == "Pending" || a.State == "Paused" {
				t.Errorf("%s: %s is still %s", r.name, a.Address, a.State)
			}
		}
	}
	t.Logf("all ended after %s", time.Since(began))
}
