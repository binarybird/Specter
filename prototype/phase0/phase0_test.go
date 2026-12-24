package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The test binary doubles as a small MCP server.
func TestMain(m *testing.M) {
	if os.Getenv("PHASE0_FAKE_SERVER") == "1" {
		s := mcp.NewServer(&mcp.Implementation{Name: "fake", Version: "1"}, nil)
		type in struct {
			URL string `json:"url"`
		}
		mcp.AddTool(s, &mcp.Tool{Name: "look", Description: "Look at a page"}, func(_ context.Context, _ *mcp.CallToolRequest, a in) (*mcp.CallToolResult, any, error) {
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "saw " + a.URL + " key=" + os.Getenv("OTHER_KEY")}, &mcp.ImageContent{MIMEType: "image/png", Data: []byte("png")}}}, nil, nil
		})
		mcp.AddTool(s, &mcp.Tool{Name: "forbidden", Description: "Not in allow"}, func(context.Context, *mcp.CallToolRequest, in) (*mcp.CallToolResult, any, error) {
			return nil, nil, nil
		})
		if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Setenv("PHASE0_FAKE_SERVER", "1") // inherited by the servers that tests start
	os.Exit(m.Run())
}

// A team that has nothing to do with websites: the prototype must stay generic.
const libraryTeam = `
kind: ModelEndpoint
metadata: {name: ep}
spec: {provider: anthropic, models: [{name: m}]}
---
kind: SandboxProfile
metadata: {name: p}
spec: {image: x, network: {default: deny, allow: [{host: books.example, port: 443}]}}
---
kind: ToolServer
metadata: {name: books}
spec: {local: {profileRef: p}}
---
kind: RuleSet
metadata: {name: rules}
spec: {text: RULE-TEXT}
---
kind: Workspace
metadata: {name: ws}
spec:
  collections:
    - name: facts
      schema: {type: object, required: [fact, picture], properties: {fact: {type: string}, picture: {type: string, format: specter-artifact}}}
---
kind: Role
metadata: {name: finder}
spec: {description: Finds facts, prompt: {text: FINDER-PROMPT}, ruleSets: [rules], model: {endpointRef: ep, name: m}, tools: [{serverRef: books, allow: [look]}], budget: {turns: 10}}
---
kind: Role
metadata: {name: writer}
spec: {description: Writes, prompt: {text: WRITER-PROMPT}, ruleSets: [rules], model: {endpointRef: ep, name: m, effort: high}}
---
kind: Team
metadata: {name: library}
spec:
  entrypoint: writer
  runBudget: {tokens: 100000}
  parameters: [{name: topic}, {name: tone, default: plain}]
  members: [{name: a, roleRef: finder}, {name: b, roleRef: finder}, {name: writer, roleRef: writer}]
  groups: [{name: finders, members: [a, b]}]
  plan:
    - {name: find-a, assignee: a, input: "A {{run.input}} {{param.tone}}"}
    - {name: find-b, assignee: b, input: "B {{run.input}}"}
  workspaces: [{workspaceRef: ws, access: [{members: [finders], collections: append}, {members: [writer], collections: read, files: write}]}]
---
kind: TeamRun
metadata: {name: r}
spec: {teamRef: library, parameters: {topic: owls}, task: {input: {text: "about {{param.topic}}"}}}
`

// script answers each call from the number of turns so far in that conversation.
type script struct {
	mu    sync.Mutex
	calls []anthropic.MessageNewParams
	reply func(p anthropic.MessageNewParams, turn int) (stop string, blocks []map[string]any)
}

func (s *script) Call(_ context.Context, p anthropic.MessageNewParams) (*anthropic.Message, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p.Messages = append([]anthropic.MessageParam{}, p.Messages...)
	s.calls = append(s.calls, p)
	stop, blocks := s.reply(p, len(p.Messages)/2)
	raw, _ := json.Marshal(map[string]any{"id": "x", "type": "message", "role": "assistant", "model": "m", "stop_reason": stop, "content": blocks,
		"usage": map[string]any{"input_tokens": 100, "output_tokens": 10, "cache_read_input_tokens": 1000, "cache_creation_input_tokens": 50}})
	var m anthropic.Message
	return &m, json.Unmarshal(raw, &m)
}

func use(name string, in any) map[string]any {
	return map[string]any{"type": "tool_use", "id": "t-" + name, "name": name, "input": in}
}

func (s *script) sent(t *testing.T) string {
	b, err := json.Marshal(s.calls)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func setup(t *testing.T, yaml string, m Model) *Runner {
	t.Helper()
	f := filepath.Join(t.TempDir(), "spec.yaml")
	if err := os.WriteFile(f, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := loadSpec(f)
	if err != nil {
		t.Fatal(err)
	}
	exe, _ := os.Executable()
	return &Runner{spec: s, opts: Options{local: []string{exe}}, model: m, dir: filepath.Join(t.TempDir(), "run"), meter: &meter{max: 1e9}}
}

func finderOrWriter(p anthropic.MessageNewParams, turn int) (string, []map[string]any) {
	if strings.Contains(p.System[0].Text, "You are writer-0") {
		if turn == 0 {
			return "tool_use", []map[string]any{use("workspace_query", map[string]any{"collection": "facts"}), use("workspace_write", map[string]any{"path": "/report.md", "text": "done"})}
		}
		return "tool_use", []map[string]any{use("task_complete", map[string]any{"result": "wrote it"})}
	}
	switch turn {
	case 0:
		return "tool_use", []map[string]any{use("books__look", map[string]any{"url": "https://books.example/1"})}
	case 1:
		return "tool_use", []map[string]any{use("workspace_append", map[string]any{"collection": "facts", "record": map[string]any{"fact": "f", "picture": "a1"}})}
	}
	return "tool_use", []map[string]any{use("task_complete", map[string]any{"result": "found"})}
}

func TestTeamRunsPlanThenEntrypoint(t *testing.T) {
	t.Setenv("OTHER_KEY", "other-secret")
	m := &script{reply: finderOrWriter}
	r := setup(t, libraryTeam, m)
	sum, err := r.execute(context.Background(), "team", "c", "", nil)
	if err != nil || sum.Status != "Succeeded" {
		t.Fatalf("%v %+v", err, sum)
	}
	if len(sum.Tasks) != 3 || sum.Tasks[2].Agent != "writer-0" {
		t.Fatalf("tasks: %+v", sum.Tasks)
	}
	sent := m.sent(t)
	for _, want := range []string{"A about owls plain", "B about owls", "Result of find-a, from a-0", "saw https://books.example/1", "Image saved as artifact a", "cache_control"} {
		if !strings.Contains(sent, want) {
			t.Errorf("no request contains %q", want)
		}
	}
	if strings.Contains(sent, "other-secret") {
		t.Error("a tool server could read an API key")
	}
	if strings.Contains(sent, "books__forbidden") {
		t.Error("a tool outside allow was offered")
	}
	var recs map[string][]Record
	if err := readJSON(r.path("records.json"), &recs); err != nil || len(recs["facts"]) != 2 {
		t.Errorf("records: %v %v", err, recs)
	}
	if b, _ := os.ReadFile(r.path("files/report.md")); string(b) != "done" {
		t.Errorf("report: %q", b)
	}
	// 8 calls, each 100 in, 50 written, 1000 cached and 10 out.
	if u := sum.Usage; u.Calls != 8 || u.Tokens() != 8*160 || u.CacheRead != 8000 {
		t.Errorf("usage: %+v", u)
	}
	// Each conversation may only grow.
	last := map[string]string{}
	for _, c := range m.calls {
		b, _ := json.Marshal(c.Messages)
		k, now := c.System[0].Text, strings.TrimSuffix(string(b), "]")
		if !strings.HasPrefix(now, last[k]) {
			t.Error("an earlier message changed")
		}
		last[k] = now
	}
}

func TestSingleAgentGetsEverything(t *testing.T) {
	m := &script{reply: func(anthropic.MessageNewParams, int) (string, []map[string]any) {
		return "tool_use", []map[string]any{use("task_complete", map[string]any{"result": "ok"})}
	}}
	r := setup(t, libraryTeam, m)
	sum, err := r.execute(context.Background(), "single", "c", "other input", nil)
	if err != nil || sum.Status != "Succeeded" || len(sum.Tasks) != 1 {
		t.Fatalf("%v %+v", err, sum)
	}
	sent := m.sent(t)
	for _, want := range []string{"RULE-TEXT", "FINDER-PROMPT", "WRITER-PROMPT", "books__look", "workspace_append", "workspace_write", `"effort":"high"`, "other input"} {
		if !strings.Contains(sent, want) {
			t.Errorf("the baseline lacks %q", want)
		}
	}
	if n := strings.Count(sent, "FINDER-PROMPT"); n != 2 { // two finders are two parts
		t.Errorf("finder prompt appears %d times", n)
	}
}

func TestErrorsReachTheModelAndUnfinishedTasksFail(t *testing.T) {
	m := &script{reply: func(p anthropic.MessageNewParams, turn int) (string, []map[string]any) {
		if turn == 0 {
			return "tool_use", []map[string]any{
				use("books__look", map[string]any{"url": "https://elsewhere.example/"}),
				use("workspace_append", map[string]any{"collection": "facts", "record": map[string]any{"fact": "f", "picture": "a99"}}),
				use("workspace_write", map[string]any{"path": "/x", "text": ""})}
		}
		return "end_turn", []map[string]any{{"type": "text", "text": "I think I am finished"}}
	}}
	r := setup(t, libraryTeam, m)
	sum, err := r.execute(context.Background(), "team", "c", "", nil)
	if err != nil || sum.Status != "Failed" {
		t.Fatalf("%v %+v", err, sum)
	}
	sent := m.sent(t)
	for _, want := range []string{"NetworkDenied: elsewhere.example:443", "a99 is not an artifact ID", "ToolDenied", "The task is still open"} {
		if !strings.Contains(sent, want) {
			t.Errorf("no request contains %q", want)
		}
	}
	if e := sum.Tasks[2].Error; !strings.Contains(e, "dependency find-a failed") {
		t.Errorf("root: %q", e)
	}
}

func TestLimitsStopWork(t *testing.T) {
	forever := func(anthropic.MessageNewParams, int) (string, []map[string]any) {
		return "tool_use", []map[string]any{use("workspace_query", map[string]any{"collection": "facts"})}
	}
	r := setup(t, strings.Replace(libraryTeam, "tokens: 100000", "tokens: 1600", 1), &script{reply: forever})
	sum, _ := r.execute(context.Background(), "single", "c", "", nil)
	if sum.Usage.Calls != 10 || !strings.Contains(sum.Tasks[0].Error, "BudgetExceeded") {
		t.Errorf("run budget: %+v", sum)
	}
	m := &script{reply: forever}
	r = setup(t, libraryTeam, m)
	sum, _ = r.execute(context.Background(), "team", "c", "", nil)
	if sum.Tasks[0].Usage.Calls != 10 || !strings.Contains(sum.Tasks[0].Error, "turns") || !strings.Contains(m.sent(t), "over 80% of the budget") {
		t.Errorf("turn limit: %+v", sum.Tasks[0])
	}
	r = setup(t, libraryTeam, &script{reply: forever})
	r.meter.max = 400
	sum, _ = r.execute(context.Background(), "single", "c", "", nil)
	if sum.Usage.Calls != 3 || !strings.Contains(sum.Tasks[0].Error, "-max-tokens") {
		t.Errorf("token limit: %+v", sum)
	}
	r = setup(t, libraryTeam, &script{reply: forever})
	r.meter.maxCached = 2500 // each scripted call reads 1000
	sum, _ = r.execute(context.Background(), "single", "c", "", nil)
	if sum.Usage.Calls != 3 || !strings.Contains(sum.Tasks[0].Error, "-max-cached-tokens") {
		t.Errorf("cached token limit: %+v", sum)
	}
}

func TestOtherEndpointsGetOnlyTheirOwnKey(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	t.Setenv("ANTHROPIC_API_KEY", "anthropic-secret")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "anthropic-secret")
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "X-Other: anthropic-secret")
	t.Setenv("ANTHROPIC_BASE_URL", "http://127.0.0.1:1")
	t.Setenv("OTHER_KEY", "other-secret")
	f := filepath.Join(t.TempDir(), "ep.yaml")
	os.WriteFile(f, []byte("kind: ModelEndpoint\nmetadata: {name: o}\nspec: {provider: anthropic, url: "+srv.URL+", models: [{name: other-model}]}"), 0o644)
	r := setup(t, libraryTeam, nil)
	if err := r.spec.useEndpoint(f); err != nil {
		t.Fatal(err)
	}
	r.spec.useEffort("low")
	url, err := r.spec.url()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := newModel(url, ""); err == nil {
		t.Error("another address was accepted without a key of its own")
	}
	m, err := newModel(url, "OTHER_KEY")
	if err != nil {
		t.Fatal(err)
	}
	j := r.spec.single(Workspace{}, "x")
	if j.model != "other-model" || j.effort != "low" {
		t.Errorf("job uses %s at %s", j.model, j.effort)
	}
	m.Call(context.Background(), anthropic.MessageNewParams{Model: "x", MaxTokens: 1})
	if got.Get("Authorization") != "Bearer other-secret" || strings.Contains(fmt.Sprint(got), "anthropic-secret") {
		t.Errorf("headers: %v", got)
	}
}

func TestWorkLogAndGuardedFields(t *testing.T) {
	y := strings.Replace(libraryTeam, "- name: facts\n", "- name: facts\n      guarded: [picture]\n", 1)
	y = strings.Replace(y, "collections: append}", "collections: append, files: read, workLog: claim}", 1)
	y = strings.Replace(y, "required: [fact, picture]", "required: [fact]", 1)
	src := t.TempDir()
	os.WriteFile(filepath.Join(src, "one.txt"), []byte("first\nsecond\nthird\n"), 0o644)
	reply := func(p anthropic.MessageNewParams, turn int) (string, []map[string]any) {
		if strings.Contains(p.System[0].Text, "You are writer-0") || turn == 2 {
			return "tool_use", []map[string]any{use("task_complete", map[string]any{"result": "ok"})}
		}
		if turn == 1 {
			return "tool_use", []map[string]any{use("work_done", map[string]any{"items": []string{"/one.txt"}, "result": "fine"})}
		}
		return "tool_use", []map[string]any{
			use("work_claim", map[string]any{"items": []string{" /One.txt"}}),
			use("workspace_read", map[string]any{"path": "/one.txt", "from": 2, "to": 2}),
			use("workspace_search", map[string]any{"pattern": "^th"}),
			use("workspace_append", map[string]any{"collection": "facts", "record": map[string]any{"fact": "f", "picture": "a1"}})}
	}
	m := &script{reply: reply}
	r := setup(t, y, m)
	r.files = src
	sum, err := r.execute(context.Background(), "team", "c", "", nil)
	if err != nil || sum.Status != "Succeeded" {
		t.Fatalf("%v %+v", err, sum)
	}
	sent := m.sent(t)
	for _, want := range []string{"/one.txt: claimed by you", "you do not hold a claim", "FieldGuarded", `2\tsecond\n`, "/one.txt:3: third"} {
		if !strings.Contains(sent, want) {
			t.Errorf("no request contains %q", want)
		}
	}
	if w := r.store.work["/one.txt"]; w == nil || w.State != "done" {
		t.Errorf("work log: %+v", w)
	}
	m = &script{reply: reply}
	r = setup(t, y, m)
	if sum, err = r.execute(context.Background(), "team-nolog", "c", "", nil); err != nil || sum.Status != "Succeeded" {
		t.Fatalf("%v %+v", err, sum)
	}
	if strings.Contains(m.sent(t), "The team shares a work log") || r.spec.Teams["library"].Workspaces[0].Access[0].WorkLog != "" {
		t.Error("team-nolog still has the work log")
	}
}

func TestClaimsAreExclusiveAndFreedWithTheTask(t *testing.T) {
	s, err := newStore(t.TempDir(), Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	won := make(chan string, 20)
	for i := range 20 {
		wg.Go(func() {
			task := fmt.Sprint("t", i)
			if strings.Contains(s.claim("a", task, []string{"x"}), "by you") {
				won <- task
			}
		})
	}
	wg.Wait()
	if len(won) != 1 {
		t.Fatalf("%d tasks hold one item", len(won))
	}
	s.release(<-won)
	if !strings.Contains(s.claim("b", "other", []string{"x"}), "by you") {
		t.Error("the claim outlived its task")
	}
}

func TestWorkspacePathsStayInside(t *testing.T) {
	s, err := newStore(t.TempDir(), Workspace{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../x", "/../x", "a/../../x", "", "/"} {
		if s.write(p, "x") == nil {
			t.Errorf("%q was accepted", p)
		}
	}
}

func TestSheetIsBlindAndScores(t *testing.T) {
	runs, out := t.TempDir(), t.TempDir()
	for _, mode := range []string{"team", "single"} {
		m := &script{reply: finderOrWriter}
		if mode == "single" {
			m.reply = func(p anthropic.MessageNewParams, turn int) (string, []map[string]any) {
				p.System = []anthropic.TextBlockParam{{}}
				return finderOrWriter(p, turn)
			}
		}
		r := setup(t, libraryTeam, m)
		r.dir = filepath.Join(runs, "case1", mode)
		if sum, err := r.execute(context.Background(), mode, "case1", "", nil); err != nil || sum.Status != "Succeeded" {
			t.Fatal(err, sum)
		}
	}
	if err := makeSheet(runs, "facts", []string{"fact=nothing"}, out); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(out, "sheet.csv")
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "team") || strings.Contains(string(b), "single") || !strings.Contains(string(b), "images/001-picture.png") {
		t.Fatalf("sheet: %s", b)
	}
	rows, _ := csv.NewReader(strings.NewReader(string(b))).ReadAll()
	if len(rows) != 4 {
		t.Fatalf("%d rows", len(rows))
	}
	for _, r := range rows[1:] {
		r[len(r)-2], r[len(r)-1] = "y", "1, 2"
	}
	f, _ := os.Create(path)
	csv.NewWriter(f).WriteAll(rows)
	f.Close()
	res, err := scoreSheet(out)
	if err != nil {
		t.Fatal(err)
	}
	if g := res["team"]; g.Items != 2 || g.Agreed != 2 || len(g.Known) != 2 {
		t.Errorf("team: %+v", g)
	}
	if g := res["single"]; g.Items != 1 || len(g.Known) != 2 {
		t.Errorf("single: %+v", g)
	}
	if makeSheet(runs, "facts", nil, out) == nil {
		t.Error("a filled-in sheet was overwritten")
	}
}
