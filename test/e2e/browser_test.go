package e2e

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
)

const browserImage = "mcr.microsoft.com/playwright/mcp@sha256:e2b408bd18452f9fcdbdda0d00c8377c430aaa6525cdc647e06557e4ec240fd3"

var savedPicture = regexp.MustCompile(`(?:saved|image) (a\d+): \S+\.(?:png|jpe?g)`)

// all waits until n agents have come here.
type all struct {
	mu   sync.Mutex
	came map[string]bool
	n    int
	done chan struct{}
}

func together(n int) *all { return &all{came: map[string]bool{}, n: n, done: make(chan struct{})} }

func (a *all) wait(t *testing.T, who string) {
	a.mu.Lock()
	if !a.came[who] {
		if a.came[who] = true; len(a.came) == a.n {
			close(a.done)
		}
	}
	a.mu.Unlock()
	select {
	case <-a.done:
	case <-time.After(40 * time.Second):
		t.Errorf("%s waited in vain for the others", who)
	}
}

// steps answers an agent's nth request with its nth step.
func steps(r model.Request, all ...func(last string) model.ToolCall) model.Message {
	n := 0
	for _, m := range r.Messages {
		if m.Role == "assistant" {
			n++
		}
	}
	last := ""
	for _, x := range r.Messages[len(r.Messages)-1].ToolResults {
		last += x.Text
	}
	c := all[min(n, len(all)-1)](last)
	c.ID = fmt.Sprintf("call-%d", n)
	return model.Message{ToolCalls: []model.ToolCall{c}}
}

func call(name, args string, more ...any) func(string) model.ToolCall {
	return func(string) model.ToolCall { return model.ToolCall{Name: name, Args: fmt.Sprintf(args, more...)} }
}

// patient is wait for things that take a browser a while.
func (d *daemon) patient(what string, limit time.Duration, ok func(*control.RunStatus) bool) *control.RunStatus {
	d.Helper()
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		s := fetch[run](d, r1).Status
		for _, a := range s.Agents {
			if a.State == "Paused" || a.State == "Failed" {
				d.Fatalf("%s is %s: %s %s", a.Address, a.State, a.Reason, a.Message)
			}
		}
		if ok(&s) {
			return &s
		}
	}
	d.Fatalf("never %s: %s", what, d.request("GET", r1, ""))
	return nil
}

func over(s *control.RunStatus) bool {
	return s.Phase != "Pending" && s.Phase != "Running" || slices.ContainsFunc(s.Tasks, func(t control.Task) bool { return t.Phase == "Blocked" })
}

func (d *daemon) toolResults(agent string) (all []model.ToolResult) {
	d.Helper()
	for _, v := range d.transcripts(agent) {
		for _, m := range v.Turns {
			all = append(all, m.ToolResults...)
		}
	}
	return all
}

func TestA10Browser(t *testing.T) {
	t.Parallel()
	runtime := containers(t)
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		c, _ := r.Cookie("who")
		if c == nil {
			http.SetCookie(w, &http.Cookie{Name: "who", Value: r.URL.Query().Get("me")})
			fmt.Fprint(w, "<title>new</title>You are new. <a href='/'>Go on</a>")
			return
		}
		fmt.Fprintf(w, "<title>known</title>You are %s.", c.Value)
	}))
	defer site.Close()
	s := serveModel(t, "")
	both := together(2)
	s.reply = func(_ string, r model.Request) model.Message {
		me := "ann"
		if strings.Contains(r.System, "You are r1/visitor-1") {
			me = "ben"
		}
		return steps(r,
			call("browser__browser_navigate", `{"url":"%s/?me=%s"}`, site.URL, me),
			func(last string) model.ToolCall {
				id := regexp.MustCompile(`saved (a\d+): page-\S+\.yml`).FindStringSubmatch(last)
				if id == nil {
					t.Errorf("the page was not saved: %q", last)
					id = []string{"", "a0"}
				}
				return model.ToolCall{Name: "artifact_get", Args: fmt.Sprintf(`{"id":%q}`, id[1])}
			},
			func(string) model.ToolCall {
				both.wait(t, me) // both browsers are open now
				return model.ToolCall{Name: "browser__browser_navigate", Args: fmt.Sprintf(`{"url":%q}`, site.URL)}
			},
			call("browser__browser_snapshot", `{}`),
			call("browser__browser_take_screenshot", `{"type":"png","scale":"css"}`),
			call("browser__browser_navigate", `{"url":"https://not-listed.example/"}`),
			call("browser__browser_navigate", `{"url":"http://192.168.1.1/"}`),
			call("task_complete", `{"text":"Done."}`))
	}
	data := t.TempDir()
	d := specterd(t, data, "", runtime)
	defer d.stop()
	team := `apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: local}
` + s.endpoint("anthropic", "  models: [{name: m, contextWindow: 200000, images: true}]\n  auth: {secretRef: {name: key, key: k}}\n") + `---
apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: key}
spec: {keys: [k]}
---
apiVersion: specter/v1alpha1
kind: SandboxProfile
metadata: {name: browser}
spec:
  image: ` + browserImage + `
  resources: {cpu: 2, memory: 2Gi, disk: 512Mi, pids: 512, shm: 1Gi}
  network: {default: deny, allow: [{host: 127.0.0.1, port: ` + site.URL[strings.LastIndex(site.URL, ":")+1:] + `}]}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: browser}
spec:
  local: {profileRef: browser, artifacts: /artifacts, args: [--isolated, --proxy-server, "http://127.0.0.1:3128", --output-dir, /artifacts]}
  tools: [{name: browser_navigate, effect: write, timeout: 1m}, {name: browser_snapshot, effect: read}, {name: browser_take_screenshot, effect: read}]
---
apiVersion: specter/v1alpha1
kind: Workspace
metadata: {name: shots}
spec: {}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: visitor}
spec:
  description: Visits.
  prompt: {text: Visit.}
  model: {endpointRef: local, name: m}
  tools: [{serverRef: browser, allow: [browser_navigate, browser_snapshot, browser_take_screenshot]}]
---
apiVersion: specter/v1alpha1
kind: Team
metadata: {name: visits}
spec:
  members: [{name: visitor, roleRef: visitor, count: 2}]
  plan: [{name: a, assignee: visitor, input: Visit}, {name: b, assignee: visitor, input: Visit}]
  workspaces: [{workspaceRef: shots, access: [{members: [visitor], artifacts: write}]}]
`
	d.apply(team)
	d.set("key", "k", "a-long-enough-key")
	d.applyRun(team, "visits")
	if st := d.patient("ended", 90*time.Second, over); st.Phase != "Succeeded" {
		t.Errorf("%+v", st)
	}
	for agent, me := range map[string]string{"visitor-0": "ann", "visitor-1": "ben"} {
		all := d.toolResults(agent)
		if len(all) < 7 {
			t.Fatalf("%s: %+v", agent, all)
		}
		if !strings.Contains(all[1].Text, "You are new.") {
			t.Errorf("%s read %s %q", agent, all[1].Error, all[1].Text)
		}
		if !strings.Contains(all[3].Text, "You are "+me+".") {
			t.Errorf("%s saw %q", agent, all[3].Text)
		}
		shot := savedPicture.FindStringSubmatch(all[4].Text)
		if shot == nil || len(all[4].Images) != 1 {
			t.Fatalf("%s: %q, %d images", agent, all[4].Text, len(all[4].Images))
		}
		if b := d.request("GET", "/v1/projects/default/workspaces/shots/artifacts/"+shot[1]+"?run=r1", ""); !strings.HasPrefix(b, "\x89PNG") {
			t.Errorf("%s: the artifact begins with %q", agent, b[:min(len(b), 20)])
		}
		for i, host := range map[int]string{5: "not-listed.example:443", 6: "192.168.1.1:80"} {
			if all[i].Error != "NetworkDenied" || !strings.Contains(all[i].Text, host) {
				t.Errorf("%s: %s %q", agent, all[i].Error, all[i].Text)
			}
		}
	}
	pictures := 0
	for _, q := range s.seen() {
		for _, m := range q.Messages {
			for _, x := range m.ToolResults {
				for _, i := range x.Images {
					if bytes.HasPrefix(i.Bytes, []byte("\x89PNG")) {
						pictures++
					}
				}
			}
		}
	}
	if pictures != 6 { // each in the three requests after it
		t.Errorf("the model got %d pictures", pictures)
	}
	d.wait("without containers", func() bool { return d.boxes() == 0 })
}

// A12 with the example's own team, on replies that a model could have given.
func TestA12Scripted(t *testing.T) {
	t.Parallel()
	runtime := containers(t)
	site := httptest.NewServer(http.FileServer(http.Dir("testdata/site")))
	defer site.Close()
	b, err := os.ReadFile("../../docs/spec/examples/ux-review-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	s := serveModel(t, "")
	port := site.URL[strings.LastIndex(site.URL, ":")+1:]
	team := string(b)
	for _, r := range [][2]string{
		{", project: ux}", "}"}, {"ux-review-1", "r1"},
		{"{host: www.example.com, port: 443}", "{host: 127.0.0.1, port: " + port + "}"},
		{"{siteUrl: https://www.example.com}", "{siteUrl: \"" + site.URL + "\"}"},
		{"  provider: anthropic\n", "  provider: anthropic\n  url: " + s.URL + "\n"},
		{"mcr.microsoft.com/playwright/mcp:latest", browserImage},
	} {
		if !strings.Contains(team, r[0]) {
			t.Fatalf("the example does not hold %q", r[0])
		}
		team = strings.ReplaceAll(team, r[0], r[1])
	}

	visitors := together(3)
	s.reply = func(_ string, r model.Request) model.Message {
		who, _, _ := strings.Cut(strings.TrimPrefix(r.System, "You are r1/"), "-0,")
		observe := func(last string) model.ToolCall {
			shot := savedPicture.FindStringSubmatch(last)
			if shot == nil {
				t.Errorf("%s has no screenshot: %q", who, last)
				shot = []string{"", "a0"}
			}
			return model.ToolCall{Name: "workspace_append", Args: fmt.Sprintf(`{"collection":"observations","record":{"page":"/","goal":"1","observed":"Seen by %s","impact":"Unclear","severity":"high","screenshot":%q}}`, who, shot[1])}
		}
		done := call("task_complete", `{"text":"Done."}`)
		browser := "desktop-browser__browser_"
		if who == "mobile" {
			browser = "mobile-browser__browser_"
		}
		switch who {
		case "first-time", "mobile", "keyboard":
			return steps(r, call(browser+"navigate", `{"url":%q}`, site.URL),
				func(string) model.ToolCall {
					visitors.wait(t, who)
					if who == "keyboard" {
						return model.ToolCall{Name: browser + "press_key", Args: `{"key":"Tab"}`}
					}
					return model.ToolCall{Name: "send", Args: `{"to":"keyboard","text":"The menu is hard to find"}`}
				},
				call(browser+"take_screenshot", `{"type":"png","scale":"css"}`), observe, done)
		case "checker":
			return steps(r, call("workspace_query", `{"collection":"observations"}`),
				call(browser+"navigate", `{"url":%q}`, site.URL),
				call("mobile-browser__browser_navigate", `{"url":%q}`, site.URL),
				call("workspace_record_update", `{"id":"r1","revision":1,"set":{"confirmed":true}}`), done)
		}
		return steps(r, call("workspace_query", `{"collection":"observations"}`),
			call("workspace_write", `{"path":"/report.md","text":"# Three changes\n"}`), done)
	}
	d := specterd(t, t.TempDir(), "", runtime)
	defer d.stop()
	head, runSpec, _ := strings.Cut(team, "---\napiVersion: specter/v1alpha1\nkind: TeamRun\n")
	d.apply(head)
	d.set("anthropic-key", "apiKey", "a-long-enough-key")
	d.apply(head + "---\napiVersion: specter/v1alpha1\nkind: TeamRun\n" + runSpec)
	if st := d.patient("ended", 100*time.Second, over); st.Phase != "Succeeded" {
		t.Errorf("%+v", st)
	}

	var ends []string
	denied := 0
	for _, e := range d.entries() {
		switch {
		case e.Action == "agent.started" && e.Target.Name == "r1/checker-0":
			ends = append(ends, "checker starts")
		case e.Action == "task.finished":
			ends = append(ends, strings.SplitN(e.Target.Name, "-", 2)[0])
		case e.Action == "tool.denied" && e.Target.Name == "send":
			denied++
		}
	}
	if got := strings.Join(ends, ", "); !strings.HasPrefix(got, "visit, visit, visit, checker starts, check") {
		t.Errorf("order: %s", got)
	}
	if denied != 2 {
		t.Errorf("%d messages denied", denied)
	}
	const ws = "/v1/projects/default/workspaces/ux-reviews"
	records := fetch[list[control.StoredRecord]](d, ws+"/records?run=r1&collection=observations").Items
	artifacts := fetch[list[control.Artifact]](d, ws+"/artifacts?run=r1").Items
	if len(records) != 3 {
		t.Errorf("%d observations", len(records))
	}
	for _, r := range records {
		id := string(regexp.MustCompile(`"screenshot": ?"(a\d+)"`).FindSubmatch([]byte(fmt.Sprintf("%s", r.Data)))[1])
		if !slices.ContainsFunc(artifacts, func(a control.Artifact) bool { return a.ID == id && a.Type == "image/png" }) {
			t.Errorf("%s is no screenshot", id)
		}
	}
	if got := d.request("GET", ws+"/file?run=r1&path=/report.md", ""); got != "# Three changes\n" {
		t.Errorf("report %q", got)
	}
	d.wait("without containers", func() bool { return d.boxes() == 0 })
}
