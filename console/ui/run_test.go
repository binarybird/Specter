package ui

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"specter/api"
)

const (
	runPath   = "/v1/projects/default/teamruns/add-limiter"
	coderPath = runPath + "/agents/coder-0/transcript/watch"
)

func limiter(edit func(*api.Run)) api.RunEvent {
	r := &api.Run{Kind: "TeamRun", Metadata: api.Metadata{Name: "add-limiter", Project: "default", CreatedAt: time.Now().Add(-4 * time.Minute)},
		Spec: json.RawMessage(`{"teamRef":"small","task":{"input":{"text":"Add a limiter"}}}`)}
	r.Status.RunState = api.RunState{Project: "default", Name: "add-limiter", Phase: "Running", Used: api.Budget{Tokens: 412_000}, Budget: api.Budget{Tokens: 1_000_000}}
	r.Status.Tasks = []api.Task{
		{UID: "t1", Name: "root", Member: "lead", Agent: "add-limiter/lead-0", Phase: "Running", Input: api.Input{Text: "Add a limiter"}},
		{UID: "t2", Name: "build", Member: "coder", Agent: "add-limiter/coder-0", Parent: "root", Phase: "Blocked", Reason: "AgentBlocked", Note: "No \x1b[31mtest database", Input: api.Input{Text: "Write it.\nThen test it."}},
	}
	r.Status.Agents = []api.AgentStatus{{UID: "a1", Address: "add-limiter/lead-0", State: "Active", Waiting: true}, {UID: "a2", Address: "add-limiter/coder-0", State: "Idle"}}
	r.Status.Escalations = []api.Escalation{{Agent: "add-limiter/coder-0", Told: "add-limiter/lead-0", Class: "agent", Code: "Crashed", Failures: 3, At: time.Now()}}
	if edit != nil {
		edit(r)
	}
	return api.RunEvent{Type: api.EventChanged, Run: r}
}

func said(n int64, text string) api.TurnEvent {
	return api.TurnEvent{Type: api.EventChanged, Conversation: "c1", Kind: "task", Task: "build", Number: n, Turn: &api.Turn{Role: "assistant", Text: text}}
}

func oneRun(t *testing.T) *world {
	w := threeRuns(t)
	w.first[runPath+"/watch"] = []any{limiter(nil)}
	w.first[coderPath] = []any{said(1, "First.")}
	return w
}

func TestRun(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 130, 30)
	x.shows("add-limiter")
	x.press("enter")
	x.shows("TASKS", "AGENTS", "ESCALATIONS", "  build", "Blocked", "No [31mtest database", "waits for subtasks", "Crashed", "412k of 1.0M tokens")
	if selected(x) != "root" {
		t.Errorf("%q is selected", selected(x))
	}
	x.press("j")
	x.shows("Then test it.") // the details
	x.press("enter")
	x.shows("Write it.", "Then test it.")
	// The task is shown as it is now, not as it was.
	w.tell(runPath+"/watch", limiter(func(r *api.Run) {
		r.Status.Phase = "Succeeded"
		r.Status.Tasks[1].Phase, r.Status.Tasks[1].Note = "Succeeded", ""
		r.Status.Tasks[1].Result = &api.Result{Text: "It is built."}
		r.Status.Result = &api.Result{Text: "The limiter works.\nAll tests pass."}
	}))
	x.shows("It is built.")
	x.press("esc")
	x.shows("RESULT", "The limiter works.")
	x.press("G", "enter")
	x.shows("All tests pass.")
	x.press("esc", "esc")
	x.shows("fix-login")
	x.until("lets go of the run", func() bool { return w.watches(runPath+"/watch") == 0 })
	if w.watches("/v1/watch") != 1 {
		t.Errorf("%d watches", w.watches("/v1/watch"))
	}
	x.press("enter")
	x.shows("TASKS")
	w.tell(runPath+"/watch", api.RunEvent{Type: api.EventDeleted})
	x.shows("This run was deleted")
}

func TestRunThatIsRefused(t *testing.T) {
	w := threeRuns(t)
	x := w.console("", 100, 20)
	x.shows("add-limiter")
	x.press("enter")
	x.shows("NotFound")
}

func TestTranscript(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 100, 30)
	x.shows("add-limiter")
	x.press("enter")
	x.shows("coder-0")
	x.press("j", "j", "j", "enter")
	x.shows("First.", "task build")
	w.tell(coderPath, api.TurnEvent{Type: api.EventChanged, Conversation: "c1", Task: "build", Kind: "task", Number: 2, Turn: &api.Turn{Role: "assistant", Text: "I look.",
		ToolCalls: []api.ToolCall{{ID: "1", Name: "workspace_read", Args: `{"path":"/api/limit.go"}`}}}})
	w.tell(coderPath, api.TurnEvent{Type: api.EventChanged, Conversation: "c1", Task: "build", Kind: "task", Number: 3, Turn: &api.Turn{Role: "tool",
		ToolResults: []api.ToolResult{{CallID: "1", Text: strings.Repeat("code\n", 40) + "the end \u202eof it"}, {CallID: "2", Text: "no such file", Error: "NotFound"}}}})
	x.shows("workspace_read", "/api/limit.go", "code", "more lines", "NotFound")
	x.lacks("the end of it")
	x.press("x")
	x.shows("the end of it")
	x.press("x")
	x.lacks("the end of it")
	// A turn that comes again is not shown twice, and one that changed takes its place.
	w.tell(coderPath, said(4, "Done, I think."))
	w.tell(coderPath, said(4, "Done."))
	x.shows("Done.")
	x.lacks("I think")
	if n := strings.Count(x.screen(), "Done."); n != 1 {
		t.Errorf("%d times", n)
	}
	// Who reads further up is left alone.
	x.press("g")
	x.shows("First.")
	before := strings.Split(x.screen(), "\n")[2:10]
	for i := range int64(30) {
		w.tell(coderPath, said(5+i, fmt.Sprintf("More %d.", i)))
	}
	x.until("has all", func() bool { return len(x.u.top().(*transcript).entries) == 34 })
	if after := strings.Split(x.screen(), "\n")[2:10]; strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Errorf("before:\n%s\nafter:\n%s", strings.Join(before, "\n"), strings.Join(after, "\n"))
	}
	x.press("G")
	x.shows("More 29.")
	w.tell(coderPath, said(50, "Newest."))
	x.shows("Newest.")
	x.press("esc")
	x.until("lets go of the transcript", func() bool { return w.watches(coderPath) == 0 })
}
