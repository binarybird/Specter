package ui

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"specter/api"
)

func object(kind, name string) api.Event {
	return api.Event{Type: api.EventChanged, Object: &api.ObjectRef{UID: kind + name, Project: "default", Kind: kind, Name: name, Revision: 2}}
}

func TestWorkspace(t *testing.T) {
	w := newWorld(t)
	w.first["/v1/watch"] = []any{object("Workspace", "code"), object("Role", "coder")}
	at := time.Now().Add(-time.Hour)
	base := "/v1/projects/default/workspaces/code"
	w.get[base] = func(*http.Request) any {
		return api.Object{Kind: "Workspace", Metadata: api.Metadata{Name: "code"}, Spec: json.RawMessage(`{"files":{},"collections":[{"name":"findings"},{"name":"notes"}]}`)}
	}
	w.get[base+"/files"] = items(api.File{Path: "api/limit.go", Size: 2300}, api.File{Path: "README.md", Size: 10})
	w.get[base+"/file"] = func(r *http.Request) any { return "content of " + r.URL.Query().Get("path") }
	w.get[base+"/history"] = items(api.Commit{Commit: "abcdef0123456789", Author: "r1/coder-0", Time: at, Message: "Add a limiter\n\nWith tests."}, api.Commit{Commit: "1111111111111111", Author: "local", Time: at, Message: "Start"})
	w.get[base+"/diff"] = func(r *http.Request) any {
		return api.Diff{Text: "+limit := 10 // " + r.URL.Query().Get("from")[:4] + " " + r.URL.Query().Get("to"), More: true}
	}
	w.get[base+"/records"] = func(r *http.Request) any {
		return api.Page[api.Record]{Items: []api.Record{{ID: "r1", Revision: 1, Author: "r1/coder-0", UpdatedAt: at, Data: json.RawMessage(`{"in":"` + r.URL.Query().Get("collection") + `"}`)}}}
	}
	w.get[base+"/artifacts"] = items(api.Artifact{ID: "a7", Name: "report.pdf", Type: "application/pdf", Size: 4_200_000, Author: "r1/coder-0", CreatedAt: at})
	w.get[base+"/work"] = items(api.WorkItem{Name: "page /home", State: "done", Holder: "r1/coder-0", Result: "fine", ClaimedAt: at})
	w.get[base+"/usage"] = func(*http.Request) any { return api.Usage{Files: 5000, MaxFiles: 50 << 20, Commits: 3, Records: 1} }
	x := w.console("", 120, 30)
	x.enter(":workspaces")
	x.shows("code")
	x.press("enter")
	x.shows("files", "history", "records in findings", "records in notes", "artifacts", "work", "size")
	for _, part := range []struct{ name, row, inside string }{
		{"files", "api/limit.go", "content of api/limit.go"}, {"history", "Add a limiter", "+limit := 10 // 1111 abcdef0123456789"}, {"findings", "r1", `"in": "findings"`},
		{"artifacts", "report.pdf", "specter workspace artifact code a7"}, {"work", "page /home", "fine"}, {"size", "3", ""},
	} {
		x.enter("/" + part.name)
		x.press("enter")
		x.shows(part.row)
		if part.inside != "" {
			x.press("enter")
			x.shows(part.inside)
			x.press("esc")
		}
		x.press("esc", "esc")
		x.shows("records in notes")
	}
}

func TestToolsAndSecrets(t *testing.T) {
	w := newWorld(t)
	w.first["/v1/watch"] = []any{object("ToolServer", "browser"), object("Secret", "model-keys")}
	w.get["/v1/projects/default/toolservers/browser/tools"] = items(api.ToolState{Name: "open_page", Effect: "external", State: "Changed", Description: "Opens a page", Waiting: "Opens\u202e any page"})
	w.get["/v1/projects/default/secrets/model-keys"] = func(*http.Request) any {
		return api.Object{Status: json.RawMessage(`{"keys":{"kimi":true,"other":false},"usedBy":["ModelProvider kimi"],"conditions":[{"type":"Ready","status":false,"reason":"KeyMissing"}]}`)}
	}
	x := w.console("", 120, 30)
	x.enter(":tools")
	x.shows("browser")
	x.press("enter")
	x.shows("open_page", "Changed", "Opens any page", "specter tools accept browser open_page")
	x.enter(":secrets")
	x.shows("model-keys")
	x.press("enter")
	x.shows("kimi", "set", "missing", "ModelProvider kimi", "KeyMissing", "specter secret set model-keys KEY")
	for path := range w.asked {
		if strings.Contains(path, "check") {
			t.Errorf("it asked for %s", path)
		}
	}
}

func TestUsageAndAudit(t *testing.T) {
	w := threeRuns(t)
	n, query := 3, ""
	w.get["/v1/projects/default/audit"] = func(r *http.Request) any {
		p := api.Page[api.AuditEntry]{}
		after := 0
		fmt.Sscan(r.URL.Query().Get("after"), &after)
		query = r.URL.RawQuery
		for i := after + 1; i <= min(after+2, n); i++ { // two a page
			p.Items = append(p.Items, api.AuditEntry{ID: fmt.Sprint("e", i), Sequence: int64(i), Time: time.Now(), Actor: api.Actor{Kind: "user", Name: "local"}, Action: fmt.Sprint("run.step", i), Outcome: "succeeded", Target: api.Target{Kind: "TeamRun", Name: "add-limiter"}})
		}
		p.More = after+2 < n
		return p
	}
	x := w.console("", 180, 30)
	x.shows("add-limiter")
	x.enter(":usage")
	x.shows("412k", "1.0M", "WORKING")
	x.enter(":audit add-limiter")
	x.shows("run.step3", "run.step1")
	if s := x.screen(); strings.Index(s, "run.step3") > strings.Index(s, "run.step1") || !strings.Contains(query, "run=add-limiter") || strings.Contains(query, "since") {
		t.Errorf("%s\n%s", query, s)
	}
	w.set(func() { n = 4 })
	x.press("r")
	x.shows("run.step4")
	x.press("g", "enter")
	x.shows(`"action": "run.step4"`)
	x.enter(":audit")
	x.until("asks for the last day", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return strings.Contains(query, "since=24h") })
}

// What agents have written is at first seen only by their run.
func TestWorkspaceOfARun(t *testing.T) {
	w := oneRun(t)
	w.first[runPath+"/watch"] = []any{limiter(func(r *api.Run) {
		r.Status.Activity = []api.Activity{{Agent: "add-limiter/coder-0", Workspace: "code", Commits: 2}, {Agent: "add-limiter/lead-0", Workspace: "code", Records: 1}, {Agent: "add-limiter/lead-0", Workspace: "notes", Records: 3}}
	})}
	base := "/v1/projects/default/workspaces/code"
	var mu sync.Mutex
	var without []string
	seen := func(answer any) func(*http.Request) any {
		return func(r *http.Request) any {
			mu.Lock()
			defer mu.Unlock()
			if r.URL.Query().Get("run") != "add-limiter" {
				without = append(without, r.URL.String())
			}
			return answer
		}
	}
	w.get[base] = func(*http.Request) any {
		return api.Object{Spec: json.RawMessage(`{"collections":[{"name":"findings"}]}`)}
	}
	w.get[base+"/files"] = seen(api.Page[api.File]{Items: []api.File{{Path: "limit.go"}}})
	w.get[base+"/file"] = seen("the code")
	w.get[base+"/history"] = seen(api.Page[api.Commit]{Items: []api.Commit{{Commit: "aaaa", Message: "Write it"}, {Commit: "bbbb", Message: "Start"}}})
	w.get[base+"/diff"] = seen(api.Diff{Text: "+the change"})
	w.get[base+"/records"] = seen(api.Page[api.Record]{Items: []api.Record{{ID: "r1", Data: json.RawMessage(`{}`)}}})
	w.get[base+"/artifacts"] = seen(api.Page[api.Artifact]{Items: []api.Artifact{{ID: "a1"}}})
	w.get[base+"/work"] = seen(api.Page[api.WorkItem]{Items: []api.WorkItem{{Name: "w1"}}})
	x := w.console("", 130, 40)
	x.shows("add-limiter")
	x.press("enter")
	x.shows("WORKSPACES", "2 commits, 1 record", "3 records")
	x.enter("/commits")
	x.press("enter")
	for _, part := range [][2]string{{"changes", "+the change"}, {"sees", "limit.go"}, {"history", "Write it"}, {"findings", "r1"}, {"artifacts", "a1"}, {"work", "w1"}} {
		x.shows("records in findings")
		x.enter("/" + part[0])
		x.press("enter")
		x.shows(part[1])
		switch part[0] {
		case "sees":
			x.press("enter")
			x.shows("the code")
			x.press("esc")
		case "history":
			x.press("enter")
			x.shows("+the change")
			x.press("esc", "j", "enter")
			x.shows("nothing to compare it with")
			x.press("esc")
		}
		x.press("esc", "esc")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(without) > 0 {
		t.Errorf("asked without the run: %q", without)
	}
}

func TestFilesOfAnyKind(t *testing.T) {
	w := threeRuns(t)
	w.first["/v1/watch"] = append(w.first["/v1/watch"], object("Workspace", "code"))
	base := "/v1/projects/default/workspaces/code"
	w.get[base] = func(*http.Request) any { return api.Object{Spec: json.RawMessage(`{}`)} }
	w.get[base+"/files"] = items(api.File{Path: "big.txt"}, api.File{Path: "logo.png"}, api.File{Path: "trick\x1b[2J.txt"})
	w.raw[base+"/file"] = func(r *http.Request) string {
		switch r.URL.Query().Get("path") {
		case "big.txt":
			return strings.Repeat("0123456789abcde\n", 1<<17) // 2 MiB
		case "logo.png":
			return "\x89PNG\x00\x01"
		}
		return "a\x1b]52;c;ZXZpbA==\x07b"
	}
	x := w.console("", 100, 20)
	x.enter(":workspaces")
	x.shows("code")
	x.press("enter")
	x.shows("artifacts")
	x.press("enter")
	x.shows("big.txt", "trick[2J.txt")
	x.press("enter")
	x.shows("0123456789abcde")
	x.press("G")
	x.shows("This is the first MiB")
	x.press("esc", "j", "enter")
	x.shows("This is not a text", "specter workspace cat code logo.png --project default > FILE")
	x.press("esc", "j", "enter")
	x.shows("a]52;c;ZXZpbA==b")
}
