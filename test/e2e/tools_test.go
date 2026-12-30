package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/testmcp/image"
	"specter.dev/specter/internal/testmcp/server"
)

func sum(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

// forms are the three keys that ordersTeam derives from a password.
func forms(password string) (address, basic, config string) {
	quoted := func(s string) string {
		var b strings.Builder
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(false)
		e.Encode(s)
		return strings.TrimSpace(b.String())
	}
	escape := func(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }
	return "postgres://" + escape("o'reilly") + ":" + escape(password) + "@db.internal/orders",
		"Basic " + base64.StdEncoding.EncodeToString([]byte("o'reilly:"+password)),
		`{"user": ` + quoted("o'reilly") + `, "password": ` + quoted(password) + `}`
}

// boxes tells how many containers of a daemon exist.
func (d *daemon) boxes() int {
	d.Helper()
	owner := sha256.Sum256([]byte("containers of " + d.token))
	return image.Count(d.T, "dev.specter.owner="+hex.EncodeToString(owner[:8]))
}

func containers(t *testing.T) string { return "--containers=" + image.Runtime(t) }

// A13 with tool servers.
func TestA13ToolServers(t *testing.T) {
	t.Parallel()
	const before, after = `p@ss/w"ö rd:1`, `n%w&<p>\ass?2`
	runtime, box := containers(t), image.Load(t)
	outside := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(r *http.Request) *sdk.Server {
		got := r.Header.Get("X-Login")
		s := sdk.NewServer(&sdk.Implementation{Name: "outside"}, nil)
		s.AddTool(&sdk.Tool{Name: "header", InputSchema: json.RawMessage(`{"type":"object"}`)}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "got " + got + " " + sum(got)}}}, nil
		})
		return s
	}, nil))
	defer outside.Close()

	s := serveModel(t, "")
	changed, waits := make(chan struct{}), make(chan struct{})
	s.reply = func(_ string, r model.Request) model.Message {
		ask := func(id, name, text string) model.ToolCall {
			return model.ToolCall{ID: id, Name: name, Args: fmt.Sprintf(`{"text":%q}`, text)}
		}
		round := func(n string) model.Message {
			return model.Message{ToolCalls: []model.ToolCall{ask(n+"1", "inside__read", "$URL"), ask(n+"2", "inside__hash", "$URL"), ask(n+"3", "inside__read", "/run/orders/config.json"),
				ask(n+"4", "inside__hash", "/run/orders/config.json"), {ID: n + "5", Name: "outside__header", Args: "{}"}}}
		}
		switch len(r.Messages) {
		case 1:
			return round("a")
		case 3: // this call began before the change, so the next one is the first to know
			close(waits)
			<-changed
			return model.Message{ToolCalls: []model.ToolCall{{ID: "b", Name: "contacts", Args: "{}"}}}
		case 5:
			return round("c")
		}
		return model.Message{ToolCalls: []model.ToolCall{{ID: "d", Name: "task_complete", Args: `{"text":"Done."}`}}}
	}
	data := t.TempDir()
	d := specterd(t, data, "", runtime)
	team := ordersTeam(s)
	team = team[:strings.Index(team, "---\n")] + `---
apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: local}
` + s.endpoint("openai-compatible", "  models: [{name: m, contextWindow: 100000}]\n") + `---
apiVersion: specter/v1alpha1
kind: SandboxProfile
metadata: {name: box}
spec:
  image: ` + box + `
  resources: {cpu: 1, memory: 128Mi, disk: 16Mi, pids: 40}
  network: {default: deny}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: inside}
spec:
  local:
    profileRef: box
    command: [/testmcp]
    secrets:
      - {secretRef: {name: orders-db, key: url}, exposeAs: {env: URL}}
      - {secretRef: {name: orders-db, key: config}, exposeAs: {file: /run/orders/config.json}}
  tools: [{name: read, effect: read}, {name: hash, effect: read}]
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: outside}
spec: {remote: {url: "` + outside.URL + `", auth: {headers: [{name: X-Login, secretRef: {name: orders-db, key: basicAuth}}]}}}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: user}
spec:
  description: Uses tools.
  prompt: {text: Use them.}
  model: {endpointRef: local, name: m}
  tools: [{serverRef: inside, allow: [read, hash]}, {serverRef: outside, allow: ["*"]}]
---
apiVersion: specter/v1alpha1
kind: Team
metadata: {name: orders}
spec: {entrypoint: user, members: [{name: user, roleRef: user}]}
`
	d.apply(team)
	d.set("orders-db", "password", before)
	d.applyRun(team, "orders")
	select {
	case <-waits:
	case <-time.After(30 * time.Second):
		t.Fatal(d.request("GET", r1, ""))
	}
	d.set("orders-db", "password", after)
	close(changed)
	d.ended()

	results := map[string]string{}
	for _, v := range d.transcripts("user-0") {
		for _, m := range v.Turns {
			for _, r := range m.ToolResults {
				results[r.CallID] = r.Error + r.Text
			}
		}
	}
	for round, password := range map[string]string{"a": before, "c": after} {
		address, basic, config := forms(password)
		for id, want := range map[string]string{"1": "[secret:orders-db]", "2": sum(address), "3": "[secret:orders-db]", "4": sum(config), "5": sum(basic)} {
			got := results[round+id]
			if !strings.Contains(got, want) {
				t.Errorf("%s%s: %q, want %q", round, id, got, want)
			}
		}
		if !strings.Contains(results[round+"5"], "got [secret:orders-db] ") {
			t.Errorf("%q", results[round+"5"])
		}
	}
	d.wait("without containers", func() bool { return d.boxes() == 0 })
	d.stop()
	nowhere(t, data, d, before, after)
}

// Whenever specterd is killed, a tool that changes something is never called
// twice for one call, and every call that began has an outcome.
func TestToolsKillAnywhere(t *testing.T) {
	t.Parallel()
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, 0))
	slots := make(chan struct{}, 4) // each has a PostgreSQL of its own
	var more []string
	var box string
	if os.Getenv("SPECTER_TEST_CONTAINERS") != "" {
		more, box = []string{containers(t)}, image.Load(t)
	}
	t.Run("all", func(t *testing.T) { // so that the image stays until all have ended
		for i := range 10 {
			moment := time.Duration(random.Int64N(int64(2500 * time.Millisecond)))
			t.Run(fmt.Sprintf("%d at %s", i, moment.Round(time.Millisecond)), func(t *testing.T) {
				t.Parallel()
				slots <- struct{}{}
				defer func() { <-slots }()
				killDuringTools(t, moment, box, more)
			})
		}
	})
}

func killDuringTools(t *testing.T, moment time.Duration, box string, more []string) {
	var mu sync.Mutex
	writes := map[string]int{}
	outside := &server.Server{Before: func(tool string, a server.Args) {
		if tool == "write" {
			mu.Lock()
			writes[a.Text]++
			mu.Unlock()
		}
		time.Sleep(60 * time.Millisecond) // so that many crashes come during a call
	}}
	h := httptest.NewServer(outside.Handler())
	defer h.Close()
	s := serveModel(t, "")
	s.reply = func(_ string, r model.Request) model.Message {
		n := 0
		for _, m := range r.Messages {
			if m.Role == "assistant" {
				n++
			}
		}
		who := "one"
		if strings.Contains(r.System, "r1/user-1") {
			who = "two"
		}
		id := fmt.Sprintf("%s-%d", who, n)
		if n == 8 {
			return model.Message{ToolCalls: []model.ToolCall{{ID: id, Name: "task_complete", Args: `{"text":"Done."}`}}}
		}
		read := "outside__say"
		if box != "" {
			read = "inside__wait"
		}
		return model.Message{ToolCalls: []model.ToolCall{
			{ID: id, Name: "outside__write", Args: fmt.Sprintf(`{"text":%q}`, id)},
			{ID: id + "r", Name: read, Args: `{"text":"x","n":60}`}}}
	}
	team := `apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: local}
` + s.endpoint("openai-compatible", "  models: [{name: m, contextWindow: 100000}]\n") + `---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: outside}
spec: {remote: {url: "` + h.URL + `"}, tools: [{name: say, effect: read}, {name: write, effect: write}]}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: user}
spec:
  description: Uses tools.
  prompt: {text: Use them.}
  model: {endpointRef: local, name: m}
  tools: [{serverRef: outside, allow: [say, write]}INSIDE]
---
apiVersion: specter/v1alpha1
kind: Team
metadata: {name: tools}
spec:
  members: [{name: user, roleRef: user, count: 2}]
  plan: [{name: a, assignee: user, input: A}, {name: b, assignee: user, input: B}]
`
	inside := ""
	if box != "" {
		inside = ", {serverRef: inside, allow: [wait]}"
		team += `---
apiVersion: specter/v1alpha1
kind: SandboxProfile
metadata: {name: box}
spec:
  image: ` + box + `
  resources: {cpu: 1, memory: 128Mi, disk: 16Mi, pids: 40}
  network: {default: deny}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: inside}
spec: {local: {profileRef: box, command: [/testmcp]}, tools: [{name: wait, effect: read}]}
`
	}
	team = strings.Replace(team, "INSIDE", inside, 1)
	data := t.TempDir()
	d := specterd(t, data, "", more...)
	d.applyRun(team, "tools")
	time.Sleep(moment)
	d.cmd.Process.Kill()
	d.cmd.Wait()
	d = d.again(data)
	defer d.stop()
	d.ended()
	if p := fetch[run](d, r1).Status.Phase; p != "Succeeded" {
		t.Error(p)
	}

	mu.Lock()
	defer mu.Unlock()
	for id, n := range writes {
		if n != 1 {
			t.Errorf("%s was written %d times", id, n)
		}
	}
	started, finished := map[string]string{}, map[string][]string{}
	for _, e := range d.entries() {
		switch key := e.Context.Task + " " + e.Context.ToolCall; e.Action {
		case "tool.started":
			started[key] = e.Target.Name
		case "tool.finished":
			finished[key] = append(finished[key], e.Outcome)
		}
	}
	if len(started) == 0 {
		t.Errorf("%d calls started", len(started))
	}
	unknown := 0
	for key, tool := range started {
		if len(finished[key]) != 1 {
			t.Errorf("%s of %s has the outcomes %v", key, tool, finished[key])
		} else if finished[key][0] == "unknown" {
			unknown++
		}
	}
	if len(writes) < 16-unknown {
		t.Errorf("%d writes and %d unknown outcomes", len(writes), unknown)
	}
	if box != "" {
		d.wait("without containers", func() bool { return d.boxes() == 0 })
	}
}
