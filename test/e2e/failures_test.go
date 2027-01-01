package e2e

import (
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/testmcp/server"
)

// reaction is a tool call that a model makes once in a conversation, when what
// it is shown holds both texts.
type reaction struct {
	who, seen, tool, args string
	first                 func() // called before it answers, if set
}

// react lets a server's model go by what it is shown, not by how often it was
// asked. The first reaction that fits and has not been used is next.
func (s *modelServer) react(all ...reaction) {
	s.reply = func(_ string, q model.Request) model.Message {
		used, text := map[string]bool{}, q.System
		for _, m := range q.Messages {
			text += "\n" + m.Text
			for _, r := range m.ToolResults {
				text += "\n" + r.Error + " " + r.Text
			}
			for _, c := range m.ToolCalls {
				used[c.ID] = true
			}
		}
		for i, r := range all {
			if id := fmt.Sprint("reaction-", i); !used[id] && strings.Contains(text, r.who) && strings.Contains(text, r.seen) {
				if r.first != nil {
					r.first()
				}
				return model.Message{ToolCalls: []model.ToolCall{{ID: id, Name: r.tool, Args: r.args}}}
			}
		}
		return model.Message{Text: "Waiting."}
	}
}

// featureTeam has a lead, a researcher and a coder that nobody watches.
func featureTeam(s *modelServer, more, team string) string {
	defs := "apiVersion: specter/v1alpha1\nkind: ModelEndpoint\nmetadata: {name: local}\n" + s.endpoint("openai-compatible", "  models: [{name: m, contextWindow: 100000}]\n") + more
	for _, name := range []string{"lead", "researcher", "coder"} {
		tools := ""
		if more != "" && name == "coder" {
			tools = ", tools: [{serverRef: outside, allow: [write]}]"
		}
		defs += "---\napiVersion: specter/v1alpha1\nkind: Role\nmetadata: {name: " + name + "}\nspec: {description: Works., prompt: {text: Work.}, model: {endpointRef: local, name: m}" + tools + "}\n"
	}
	return defs + `---
apiVersion: specter/v1alpha1
kind: Team
metadata: {name: feature}
spec:
  interactive: false
  entrypoint: lead
  members: [{name: lead, roleRef: lead}, {name: researcher, roleRef: researcher}, {name: coder, roleRef: coder}]
` + team
}

func texts(all []control.Transcript) (s string) {
	for _, v := range all {
		for _, m := range v.Turns {
			s += "\n" + m.Text
		}
	}
	return s
}

// A2: a message that no rule allows is refused, and the lead hears of the third.
func TestA2(t *testing.T) {
	t.Parallel()
	s := serveModel(t, "")
	hello := reaction{who: "You are r1/researcher-0", tool: "send", args: `{"to": "coder", "text": "Hello"}`}
	s.react(
		reaction{who: "You are r1/lead-0", tool: "task_create", args: `{"name": "look", "assignee": "researcher", "text": "Look around"}`},
		hello, hello, hello,
		reaction{who: "You are r1/researcher-0", tool: "task_complete", args: `{"text": "Looked."}`},
		reaction{who: "You are r1/lead-0", seen: "Looked.", tool: "task_complete", args: `{"text": "Done."}`})
	d := specterd(t, t.TempDir(), "")
	defer d.stop()
	d.applyRun(featureTeam(s, "", `  hierarchy: [{supervisor: lead, over: [researcher, coder], powers: [assign]}]
  communication:
    allow: [{from: [lead], to: [researcher, coder], kinds: [tell], types: [text]}, {from: [researcher], to: [lead], kinds: [tell], types: [text]}]
    onFailure: {denied: {action: return, escalateAfter: 3}}
`), "feature")
	d.ended()
	st := fetch[run](d, r1).Status
	if st.Phase != "Succeeded" {
		t.Errorf("run %s: %s", st.Phase, st.Reason)
	}
	denied := 0
	for _, r := range d.toolResults("researcher-0") {
		if r.Error == "Denied" {
			denied++
		}
	}
	entries := d.entries()
	count := func(action string) (n int) {
		for _, e := range entries {
			if e.Action == action {
				n++
			}
		}
		return n
	}
	if n := count("message.denied"); denied != 3 || n != 3 || count("failure.escalated") != 1 {
		t.Errorf("%d results, %d entries, %d escalations", denied, n, count("failure.escalated"))
	}
	if all := d.transcripts("coder-0"); len(all) != 0 {
		t.Errorf("the coder was given something: %+v", all)
	}
	if n := strings.Count(texts(d.transcripts("lead-0")), "r1/researcher-0 had 3 messages refused within an hour"); n != 1 {
		t.Errorf("the lead was told %d times", n)
	}
	if e := st.Escalations; len(e) != 1 || e[0].Told != "r1/lead-0" || e[0].Class != "denied" || e[0].Failures != 3 {
		t.Errorf("%+v", e)
	}
	if got := fetch[policy.Decision](d, r1+"/can-send?from=researcher-0&to=coder-0&kind=tell&type=text"); got.Allowed {
		t.Errorf("can-send says %+v", got)
	}
}

// A5: the host is killed while a message is unread and a write has begun.
func TestA5(t *testing.T) {
	t.Parallel()
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	outside := &server.Server{Before: func(tool string, _ server.Args) {
		once.Do(func() { close(started) })
		<-release
	}}
	h := httptest.NewServer(outside.Handler())
	defer h.Close()
	free := sync.OnceFunc(func() { close(release) })
	defer free() // before the server closes, which waits for its calls

	s := serveModel(t, "")
	s.react(
		reaction{who: "You are r1/lead-0", tool: "task_create", args: `{"name": "build", "assignee": "coder", "text": "Build it"}`},
		reaction{who: "You are r1/lead-0", tool: "send", args: `{"to": "coder", "text": "Use blue"}`, first: func() { <-started }},
		reaction{who: "You are r1/coder-0", tool: "outside__write", args: `{"text": "x"}`},
		reaction{who: "You are r1/coder-0", seen: "Use blue", tool: "task_complete", args: `{"text": "Built."}`},
		reaction{who: "You are r1/lead-0", seen: "Built.", tool: "task_complete", args: `{"text": "Done."}`})
	data := t.TempDir()
	d := specterd(t, data, "")
	d.applyRun(featureTeam(s, `---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: outside}
spec: {remote: {url: "`+h.URL+`"}, tools: [{name: write, effect: write}]}
`, `  hierarchy: [{supervisor: lead, over: [coder], powers: [assign]}]
  communication: {allow: [{from: [lead], to: [coder], kinds: [tell], types: [text]}]}
`), "feature")
	d.wait("sent", func() bool { return len(d.toolResults("lead-0")) == 2 })
	if text := texts(d.transcripts("coder-0")); strings.Contains(text, "Use blue") {
		t.Fatalf("the message has been read: %s", text)
	}
	d.cmd.Process.Kill()
	d.cmd.Wait()
	free()

	d = d.again(data)
	defer d.stop()
	d.ended()
	st := fetch[run](d, r1).Status
	coder := st.Agents[slices.IndexFunc(st.Agents, func(a control.AgentStatus) bool { return a.Address == "r1/coder-0" })]
	if st.Phase != "Succeeded" || coder.Epoch != 2 {
		t.Errorf("run %s, epoch %d", st.Phase, coder.Epoch)
	}
	if n := strings.Count(texts(d.transcripts("coder-0")), "Use blue"); n != 1 {
		t.Errorf("the message was read %d times", n)
	}
	if r := d.toolResults("coder-0"); len(r) == 0 || r[0].Error != "ToolOutcomeUnknown" {
		t.Errorf("%+v", r)
	}
	if n := outside.Writes.Load(); n != 1 {
		t.Errorf("%d writes", n)
	}
}

// Nobody may let the agent go on, so nothing waits for that.
func TestTroubledRunEnds(t *testing.T) {
	t.Parallel()
	s := serveModel(t, "")
	s.react(reaction{who: "You are r1/lead-0", tool: "send", args: `{"to": "coder", "text": "Hello"}`})
	d := specterd(t, t.TempDir(), "")
	defer d.stop()
	d.applyRun(featureTeam(s, "", `  communication:
    allow: [{from: [lead], to: [researcher], kinds: [tell], types: [text]}]
    onFailure: {denied: {action: pause}}
`), "feature")
	d.wait("over", func() bool { r := fetch[run](d, r1); return over(&r.Status) })
	st := fetch[run](d, r1).Status
	i := slices.IndexFunc(st.Tasks, func(k control.Task) bool { return k.Name == "root" })
	if st.Phase != "Failed" || st.Tasks[i].Reason != "FailurePolicy" || !strings.Contains(st.Tasks[i].Note, "a message refused") {
		t.Errorf("run %s (%s), root %+v", st.Phase, st.Reason, st.Tasks[i])
	}
	if !slices.ContainsFunc(d.entries(), func(e audit.Entry) bool { return e.Action == "failure.escalated" && e.Reason.Code == "Denied" }) {
		t.Error("there is no entry about it")
	}
}
