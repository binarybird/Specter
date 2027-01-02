package cli

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"specter/api"
	"specter/internal/apitest"
	"strings"
	"sync"
	"testing"
	"time"

	"specter/internal/control"
	"specter/internal/db/dbtest"
	"specter/internal/model"
	"specter/internal/server"
	"specter/internal/spec"
)

const smallTeam = "../spec/testdata/small-team.yaml"

const members = `  members:
    - {name: lead, roleRef: lead}
    - {name: writer, roleRef: writer, count: 2}
    - {name: checker, roleRef: checker}
`

// startTeam applies the small team, with another team spec if one is given,
// and starts a run of it named r1. Nothing works on the run but the test.
func startTeam(t *testing.T, teamSpec string) *control.Control {
	t.Helper()
	c := control.New(dbtest.New(t), t.TempDir())
	s := apitest.Server(t, server.New(c, "tok", func() {}, slog.New(slog.DiscardHandler), nil))
	t.Setenv("SPECTER_SERVER", s.URL)
	t.Setenv("SPECTER_TOKEN", "tok")
	b, err := os.ReadFile(smallTeam)
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	if teamSpec != "" {
		text = text[:strings.Index(text, "kind: Team\n")] + "kind: Team\nmetadata: {name: small}\nspec:\n" + teamSpec
	}
	if !strings.Contains(text, "interactive: ") { // most tests resume what is blocked
		text = strings.Replace(text, "metadata: {name: small}\nspec:\n", "metadata: {name: small}\nspec:\n  interactive: true\n", 1)
	}
	path := filepath.Join(t.TempDir(), "team.yaml")
	os.WriteFile(path, []byte(text+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: small, task: {input: {text: Say hello}}}\n"), 0o600)
	want(t, specter("apply", "-f", path), 0)
	return c
}

func TestShowInteractive(t *testing.T) {
	for mode, shown := range map[string]bool{"true": true, "false": false} {
		t.Run(mode, func(t *testing.T) {
			startTeam(t, "  interactive: "+mode+"\n  entrypoint: lead\n  members: [{name: lead, roleRef: lead}]\n")
			r := specter("run", "show", "r1")
			want(t, r, 0)
			if strings.Contains(r.out, "Interactive: yes") != shown {
				t.Error(r.out)
			}
		})
	}
}

// block blocks a running task as its agent would.
func block(t *testing.T, c *control.Control, address, reason string) {
	t.Helper()
	ctx := context.Background()
	wanted, err := c.Wanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range wanted {
		if w.Address != address {
			continue
		}
		a, err := c.StartAgent(ctx, w.AgentUID)
		if err != nil {
			t.Fatal(err)
		}
		ref := control.AgentRef{UID: a.AgentUID, Epoch: a.Epoch}
		work, err := c.Work(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.BlockTask(ctx, ref, work.Conversations[0].UID, reason, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("%s is not running", address)
}

const planned = "  entrypoint: lead\n" + members + `  plan:
    - {name: build, assignee: writer, input: Build}
    - {name: test, assignee: checker, input: Test, dependsOn: [build]}
`

func TestRunShowTeam(t *testing.T) {
	c := startTeam(t, planned)
	block(t, c, "r1/writer-0", "No \x1b[31mpen")
	r := specter("run", "show", "r1")
	want(t, r, 0)
	lines := strings.Split(r.out, "\n")
	for i, words := range []string{"r1 Running", "Interactive: yes", "root Pending lead", "build Blocked: No [31mpen r1/writer-0", "test Pending checker", "", "r1/checker-0 Idle"} {
		if i >= len(lines) || strings.Join(strings.Fields(lines[i]), " ") != words {
			t.Fatalf("line %d is not %q:\n%s", i, words, r.out)
		}
	}
	if strings.HasPrefix(lines[2], " ") || !strings.HasPrefix(lines[3], "  build") {
		t.Errorf("not indented:\n%s", r.out)
	}
	want(t, specter("task", "list", "r1"), 0, "  build", "root")
	want(t, specter("task", "show", "r1/test"), 0, "Pending", "build", "checker", "Test")
	want(t, specter("task", "show", "r1/nothing"), 1, "r1 has no task nothing")
	want(t, specter("agent", "list", "r1"), 0, "r1/writer-1", "Idle")
}

func TestFollowTeam(t *testing.T) {
	s := &api.RunStatus{RunState: api.RunState{Name: "r1", Phase: "Running"},
		Tasks:  []api.Task{{Name: "root", Member: "lead", Phase: "Pending"}, {Name: "build", Member: "writer", Agent: "r1/writer-0", Parent: "root", Phase: "Running"}},
		Agents: []api.AgentStatus{{Address: "r1/writer-0", State: "Active"}, {Address: "r1/lead-0", State: "Idle"}}}
	p := progress{}
	check := func(want ...string) {
		t.Helper()
		if got := strings.Join(p.changes(s), "\n"); got != strings.Join(want, "\n") {
			t.Errorf("got:\n%s", got)
		}
	}
	check("r1  Running", "  root  Pending  lead", "  build  Running  r1/writer-0")
	s.Agents[0].State = "Idle"
	check()
	s.Tasks[1].Phase, s.Tasks[1].Reason, s.Tasks[1].Note = "Blocked", "AgentBlocked", "No\n\x1bpen"
	check("  build  Blocked: No pen  r1/writer-0")
	s.Agents[0].State, s.Agents[0].Reason = "Paused", "PausedByOperator"
	check("  r1/writer-0  Paused: PausedByOperator")
	s.Agents[0].State, s.Agents[0].Reason = "Active", ""
	check("  r1/writer-0  Active")
}

func TestStuckTeam(t *testing.T) {
	task := func(name, member, agent, phase, reason string) api.Task {
		k := api.Task{Name: name, Member: member, Phase: phase, Reason: reason}
		if agent != "" {
			k.Agent = "r1/" + agent
		}
		return k
	}
	agent := func(name, state, reason string) api.AgentStatus {
		return api.AgentStatus{Address: "r1/" + name, State: state, Reason: reason}
	}
	limited := task("a", "writer", "writer-0", "Blocked", "BudgetExceeded")
	limited.Limit = &api.Limit{Level: "role", Field: "turns", Used: 10, Max: 10}
	outer := limited
	outer.Limit = &api.Limit{Level: "task", Task: "root", Field: "tokens", Max: 500}
	review := task("a", "writer", "writer-0", "InReview", "")
	waits := agent("lead-0", "Active", "")
	waits.Waiting = true
	for name, tt := range map[string]struct {
		tasks  []api.Task
		agents []api.AgentStatus
		want   []string // nothing if it can go on
	}{
		"blocked":              {[]api.Task{task("a", "writer", "writer-0", "Blocked", "No pen")}, []api.AgentStatus{agent("writer-0", "Idle", "")}, []string{"task a is blocked: No pen", "specter task resume r1/a"}},
		"another runs":         {[]api.Task{task("a", "writer", "writer-0", "Blocked", "No pen"), task("b", "writer", "writer-1", "Running", "")}, []api.AgentStatus{agent("writer-0", "Idle", ""), agent("writer-1", "Active", "")}, nil},
		"rests on a timer":     {[]api.Task{task("b", "writer", "writer-0", "Running", "")}, []api.AgentStatus{agent("writer-0", "Idle", "")}, nil},
		"an answer is written": {[]api.Task{task("a", "writer", "writer-0", "Blocked", "No pen")}, []api.AgentStatus{agent("checker-0", "Active", "")}, nil},
		"agent failed": {[]api.Task{task("a", "writer", "writer-0", "Blocked", "AgentFailed"), task("b", "writer", "", "Pending", "")}, []api.AgentStatus{agent("writer-0", "Failed", "CrashLimit")},
			[]string{"r1/writer-0", "CrashLimit", "specter run resume r1"}},
		"agent paused":        {[]api.Task{task("a", "writer", "writer-0", "Running", "")}, []api.AgentStatus{agent("writer-0", "Paused", "PausedByOperator")}, []string{"specter agent resume r1/writer-0"}},
		"queued behind it":    {[]api.Task{task("a", "writer", "", "Queued", "")}, []api.AgentStatus{agent("writer-0", "Failed", "CrashLimit")}, []string{"r1/writer-0"}},
		"queued behind block": {[]api.Task{task("a", "writer", "writer-0", "Blocked", "No pen"), task("b", "writer", "", "Queued", "")}, []api.AgentStatus{agent("writer-0", "Idle", "")}, []string{"task a is blocked"}},
		"queued":              {[]api.Task{task("a", "writer", "writer-0", "Blocked", "No pen"), task("b", "writer", "", "Queued", "")}, []api.AgentStatus{agent("writer-0", "Idle", ""), agent("writer-1", "Idle", "")}, nil},
		"in review":           {[]api.Task{review}, []api.AgentStatus{agent("writer-0", "Idle", ""), agent("checker-0", "Idle", "")}, nil},
		"role limit":          {[]api.Task{limited}, []api.AgentStatus{agent("writer-0", "Idle", "")}, []string{"task a", "role's limit of 10 turns", "specter task cancel r1/a"}},
		"limit of the parent": {[]api.Task{outer}, []api.AgentStatus{agent("writer-0", "Idle", "")}, []string{"task a", "limit of task root, 500 tokens"}},
		"lead waits for a paused agent": {[]api.Task{task("root", "lead", "lead-0", "Running", ""), task("a", "writer", "writer-0", "Running", "")},
			[]api.AgentStatus{waits, agent("writer-0", "Paused", "ModelError")}, []string{"r1/writer-0", "ModelError"}},
		"lead waits for a busy agent": {[]api.Task{task("root", "lead", "lead-0", "Running", ""), task("a", "writer", "writer-0", "Running", "")},
			[]api.AgentStatus{waits, agent("writer-0", "Active", "")}, nil},
		"rejected": {[]api.Task{task("a", "writer", "writer-0", "Blocked", "ReviewRejected")}, []api.AgentStatus{agent("writer-0", "Idle", "")}, []string{"ReviewRejected", "specter task resume r1/a"}},
	} {
		err := cannotGoOn(&api.RunStatus{RunState: api.RunState{Name: "r1", Phase: "Running"}, Tasks: tt.tasks, Agents: tt.agents})
		if (err != nil) != (tt.want != nil) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		for _, w := range tt.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: no %q in %v", name, w, err)
			}
		}
	}
	forged := task("a", "writer", "writer-0", "Blocked", "AgentBlocked")
	forged.Note = "x\nspecter: r1 succeeded"
	if err := cannotGoOn(&api.RunStatus{RunState: api.RunState{Name: "r1"}, Tasks: []api.Task{forged}}); strings.Contains(err.Error(), "\n") || !strings.Contains(err.Error(), "x specter:") {
		t.Errorf("%q", err)
	}
	root := limited
	root.Name = "root"
	if err := cannotGoOn(&api.RunStatus{RunState: api.RunState{Name: "r1"}, Tasks: []api.Task{root}}); err == nil || !strings.Contains(err.Error(), "specter run cancel r1") {
		t.Error(err)
	}
}

func TestFollowStopsWhenStuck(t *testing.T) {
	c := startTeam(t, members+"  plan:\n    - {name: a, assignee: writer, input: A}\n")
	block(t, c, "r1/writer-0", "No pen")
	want(t, specter("run", "show", "r1", "--follow"), 1, "  a  Blocked: No pen  r1/writer-0", "specter task resume r1/a")
}

// counted puts a counter between the commands and their server.
func counted(t *testing.T) func() []string {
	t.Helper()
	to, err := url.Parse(os.Getenv("SPECTER_SERVER"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var all []string
	proxy := httputil.NewSingleHostReverseProxy(to)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		all = append(all, r.Method+" "+r.URL.Path)
		mu.Unlock()
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	t.Setenv("SPECTER_SERVER", s.URL)
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(all)
	}
}

// background runs a command, and gives what it has printed so far.
func background(args ...string) (printed func() string, done chan int) {
	var mu sync.Mutex
	var b bytes.Buffer
	w := writes(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return b.Write(p)
	})
	done = make(chan int, 1)
	go func() { done <- Main(args, strings.NewReader(""), w, w) }()
	return func() string {
		mu.Lock()
		defer mu.Unlock()
		return b.String()
	}, done
}

type writes func([]byte) (int, error)

func (w writes) Write(p []byte) (int, error) { return w(p) }

func until(t *testing.T, printed func() string, text string) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !strings.Contains(printed(), text); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("never printed %q:\n%s", text, printed())
		}
	}
}

func ends(t *testing.T, printed func() string, done chan int, code int) {
	t.Helper()
	select {
	case got := <-done:
		if got != code {
			t.Errorf("returned %d, want %d:\n%s", got, code, printed())
		}
	case <-time.After(20 * time.Second):
		t.Fatalf("it does not end:\n%s", printed())
	}
}

func TestFollowWatches(t *testing.T) {
	startTeam(t, planned)
	requests := counted(t)
	printed, done := background("run", "show", "r1", "--follow")
	until(t, printed, "build  Running")
	want(t, specter("agent", "pause", "r1/checker-0"), 0)
	until(t, printed, "r1/checker-0  Paused: PausedByOperator")
	want(t, specter("run", "cancel", "r1"), 0)
	ends(t, printed, done, 1)
	if got := printed(); !strings.HasPrefix(got, "r1  Running\n  root  Pending  lead\n  build  Running  r1/writer-0\n  test  Pending  checker\n") || !strings.Contains(got, "r1 did not succeed: Cancelled") || strings.Count(got, "build  Running") != 1 {
		t.Errorf("%s", got)
	}
	watches := 0
	for _, r := range requests() {
		if strings.Contains(r, "GET") {
			watches++
		}
	}
	if watches != 1 {
		t.Errorf("%q", requests())
	}
	want(t, specter("run", "show", "none", "--follow"), 1, "none")
}

func TestFollowPausedRun(t *testing.T) {
	startTeam(t, planned)
	printed, done := background("run", "show", "r1", "--follow")
	until(t, printed, "build  Running")
	want(t, specter("run", "pause", "r1"), 0)
	ends(t, printed, done, 1)
	until(t, printed, "r1 is paused. Continue it with `specter run resume r1`")
}

// says adds replies to the transcript of a task's agent.
func says(t *testing.T, c *control.Control, address string, texts ...string) {
	t.Helper()
	ctx := context.Background()
	wanted, err := c.Wanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range wanted {
		if w.Address != address {
			continue
		}
		a, err := c.StartAgent(ctx, w.AgentUID)
		if err != nil {
			t.Fatal(err)
		}
		ref := control.AgentRef{UID: a.AgentUID, Epoch: a.Epoch}
		work, err := c.Work(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		for _, text := range texts {
			r, err := c.Reserve(ctx, ref, work.Conversations[0].UID, spec.Budget{Turns: 1})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := c.CommitReply(ctx, ref, r.ID, nil, nil, model.Message{Role: "assistant", Text: text}, nil, 0); err != nil {
				t.Fatal(err)
			}
		}
		return
	}
	t.Fatalf("%s is not running", address)
}

func TestTranscriptFollow(t *testing.T) {
	c := startTeam(t, planned)
	says(t, c, "r1/writer-0", "First.")
	printed, done := background("agent", "transcript", "r1/writer-0", "--follow")
	until(t, printed, "First.")
	says(t, c, "r1/writer-0", "Second.")
	until(t, printed, "Second.")
	says(t, c, "r1/writer-0", "Last.")
	want(t, specter("run", "cancel", "r1"), 0) // at once, so that the last may not have been told yet
	ends(t, printed, done, 0)
	if got, all := printed(), specter("agent", "transcript", "r1/writer-0").out; got != all || strings.Count(got, "=== task build") != 1 || !strings.Contains(got, "Last.") {
		t.Errorf("followed:\n%s\nshown:\n%s", got, all)
	}
	want(t, specter("agent", "transcript", "r1/writer-0", "--follow"), 0, "Last.") // of a run that has ended
	want(t, specter("agent", "transcript", "r1/writer-0", "--follow", "--task", "other"), 1, "no conversation about a task other")
	want(t, specter("agent", "transcript", "r1/writer-9", "--follow"), 1, "writer-9")
}

func TestRunListAll(t *testing.T) {
	c := startTeam(t, planned)
	block(t, c, "r1/writer-0", "No pen")
	b, _ := os.ReadFile(smallTeam)
	path := filepath.Join(t.TempDir(), "other.yaml")
	os.WriteFile(path, []byte(strings.ReplaceAll(string(b)+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r2}\nspec: {teamRef: small, task: {input: {text: Say hello}}}\n", "metadata: {", "metadata: {project: other, ")), 0o600)
	want(t, specter("apply", "-f", path), 0)
	want(t, specter("run", "pause", "r2", "--project", "other"), 0)
	r := specter("run", "list", "--all-projects")
	want(t, r, 0)
	var got []string
	for _, l := range strings.Split(strings.TrimSpace(r.out), "\n") {
		f := strings.Fields(l)
		got = append(got, strings.Join(f[:len(f)-min(len(f), 2)], " "))
	}
	if all := strings.Join(got, "|"); !strings.HasPrefix(r.out, "PROJECT  NAME  TEAM   PHASE") || len(got) != 3 || !strings.HasPrefix(got[1], "other r2 small Running (paused) 0/") || !strings.HasPrefix(got[2], "default r1 small Running 0/3, 1 blocked") {
		t.Errorf("%s\n%s", all, r.out)
	}
}

func TestAgentMessage(t *testing.T) {
	c := startTeam(t, planned)
	block(t, c, "r1/writer-0", "No pen")
	want(t, specter("agent", "message", "r1/writer-0", "Use a pencil."), 0, "r1/writer-0 has m1, about task build")
	want(t, specter("agent", "message", "r1/checker-0", "Get ready."), 0, "r1/checker-0 has m2\n")
	want(t, specter("task", "list", "r1"), 0, "build  Running")
	want(t, specter("agent", "message", "r1/writer-0", " "), 1, "say something")
	want(t, specter("agent", "message", "r1/writer-0"), 2)
}

func TestParams(t *testing.T) {
	startTeam(t, "") // whose plan has no parameters, but it declares tone
	r := specter("run", "small", "Say hello", "--param", "tone=very=formal")
	want(t, r, 0)
	name := strings.Fields(r.out)[0]
	want(t, specter("get", "teamrun", name, "-o", "yaml"), 0, "tone: very=formal")
	want(t, specter("run", "small", "x", "--param", "size=5"), 1, "size")
	want(t, specter("run", "small", "x", "--param", "tone=a", "--param", "tone=b"), 2, "tone")
}

func TestContactsCommand(t *testing.T) {
	startTeam(t, "")
	want(t, specter("contacts", "r1/lead-0"), 0, "writer", "Writes short texts.", "tell", "ask", "question", "r1/writer-0 idle", "r1/writer-1 idle")
	if r := specter("contacts", "r1/lead-0", "checker"); r.code != 0 || strings.Contains(r.out, "checker") || r.out != specter("contacts", "r1/lead-0", "zebra").out {
		t.Errorf("%+v", r)
	}
	want(t, specter("agent", "pause", "r1/writer-1"), 0, "r1/writer-1 paused")
	want(t, specter("contacts", "r1/lead-0"), 0, "r1/writer-1 paused")
	want(t, specter("agent", "resume", "r1/writer-1"), 0, "r1/writer-1 resumed")
	want(t, specter("can-send", "r1/lead-0", "writer", "ask"), 0, "allowed")
	want(t, specter("can-send", "r1/lead-0", "writer-1", "tell", "question"), 0, "allowed")
	want(t, specter("can-send", "r1/lead-0", "checker", "tell"), 1, "refused", "no rule allows it")
	want(t, specter("can-send", "r1/lead-0", "writer", "shout"), 1, "tell")
}

func TestTaskCommands(t *testing.T) {
	c := startTeam(t, planned)
	want(t, specter("task", "resume", "r1/build", "Go on"), 1, "not blocked")
	block(t, c, "r1/writer-0", "No pen")
	want(t, specter("task", "resume", "r1/build", "Use a pencil"), 0, "r1/build resumed")
	want(t, specter("task", "cancel", "r1/root"), 1, "specter run cancel r1")
	want(t, specter("task", "cancel", "r1/build"), 0, "r1/build cancelled")
	want(t, specter("agent", "transcript", "r1/writer-0"), 0, "task build")
	want(t, specter("agent", "transcript", "r1/writer-0", "--task", "other"), 1, "no conversation about a task other")
	for _, args := range [][]string{{"task"}, {"task", "show", "r1"}, {"task", "resume", "r1/build"}, {"agent"}, {"agent", "pause", "r1"}, {"contacts"}, {"can-send", "r1/lead-0", "writer"}, {"run", "small", "x", "--param", "tone"}} {
		if r := specter(args...); r.code != 2 {
			t.Errorf("%v: %+v", args, r)
		}
	}
}

func TestFollowFailedRun(t *testing.T) {
	c := startTeam(t, "  interactive: false\n"+members+"  plan:\n    - {name: a, assignee: writer, input: A}\n")
	block(t, c, "r1/writer-0", "No pen")
	// The controller, which this server does not have, ends the run.
	active, err := c.ActiveRuns(t.Context())
	if err != nil || len(active) != 1 {
		t.Fatal(active, err)
	}
	if err := c.Reconcile(t.Context(), active[0], time.Now()); err != nil {
		t.Fatal(err)
	}
	r := specter("run", "show", "r1", "--follow")
	want(t, r, 1, "r1 did not succeed: Failed", "task a failed: AgentBlocked: No pen")
	if strings.Contains(r.out+r.err, "resume") {
		t.Errorf("it suggests to resume: %+v", r)
	}
}

func TestFailure(t *testing.T) {
	for _, tt := range []struct {
		status api.RunStatus
		want   []string
	}{
		{api.RunStatus{RunState: api.RunState{Name: "r1", Phase: "Failed", Reason: "SecretNotSet: k.a, k.b"}}, []string{"`specter secret set k a`", "`specter secret set k b`"}},
		{api.RunStatus{RunState: api.RunState{Name: "r1", Phase: "Failed", Reason: "BudgetExceeded: 9 tokens"}}, []string{"9 tokens", "Raise the limit"}},
		{api.RunStatus{RunState: api.RunState{Name: "r1", Phase: "Failed"}, Tasks: []api.Task{{Name: "a", Phase: "Failed", Reason: "BudgetExceeded", Limit: &api.Limit{Level: "task", Task: "a", Field: "tokens", Max: 5}}}},
			[]string{"task a failed: BudgetExceeded, the limit of task a, 5 tokens", "Raise the limit"}},
	} {
		got := failure(&tt.status).Error()
		for _, w := range tt.want {
			if !strings.Contains(got, w) {
				t.Errorf("%q lacks %q", got, w)
			}
		}
	}
}

// Without people, an agent that cannot write audit entries tries again.
func TestAuditPauseIsNotStuck(t *testing.T) {
	s := &api.RunStatus{RunState: api.RunState{Name: "r1", Phase: "Running"}, Agents: []api.AgentStatus{{Address: "r1/a-0", State: "Paused", Reason: "AuditUnavailable"}}}
	if err := cannotGoOn(s); err != nil {
		t.Error(err)
	}
	if s.Interactive = true; cannotGoOn(s) == nil {
		t.Error("an interactive run waits for a person")
	}
}

func TestCanSendShowsRate(t *testing.T) {
	startTeam(t, `  entrypoint: lead
  members: [{name: lead, roleRef: lead}, {name: writer, roleRef: writer}]
  communication: {allow: [{from: [lead], to: [writer], kinds: [tell], types: [text], rate: 2/m}]}
`)
	want(t, specter("can-send", "r1/lead-0", "writer", "tell"), 0, "communication.allow[0], at most 2/m")
}

func TestEscalationLines(t *testing.T) {
	got := strings.Join(escalationLines([]api.Escalation{
		{Agent: "r1/researcher-0", Class: "denied", Code: "Denied", Failures: 3},
		{Agent: "r1/writer-0", Class: "limited", Code: "RateLimited", Failures: 5, Paused: true, Told: "r1/lead-0"},
		{Agent: "r1/writer-1", Class: "agent", Code: "CrashLimit", Failures: 1, Told: "r1/lead-0"},
		{Agent: "r1/writer-1", Class: "agent", Code: "ModelError", Failures: 1, Paused: true, Told: "r1/lead-0"},
	}), "\n")
	want := "r1/researcher-0: 3 denied (nobody to tell)\nr1/writer-0: 5 limited, paused (told r1/lead-0)\nr1/writer-1: failed, CrashLimit (told r1/lead-0)\nr1/writer-1: paused, ModelError (told r1/lead-0)"
	if got != want {
		t.Errorf("%s", got)
	}
}

// Such a pause ends by itself, unless the run waits for people.
func TestFollowWaitsForPolicyPause(t *testing.T) {
	s := &api.RunStatus{RunState: api.RunState{Name: "r1", Phase: "Running"}, Agents: []api.AgentStatus{{Address: "r1/lead-0", State: "Active", Waiting: true}, {Address: "r1/writer-0", State: "Paused", Reason: "FailurePolicy"}},
		Tasks: []api.Task{{Name: "root", Phase: "Running", Agent: "r1/lead-0"}, {Name: "a", Parent: "root", Phase: "Running", Agent: "r1/writer-0"}}}
	if err := cannotGoOn(s); err != nil {
		t.Error(err)
	}
	s.Interactive = true
	if err := cannotGoOn(s); err == nil || !strings.Contains(err.Error(), "specter agent resume r1/writer-0") {
		t.Error(err)
	}
}

func TestFollowSaysThatItIsAlone(t *testing.T) {
	startTeam(t, planned)
	to, _ := url.Parse(os.Getenv("SPECTER_SERVER"))
	proxy := httptest.NewServer(&httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(to) }, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0)})
	t.Cleanup(proxy.Close)
	t.Setenv("SPECTER_SERVER", proxy.URL)
	printed, done := background("run", "show", "r1", "--follow")
	until(t, printed, "build  Running")
	proxy.CloseClientConnections()
	until(t, printed, "specter: connected again\n")
	want(t, specter("run", "cancel", "r1"), 0)
	ends(t, printed, done, 1)
	if got := printed(); strings.Count(got, "specter: lost the connection to Specter at "+proxy.URL+", and trying again\n") != 1 || strings.Count(got, "connected again") != 1 {
		t.Errorf("%s", got)
	}
}
