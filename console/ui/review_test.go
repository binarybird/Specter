package ui

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"specter/api"
)

// These tests came from the review of the first version.

func TestPausedRunThatEnded(t *testing.T) {
	w := oneRun(t)
	r := summary("default", "add-limiter", "Cancelled", time.Minute)
	r.Paused = true // which the server never takes back
	w.first["/v1/watch"] = []any{changed(r)}
	w.first[runPath+"/watch"] = []any{limiter(func(r *api.Run) { r.Status.Phase, r.Status.Paused = "Cancelled", true })}
	x := w.console("", 120, 30)
	x.shows("Cancelled")
	x.lacks("Paused")
	x.press("enter")
	x.shows("Cancelled · team small")
	w.tell(runPath+"/watch", limiter(func(r *api.Run) { r.Status.Paused = true }))
	x.shows("Paused · team small")
}

func TestLongResultsKeepThePlace(t *testing.T) {
	w := oneRun(t)
	var all []any
	for i := range int64(20) {
		all = append(all, api.TurnEvent{Type: api.EventChanged, Conversation: "c1", Number: i, Turn: &api.Turn{Role: "tool",
			ToolResults: []api.ToolResult{{Text: fmt.Sprintf("result %d begins\n", i) + strings.Repeat("line\n", 60)}}}})
	}
	w.first[coderPath] = all
	x := w.console("", 100, 30)
	x.shows("add-limiter")
	x.do(x.u.push(newTranscript(target{project: "default", run: "add-limiter", agent: "coder-0"})))
	x.shows("more lines")
	x.press("pgup", "pgup")
	for !strings.Contains(strings.Split(x.screen(), "\n")[2], "begins") {
		x.press("k")
	}
	first := strings.Split(x.screen(), "\n")[2]
	for range 2 {
		x.press("x")
		if got := strings.Split(x.screen(), "\n")[2]; got != first {
			t.Errorf("%q was on top, and then %q", first, got)
		}
	}
	x.send(tea.WindowSizeMsg{Width: 50, Height: 30})
	if got := strings.Split(x.screen(), "\n")[2]; !strings.HasPrefix(first, strings.TrimRight(got, " ")) {
		t.Errorf("%q was on top, and then %q", first, got)
	}
}

func TestQuestionsAreComplete(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 40, 8)
	x.shows("add-limiter")
	x.enter(":budget add-limiter tokens=12400000 time=4h")
	if s := strings.Join(strings.Fields(x.screen()), " "); !strings.Contains(s, "project default? tokens from 1,000,000 to 12,400,000, working time from no limit to 4h") {
		t.Errorf("%s", s)
	}
	// What cannot be read cannot be agreed to.
	x.press("n")
	long := strings.Repeat("a", 60)
	x.enter(":cancel add-limiter/" + long)
	x.send(tea.WindowSizeMsg{Width: 40, Height: 8})
	x.u.asking.text += strings.Repeat(" and more", 30)
	x.shows("Make the terminal larger")
	x.press("y")
	if x.u.asking == nil || len(w.changes()) != 0 {
		t.Error("it was done")
	}
	x.send(tea.WindowSizeMsg{Width: 120, Height: 30})
	x.shows("y = yes")
	x.press("y")
	x.until("cancels", func() bool { return len(w.changes()) == 1 })
}

func TestWidePath(t *testing.T) {
	w := threeRuns(t)
	x := w.console("", 40, 10)
	x.shows("add-limiter")
	x.u.push(&reader{title: strings.Repeat("日本語", 20)})
	for width := 40; width < 60; width++ {
		x.u.width = width
		x.screen() // checks the width
	}
}

func TestOldStateIsGrey(t *testing.T) {
	w := threeRuns(t)
	x := w.console("", 100, 20)
	x.shows("live", "add-limiter")
	w.set(func() { w.deny["/v1/watch"] = &api.Error{Code: api.Unavailable, Retry: api.RetrySameKey} })
	w.s.CloseClientConnections()
	x.shows("connection lost")
	for _, l := range strings.Split(x.u.View().Content, "\n")[2:5] {
		if l != faint.Render(ansi.Strip(l)) {
			t.Errorf("%q does not look old", l)
		}
	}
}

// An answer that comes late opens nothing over what the user does by then.
func TestLateAnswer(t *testing.T) {
	for what, meanwhile := range map[string]func(*terminal){
		"another screen": func(x *terminal) { x.enter(":usage"); x.shows("Usage") },
		"a prompt":       func(x *terminal) { x.press(":") },
		"a question":     func(x *terminal) { x.enter(":cancel") },
	} {
		w := oneRun(t)
		release := make(chan bool)
		w.get["/v1/apply"] = func(*http.Request) any { <-release; return api.ApplyAnswer{} }
		x := w.console("", 120, 30)
		x.shows("add-limiter")
		x.enter(":run small Do it")
		x.shows("Starting a run")
		meanwhile(x)
		close(release)
		x.until("has the answer", func() bool { return x.u.pending == 0 })
		if _, opened := x.u.top().(*runScreen); opened {
			t.Errorf("the run was opened over %s", what)
		}
	}
}

func TestHostileDetails(t *testing.T) {
	bad := "a\x1b[2Jb\u202ec"
	for name, lines := range map[string][]string{
		"facts": facts(40, "why", bad),
		"part":  part(40, "Result", bad),
		"task":  aboutTask(api.Task{Name: bad, Phase: bad, Reason: bad, Note: bad, Parent: bad, Agent: bad, Result: &api.Result{Text: bad}}, 60),
		"agent": aboutAgent(api.RunStatus{Activity: []api.Activity{{Workspace: bad, Commits: 1}}}, api.AgentStatus{Address: bad, State: bad, Message: bad}, nil, 60),
	} {
		if s := strings.Join(lines, "\n"); strings.Contains(s, "\x1b[2J") || strings.Contains(s, "\u202e") {
			t.Errorf("%s: %q", name, s)
		}
	}
}

func TestSuggestionsAreInOrder(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 100, 20)
	x.shows("add-limiter")
	for range 20 {
		if all := x.u.suggestions(":"); !slices.IsSorted(namesOnly(all)) || !slices.Contains(all, "pause add-limiter") {
			t.Fatalf("%q", all)
		}
	}
}

func namesOnly(all []string) (names []string) {
	for _, s := range all {
		if n, rest, _ := strings.Cut(s, " "); rest == "" {
			names = append(names, n)
		}
	}
	return names
}

func TestPauseInAnOpenRun(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 100, 30)
	x.shows("add-limiter")
	x.press("enter")
	x.shows("TASKS") // and a task is selected
	x.enter(":pause")
	x.until("pauses", func() bool { return len(w.changes()) == 1 })
	if c := w.changes(); c[0] != "POST default/teamruns/add-limiter/pause" {
		t.Errorf("%q", c)
	}
}

func TestSelectedRowIsSeen(t *testing.T) {
	w := oneRun(t)
	x := w.console("", 40, 8)
	x.shows("add-limiter")
	x.press("enter")
	x.shows("TASKS")
	x.u.say("Something was said that takes two lines of it.", nil)
	x.shows("root")
}

func TestTextsTryAgain(t *testing.T) {
	again = 10 * time.Millisecond
	defer func() { again = 5 * time.Second }()
	w := threeRuns(t)
	x := w.console("", 100, 20)
	x.shows("add-limiter")
	down := true
	r := &reader{title: "file", load: func(context.Context) (string, error) {
		if down {
			return "", fmt.Errorf("no answer")
		}
		return "the text", nil
	}}
	x.do(x.u.push(r))
	x.shows("no answer", "r reload")
	down = false
	x.shows("the text")
}

func TestUnknownProject(t *testing.T) {
	w := threeRuns(t)
	x := w.console("defualt", 100, 20)
	x.shows("Nothing is in a project defualt")
	x.enter(":project")
	x.shows("add-limiter")
}

func TestFilterEndsWithTheList(t *testing.T) {
	w := threeRuns(t)
	x := w.console("", 100, 20)
	x.shows("add-limiter")
	x.enter("/nightly")
	x.lacks("add-limiter")
	x.enter(":project default")
	x.shows("add-limiter")
}

func TestHelpNamesAllKeys(t *testing.T) {
	w := newWorld(t)
	x := w.console("", 100, 60)
	x.press("?")
	x.shows("long tool results", "follow again", "load a list")
}

// Of two runs with one name, the selected one is meant.
func TestSelectedOfTwo(t *testing.T) {
	w := twoSame(t)
	x := w.console("", 100, 30)
	x.shows("nightly")
	x.enter("/docs fix")
	x.shows("1 of 4")
	x.enter(":pause fix-login")
	x.until("pauses", func() bool { return len(w.changes()) == 1 })
	if c := w.changes(); c[0] != "POST docs/teamruns/fix-login/pause" {
		t.Errorf("%q", c)
	}
}
