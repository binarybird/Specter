package ui

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"specter/api"
)

func threeRuns(t *testing.T) *world {
	w := newWorld(t)
	failed := summary("default", "fix-login", "Failed", 2*time.Hour)
	failed.Reason = "AgentBlocked"
	w.first["/v1/watch"] = []any{changed(summary("default", "add-limiter", "Running", 4*time.Minute)), changed(failed), changed(summary("docs", "nightly", "Succeeded", 30*time.Hour))}
	return w
}

// selected is the row that the keys act on.
func selected(x *terminal) string {
	if t, ok := x.u.top().(interface{ current() *row }); ok && t.current() != nil {
		return t.current().cells[0]
	}
	return ""
}

func TestRuns(t *testing.T) {
	w := threeRuns(t)
	x := w.console("", 120, 20)
	x.shows("add-limiter", "3/5", "412k", "Failed: AgentBlocked", "nightly", "docs", "1 running", "6 agents active", "live", "4m")
	if got := x.screen(); strings.Index(got, "add-limiter") > strings.Index(got, "fix-login") || !strings.Contains(got, "412k of 1.0M") {
		t.Errorf("%s", got)
	}
	if selected(x) != "add-limiter" {
		t.Errorf("%q is selected", selected(x))
	}
	// The selection stays on its run, whatever comes and goes.
	x.press("j")
	w.tell("/v1/watch", changed(summary("default", "brand-new", "Running", 0)))
	x.shows("brand-new")
	if selected(x) != "fix-login" {
		t.Errorf("%q is selected", selected(x))
	}
	w.tell("/v1/watch", api.Event{Type: api.EventDeleted, Object: &api.ObjectRef{UID: "default-fix-login", Kind: "TeamRun", Name: "fix-login"}})
	x.lacks("fix-login")
	if selected(x) != "nightly" {
		t.Errorf("%q is selected", selected(x))
	}
	x.enter("/new")
	x.shows("1 of 3")
	x.lacks("add-limiter")
	x.enter("/nightly") // another filter takes the place of the first
	x.shows("1 of 3", "nightly")
	x.press("esc")
	x.shows("add-limiter")
	x.enter(":project docs")
	x.shows("project docs", "nightly")
	x.lacks("add-limiter")
	x.press("q")
	if x.until("quits", func() bool { return x.quit }); !x.quit {
		t.Error("it goes on")
	}
}

func TestNoRuns(t *testing.T) {
	w := newWorld(t)
	x := w.console("default", 80, 24)
	x.shows("No runs yet", ":run TEAM")
}

func TestSmallTerminals(t *testing.T) {
	w := threeRuns(t)
	x := w.console("", 40, 8)
	x.shows("add-limiter", "Running")
	x.press("?")
	x.shows("Esc")
	x.press("esc")
	for _, size := range [][2]int{{39, 8}, {40, 7}, {1, 1}} {
		x.u.width, x.u.height = size[0], size[1]
		x.screen()
	}
	x.u.width, x.u.height = 30, 5
	x.shows("too small")
}

func TestProjects(t *testing.T) {
	w := threeRuns(t)
	w.get["/v1/projects"] = items(api.ProjectSummary{Name: "default", Runs: map[string]int{"Running": 1, "Failed": 1}, ActiveAgents: 2, Used: api.Budget{Tokens: 900}},
		api.ProjectSummary{Name: "docs", Runs: map[string]int{"Succeeded": 7}})
	x := w.console("", 100, 20)
	x.enter(":projects")
	x.shows("docs", "900", "7")
	x.press("j", "enter")
	x.shows("project docs", "nightly")
	x.lacks("add-limiter")
}

// manyAgents answers as the server does, a page at a time.
func manyAgents(n int) func(*http.Request) any {
	return func(r *http.Request) any {
		q := r.URL.Query()
		from, _ := strconv.Atoi(q.Get("after"))
		size, _ := strconv.Atoi(q.Get("limit"))
		p := api.Page[api.AgentSummary]{Items: []api.AgentSummary{}}
		for i := from; i < min(from+size, n); i++ {
			p.Items = append(p.Items, api.AgentSummary{Project: "default", Run: "add-limiter", Address: fmt.Sprintf("add-limiter/coder-%d", i), State: "Active", Task: "build"})
		}
		if from+size < n {
			p.More, p.Next = true, strconv.Itoa(from+size)
		}
		return p
	}
}

func TestAgents(t *testing.T) {
	w := threeRuns(t)
	w.get["/v1/agents"] = manyAgents(1200)
	x := w.console("", 120, 20)
	x.shows("add-limiter")
	x.enter(":agents")
	x.shows("coder-0", "build", "500+")
	if w.asked["/v1/agents"] != 1 {
		t.Errorf("%d pages were loaded", w.asked["/v1/agents"])
	}
	x.press("G")
	x.shows("1000+")
	// What is looked for may be on a page that is not loaded.
	x.enter("/coder-1199")
	x.shows("1 of 1200", "coder-1199")
	// A run that changes brings the agents up to date.
	w.set(func() { w.get["/v1/agents"] = manyAgents(3) })
	w.tell("/v1/watch", changed(summary("default", "add-limiter", "Failed", 0)))
	x.shows("0 of 3")
	x.press("esc")
	x.shows("coder-2")
	w.set(func() {
		w.deny["/v1/agents"] = &api.Error{Code: api.InvalidRequest, Message: "no\x1b[2J", Retry: api.RetryNo}
	})
	x.press("r")
	x.shows("InvalidRequest: no[2J", "coder-2")
}

func TestManyRowsAreFast(t *testing.T) {
	w := newWorld(t)
	for i := range 2000 {
		w.first["/v1/watch"] = append(w.first["/v1/watch"], changed(summary("default", fmt.Sprintf("run-%d", i), "Running", time.Duration(i)*time.Second)))
	}
	w.get["/v1/agents"] = manyAgents(3000)
	x := w.console("", 120, 40)
	x.until("has all", func() bool { return len(x.u.state.runs) == 2000 })
	slowest := func() (worst time.Duration) {
		for _, k := range []string{"j", "k", "pgdown", "G", "g", "/", "1", "9", "esc"} {
			began := time.Now()
			x.press(k)
			x.screen()
			worst = max(worst, time.Since(began))
		}
		return worst
	}
	runs := slowest()
	x.enter(":agents")
	x.enter("/coder")
	x.shows("3000")
	if agents := slowest(); max(runs, agents) > 50*time.Millisecond*slower {
		t.Errorf("a key took %v among 2000 runs, %v among 3000 agents", runs, agents)
	}
}

func TestLostConnection(t *testing.T) {
	w := threeRuns(t)
	x := w.console("", 120, 20)
	x.shows("live")
	down := &api.Error{Code: api.Unavailable, Message: "stopping", Retry: api.RetrySameKey}
	w.set(func() { w.deny["/v1/watch"] = down })
	w.s.CloseClientConnections()
	x.shows("connection lost", "add-limiter")
	if s := x.u.View().Content; !strings.Contains(s, faint.Render("x")[:3]) {
		t.Error("the old state does not look old")
	}
	w.set(func() {
		delete(w.deny, "/v1/watch")
		w.first["/v1/watch"] = []any{changed(summary("default", "after", "Running", 0))}
	})
	x.shows("live", "after")
	x.lacks("add-limiter", "connection lost")
}
