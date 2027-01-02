package ui

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"specter/api"
)

// twoSame has a run of the same name in two projects.
func twoSame(t *testing.T) *world {
	w := oneRun(t)
	w.first["/v1/watch"] = append(w.first["/v1/watch"], changed(summary("docs", "fix-login", "Running", time.Hour)))
	return w
}

func TestCommands(t *testing.T) {
	for _, tt := range []struct {
		typed string
		asks  string // the question, if there is one
		call  string // what is asked of Specter, or nothing
		says  string
	}{
		{":pause add-limiter", "", "POST default/teamruns/add-limiter/pause", "add-limiter is paused"},
		{":pause", "", "POST default/teamruns/add-limiter/pause", "add-limiter is paused"}, // the selected one
		{":resume add-limiter", "", "POST default/teamruns/add-limiter/resume", "add-limiter goes on"},
		{":pause add-limiter/coder-0", "", "POST default/teamruns/add-limiter/agents/coder-0/pause", "coder-0 is paused"},
		{":resume add-limiter/coder-0", "", "POST default/teamruns/add-limiter/agents/coder-0/resume", "coder-0 goes on"},
		{":resume add-limiter/build Use the test database.", "", `POST default/teamruns/add-limiter/tasks/build/resume {"text":"Use the test database."}`, "build goes on"},
		{":cancel add-limiter", "Cancel the run add-limiter in project default", "POST default/teamruns/add-limiter/cancel", "add-limiter is cancelled"},
		{":cancel add-limiter/build", "Cancel the task build of the run add-limiter in project default", "POST default/teamruns/add-limiter/tasks/build/cancel", "build is cancelled"},
		{":budget add-limiter tokens=2M turns=50 time=4h", "tokens from 1,000,000 to 2,000,000", `POST default/teamruns/add-limiter/budget {"tokens":2000000,"turns":50,"activeTime":"4h"}`, "add-limiter has a new budget"},
		{"@add-limiter/coder-0 Use the v2 API.", "", `POST default/teamruns/add-limiter/agents/coder-0/messages {"text":"Use the v2 API."}`, "coder-0 has the message"},

		{":pause fix-login", "", "", "in several projects: default, docs"},
		{":pause none", "", "", "no run none"},
		{":pause add-limiter now", "", "", "Write :pause"},
		{":resume add-limiter some text", "", "", "RUN/TASK"},
		{":cancel a/b/c", "", "", "a/b/c"},
		{":budget add-limiter", "", "", "tokens=2M"},
		{":budget add-limiter tokens=lots", "", "", "lots"},
		{":budget add-limiter coins=3", "", "", "coins"},
		{":project nowhere", "", "", "no project nowhere"},
		{":destroy", "", "", "no command destroy"},
		{"@coder-0 Hello", "", "", "@RUN/coder-0"}, // no run is open, and the selected row is a run
		{"@add-limiter/coder-0", "", "", "what to say"},
	} {
		t.Run(tt.typed, func(t *testing.T) {
			w := twoSame(t)
			x := w.console("", 100, 24)
			x.shows("add-limiter")
			typed := tt.typed
			if typed == "@coder-0 Hello" { // the key fills in the run
				x.press("@")
				x.u.prompt.input.SetValue("coder-0 Hello")
				x.press("enter")
				typed = ""
			}
			if strings.HasPrefix(typed, "@") {
				x.press("@")
				x.u.prompt.input.SetValue("")
				typed = typed[1:]
			}
			if typed != "" {
				x.enter(typed)
			}
			if tt.asks != "" {
				x.until("asks", func() bool { return strings.Contains(strings.Join(strings.Fields(x.screen()), " "), tt.asks) })
				if c := w.changes(); len(c) != 0 {
					t.Fatalf("it did not wait: %q", c)
				}
				x.press("y")
			}
			x.until("says "+tt.says, func() bool { return strings.Contains(strings.Join(strings.Fields(x.screen()), " "), tt.says) })
			if got := strings.Join(w.changes(), "; "); got != tt.call {
				t.Errorf("asked for %s\nnot        %s", got, tt.call)
			}
		})
	}
}

func TestQuestions(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 100, 24)
	x.shows("add-limiter")
	for _, no := range []string{"n", "enter", "esc", "q", "ctrl+c", "j"} {
		x.enter(":cancel")
		x.shows("Cancel the run add-limiter")
		x.press(no)
		x.shows("Nothing was changed")
	}
	if c := w.changes(); len(c) != 0 || x.quit {
		t.Errorf("%q", c)
	}
	// What is asked about stays the same, whatever happens meanwhile.
	x.enter(":cancel")
	w.tell("/v1/watch", api.Event{Type: api.EventDeleted, Object: &api.ObjectRef{UID: "default-add-limiter", Kind: "TeamRun"}})
	x.until("forgets it", func() bool { return len(x.u.state.runs) == 2 })
	x.send(tea.WindowSizeMsg{Width: 40, Height: 8})
	x.shows("Cancel the run", "y = yes")
	x.press("y")
	x.until("cancels", func() bool { return len(w.changes()) == 1 })
	if c := w.changes(); c[0] != "POST default/teamruns/add-limiter/cancel" {
		t.Errorf("%q", c)
	}
}

func TestPromptKeepsItsTarget(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 100, 24)
	x.shows("add-limiter")
	x.press(":")
	w.tell("/v1/watch", api.Event{Type: api.EventDeleted, Object: &api.ObjectRef{UID: "default-add-limiter", Kind: "TeamRun"}})
	x.until("selects another", func() bool { x.screen(); return selected(x) == "fix-login" })
	x.enter("pause")
	x.until("pauses", func() bool { return len(w.changes()) == 1 })
	if c := w.changes(); c[0] != "POST default/teamruns/add-limiter/pause" {
		t.Errorf("%q", c)
	}
}

func TestMessage(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 130, 30)
	x.shows("add-limiter")
	x.press("enter")
	x.shows("coder-0")
	x.press("j", "j", "j")
	x.enter("@Use the v2 API.") // the key has filled in who
	x.until("sends it", func() bool { return len(w.changes()) == 1 })
	x.enter("@") // nothing to say
	x.shows("what to say")
	x.press("enter")
	x.shows("First.")
	w.set(func() {
		w.deny[strings.TrimSuffix(coderPath, "transcript/watch")+"messages"] = &api.Error{Code: api.Conflict, Message: "the run has ended", Retry: api.RetryNo}
	})
	x.enter("@Too late")
	x.shows("Conflict: the run has ended")
	want := `POST default/teamruns/add-limiter/agents/coder-0/messages {"text":"Use the v2 API."}`
	if c := w.changes(); !slices.Equal(c, []string{want}) {
		t.Errorf("%q", c)
	}

	old := newWorld(t)
	old.first["/v1/watch"] = []any{changed(summary("default", "r1", "Running", 0))}
	old.get["/v1/version"] = func(*http.Request) any { return api.Version{Version: "0", Features: []string{"watch"}} }
	x = old.console("", 100, 20)
	x.shows("r1")
	x.press("@")
	x.shows("cannot take messages")
}

func TestStartRun(t *testing.T) {
	w := oneRun(t)
	x := w.console("docs", 100, 24)
	x.shows("nightly")
	x.enter(`:run small Say "hello" to everyone`)
	x.shows("started in project docs")
	c := w.changes()
	if len(c) != 1 {
		t.Fatalf("%q", c)
	}
	var sent api.ApplyRequest
	if err := json.Unmarshal([]byte(strings.TrimPrefix(c[0], "POST /v1/apply ")), &sent); err != nil {
		t.Fatal(err, c)
	}
	o := sent.Objects[0]
	if o.Kind != "TeamRun" || o.Metadata.Project != "docs" || !strings.HasPrefix(o.Metadata.Name, "small-") || string(o.Spec) != `{"task":{"input":{"text":"Say \"hello\" to everyone"}},"teamRef":"small"}` {
		t.Errorf("%+v %s", o, o.Spec)
	}
	if !strings.Contains(x.screen(), o.Metadata.Name) { // it was opened
		t.Errorf("%s", x.screen())
	}
	for _, bad := range []string{":run", ":run small", ":run Small! hello"} {
		x.enter(bad)
		x.shows(":run TEAM")
	}
	if n := len(w.changes()); n != 1 {
		t.Errorf("%d calls", n)
	}
}

func TestPlainText(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 100, 24)
	x.shows("add-limiter")
	x.press("tab")
	before := len(w.asked)
	x.enter("why did fix-login fail?")
	x.shows("no assistant yet")
	if len(w.changes()) != 0 || len(w.asked) != before {
		t.Error("it was sent")
	}
	// Commands can be written there too, and called back.
	x.press("tab")
	x.enter(":agents fix-login")
	x.shows("Agents of fix-login")
	x.press("tab", "up")
	x.shows(":agents fix-login")
	x.press("esc")
	x.send(tea.PasteMsg{Content: "ignored"})
	x.press(":")
	x.send(tea.PasteMsg{Content: "pro\x1bjects"})
	x.press("enter")
	x.until("opens projects", func() bool { return strings.Contains(x.u.top().name(), "Projects") })
}

func TestLeavingWhileItWaits(t *testing.T) {
	w := oneRun(t)
	release := make(chan bool)
	w.get["/v1/projects/default/teamruns/add-limiter/pause"] = func(*http.Request) any { <-release; return struct{}{} }
	x := w.console("", 100, 24)
	x.shows("add-limiter")
	x.enter(":pause")
	x.shows("Pausing")
	x.press("q")
	x.shows("Leave anyway?")
	x.press("n")
	close(release)
	x.shows("add-limiter is paused")
	x.press("q")
	x.until("quits", func() bool { return x.quit })
}

func TestOpenRun(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 100, 30)
	x.shows("nightly")
	x.press("j")
	x.enter(":open add-limiter")
	x.shows("TASKS", "coder-0")
	x.enter(":quit")
	x.until("quits", func() bool { return x.quit })
}

func TestEveryCommandIsExplained(t *testing.T) {
	w := newWorld(t)
	x := w.console("", 100, 60)
	x.press("?")
	for name := range commands {
		x.shows(":" + name)
	}
}
