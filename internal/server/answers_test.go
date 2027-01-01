package server

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"specter/internal/control"
	"specter/internal/model"
	"specter/internal/spec"
)

var update = flag.Bool("update", false, "write the files that tests compare with")

const answersTeam = `
apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: scripted}
spec: {provider: anthropic, models: [{name: test-model, contextWindow: 200000}], auth: {secretRef: {name: keys, key: model}}}
---
apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: keys}
spec: {keys: [model, user], derived: {both: "{{user}}-{{model}}"}, usableBy: [{kind: ModelEndpoint, name: scripted}]}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: worker, labels: {size: small}}
spec: {description: Writes., prompt: {text: Write.}, model: {endpointRef: scripted, name: test-model}}
---
apiVersion: specter/v1alpha1
kind: Workspace
metadata: {name: notes}
spec: {collections: [{name: findings, schema: {type: object, properties: {claim: {type: string}}}}]}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: remote}
spec: {remote: {url: "http://127.0.0.1:1"}, tools: [{name: look, effect: read}]}
---
apiVersion: specter/v1alpha1
kind: Team
metadata: {name: crew}
spec:
  entrypoint: lead
  members: [{name: lead, roleRef: worker}, {name: writer, roleRef: worker, count: 2}]
  hierarchy: [{supervisor: lead, over: [writer], powers: [assign, cancel]}]
  communication: {allow: [{from: [lead], to: [writer], kinds: [tell, ask], types: [text], rate: 30/m}]}
  workspaces: [{workspaceRef: notes, access: [{members: [lead], files: write, collections: write, artifacts: write, workLog: claim}]}]
  plan: [{name: a, assignee: lead, input: First}, {name: b, assignee: writer, input: Second, dependsOn: [a]}]
---
apiVersion: specter/v1alpha1
kind: TeamRun
metadata: {name: r1}
spec: {teamRef: crew, task: {input: {text: Go}}, budget: {tokens: 9000, activeTime: 1h}}
`

// full starts a team that has done a little of everything, with text of its
// definitions replaced.
func full(t *testing.T, replace ...string) *rig {
	t.Helper()
	r, ctx := start(t), t.Context()
	objs, problems := spec.Decode("x", strings.NewReader(strings.NewReplacer(replace...).Replace(answersTeam)))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ok(r.control.Open(ctx)) // for secrets
	defs, _ := json.Marshal(map[string]any{"objects": objs[:len(objs)-1]})
	run, _ := json.Marshal(map[string]any{"objects": objs[len(objs)-1:]})
	t.Cleanup(func() {
		if t.Failed() {
			t.Log(r.log.String())
		}
	})
	r.want(r.do("POST", "/v1/apply", "1", string(defs)), 200)
	r.want(r.do("PUT", "/v1/projects/default/secrets/keys/values/model", "3", "a-long-secret-value"), 200)
	r.want(r.do("POST", "/v1/apply", "4", string(run)), 200)
	later := func(d time.Duration) {
		t.Helper()
		runs, err := r.control.ActiveRuns(ctx)
		ok(err)
		for _, run := range runs {
			ok(r.control.Reconcile(ctx, run, time.Now().Add(d)))
		}
	}
	later(0)
	wanted, err := r.control.Wanted(ctx)
	ok(err)
	var ref control.AgentRef
	for _, w := range wanted {
		if w.Address == "r1/lead-0" {
			a, err := r.control.StartAgent(ctx, w.AgentUID)
			ok(err)
			ref = control.AgentRef{UID: a.AgentUID, Epoch: a.Epoch}
		}
	}
	if ref.UID == "" {
		t.Fatalf("the lead is not wanted: %+v", wanted)
	}
	w, err := r.control.Work(ctx, ref)
	ok(err)
	conv := ""
	for _, v := range w.Conversations {
		if v.Task != nil && v.Task.Name == "a" {
			conv = v.UID
		}
	}
	done := func(text string) model.Message {
		return model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "c1", Text: text}}}
	}
	res, err := r.control.Reserve(ctx, ref, conv, spec.Budget{Tokens: 100, Turns: 1})
	ok(err)
	_, err = r.control.CommitReply(ctx, ref, res.ID, []model.Message{{Role: "user", Text: "First"}}, nil,
		model.Message{Role: "assistant", Text: "On it.", ToolCalls: []model.ToolCall{{ID: "c1", Name: "files_list", Args: "{}", WireID: "wire-id"}},
			Raw: json.RawMessage(`{"signature": "provider-private"}`), Reasoning: "private-reasoning"}, nil, 1500*time.Millisecond)
	ok(err)
	ok(r.control.AppendRecord(ctx, ref, conv, "notes", "findings", json.RawMessage(`{"claim": "It is slow."}`), func(control.StoredRecord) model.Message { return done("r1") }))
	ok(r.control.PutArtifact(ctx, ref, conv, "notes", "a.txt", "text/plain", strings.NewReader("An artifact."), func(control.Artifact) model.Message { return done("a1") }))
	ok(r.control.ClaimWork(ctx, ref, conv, "notes", []string{"page one"}, func([]control.WorkItem) model.Message { return done("claimed") }))
	_, err = r.control.SendMessage(ctx, ref, conv, control.Outgoing{ID: control.MessageID(conv, "m"), To: "writer-0", Kind: "ask", Type: "text", Text: "Which color?", Deadline: time.Minute}, nil)
	ok(err)
	later(2 * time.Minute)
	r.want(r.do("POST", notes+"/files?message=First", "2", tarOf(reg("a.md", "one"))), 200)
	r.ref, r.conv = ref, conv
	return r
}

var placeholders = []struct {
	form *regexp.Regexp
	name string
}{
	{regexp.MustCompile(`[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}`), "UID"},
	{regexp.MustCompile(`\d{4}-\d\d-\d\dT[0-9:.]+(Z|[+-]\d\d:\d\d)`), "TIME"},
	{regexp.MustCompile(`req-[0-9a-f]{12}`), "REQUEST"},
	{regexp.MustCompile(`\b[0-9a-f]{64}\b|\b[0-9a-f]{40}\b|\b[0-9a-f]{12}\b`), "HASH"},
	{regexp.MustCompile(`"files": \d{3,}`), `"files": BYTES`},
}

// Clients read these answers, so they change only on purpose.
func TestAnswersStay(t *testing.T) {
	r := full(t)
	run := "/v1/projects/default/teamruns/r1"
	var out bytes.Buffer
	for i, line := range []string{
		"GET /v1/projects/default/roles", "GET /v1/projects/default/secrets/keys", "GET /v1/projects/default/toolservers/remote",
		"GET " + run, "GET " + run + "/agents/lead-0/transcript", "GET " + run + "/agents/lead-0/contacts",
		"GET " + run + "/can-send?from=lead-0&to=writer-0&kind=ask", "GET " + run + "/can-send?from=writer-0&to=lead-0&kind=ask",
		"GET /v1/projects/default/deadletters", "GET " + run + "/deadletters/m1", "POST " + run + "/deadletters/m1/resend {}",
		"GET " + notes + "/files", "GET " + notes + "/file?path=a.md", "GET " + notes + "/history", "GET " + notes + "/diff",
		"GET " + notes + "/records?collection=findings&run=r1", "GET " + notes + "/artifacts?run=r1", "GET " + notes + "/artifacts/a1", "GET " + notes + "/work?run=r1", "GET " + notes + "/usage",
		"GET /v1/projects/default/secrets/keys/check", "GET /v1/projects/default/toolservers/remote/tools",
		"GET /v1/projects/default/audit?action=run.created", "GET /v1/projects/default/roles/nobody",
		`POST /v1/apply {"objects": [{"apiVersion": "specter/v1alpha1", "kind": "RuleSet", "metadata": {"name": "x"}, "spec": {"text": "Be kind."}}]}`,
		`POST /v1/apply {"objects": [{"apiVersion": "specter/v1alpha1", "kind": "RuleSet", "metadata": {"name": "x"}, "spec": {"txt": "Be kind."}}]}`,
	} {
		part := strings.SplitN(line, " ", 3)
		got := r.do(part[0], part[1], fmt.Sprint("a", i), strings.Join(part[2:], ""))
		fmt.Fprintf(&out, "%s\n%d ", line, got.code)
		if json.Indent(&out, []byte(got.body), "", "  ") != nil {
			fmt.Fprintf(&out, "%q", got.body)
		}
		out.WriteString("\n\n")
	}
	text := out.String()
	for _, p := range placeholders {
		text = p.form.ReplaceAllString(text, p.name)
	}
	const file = "testdata/answers.txt"
	if *update {
		if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	got, old := strings.Split(text, "\n"), strings.Split(string(want), "\n")
	for i := range got {
		if i >= len(old) || got[i] != old[i] {
			t.Fatalf("%s:%d: the answers differ from here: %s", file, i+1, got[i])
		}
	}
	if len(got) != len(old) {
		t.Errorf("%s has %d lines, the answers %d", file, len(old), len(got))
	}
}

func TestKeyNames(t *testing.T) {
	r := start(t)
	for i, body := range []string{applyBody(t), applyBody(t, `"prompt"`, `"promt"`)} {
		got := r.do("POST", "/v1/apply", fmt.Sprint(i), body)
		if !strings.Contains(got.body, `"project":"default"`) || strings.Contains(got.body, `"Project"`) {
			t.Errorf("%d %s", got.code, got.body)
		}
	}
}

// The provider's own form of a reply is stored, and is not for clients.
func TestTranscriptHidesRaw(t *testing.T) {
	r := full(t)
	got := r.do("GET", "/v1/projects/default/teamruns/r1/agents/lead-0/transcript", "", "")
	r.want(got, 200, "On it.", "files_list", `"claimed"`)
	for _, s := range []string{`"raw"`, "provider-private", `"reasoning"`, "private-reasoning", "wire"} {
		if strings.Contains(got.body, s) {
			t.Errorf("it has %s", s)
		}
	}
}
