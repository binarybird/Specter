package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/anthropics/anthropic-sdk-go/v2"
)

// Runs the UX example from the spec in a real browser, with a scripted model.
//
//	PHASE0_BROWSER="npx -y @playwright/mcp@latest" go test -run Browser -v
func TestUXExampleInRealBrowser(t *testing.T) {
	command := os.Getenv("PHASE0_BROWSER")
	if command == "" {
		t.Skip("set PHASE0_BROWSER to the command that starts the Playwright MCP server")
	}
	site := httptest.NewServer(http.FileServer(http.Dir("trial/site")))
	defer site.Close()
	spec, err := os.ReadFile("../../docs/spec/examples/ux-review-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	art := regexp.MustCompile(`saved as artifact (a\d+)`)
	one := func(name string, in any) (string, []map[string]any) {
		return "tool_use", []map[string]any{use(name, in)}
	}
	m := &script{reply: func(p anthropic.MessageNewParams, turn int) (string, []map[string]any) {
		who, _, _ := strings.Cut(strings.TrimPrefix(p.System[0].Text, "You are "), ",")
		b, _ := json.Marshal(p.Messages)
		browser := "desktop-browser__"
		if who == "mobile-0" {
			browser = "mobile-browser__"
		}
		if who == "lead-0" {
			if turn == 0 {
				return one("workspace_write", map[string]any{"path": "/report.md", "text": "report"})
			}
			return one("task_complete", map[string]any{"result": "ok"})
		}
		switch turn {
		case 0:
			return one(browser+"browser_navigate", map[string]any{"url": site.URL})
		case 1:
			return one(browser+"browser_take_screenshot", map[string]any{"type": "png"})
		case 2:
			if who == "checker-0" {
				return one("workspace_record_update", map[string]any{"collection": "observations", "id": "r1", "changes": map[string]any{"confirmed": true}})
			}
			return one("workspace_append", map[string]any{"collection": "observations", "record": map[string]any{"page": "/", "goal": "g", "observed": "o", "impact": "i", "severity": "low", "screenshot": art.FindStringSubmatch(string(b) + " saved as artifact a0")[1]}})
		case 3:
			return one(browser+"browser_navigate", map[string]any{"url": "https://example.org"})
		case 4:
			return one(browser+"browser_press_key", map[string]any{"key": "Tab"})
		case 5:
			return one(browser+"browser_snapshot", map[string]any{})
		}
		return one("task_complete", map[string]any{"result": "ok"})
	}}
	r := setup(t, string(spec), m)
	r.dir = "testdata/last-browser-run"
	os.RemoveAll(r.dir)
	r.opts = Options{local: strings.Fields(command), allow: []string{strings.TrimPrefix(site.URL, "http://")}}
	sum, err := r.execute(context.Background(), "team", "ux", "", map[string]string{"siteUrl": site.URL})
	if err != nil || sum.Status != "Succeeded" {
		t.Fatalf("%v %+v", err, sum)
	}
	log, _ := os.ReadFile(r.path("events.jsonl"))
	for want, n := range map[string]int{"NetworkDenied: example.org:443": 4, "Synergy, delivered.": 4, "Image saved as artifact": 4} {
		if got := strings.Count(string(log), want); got < n {
			t.Errorf("%q appears %d times, want at least %d", want, got, n)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(string(log)), "\n") {
		var e struct {
			Agent, Tool, Result string
			Error               any
		}
		json.Unmarshal([]byte(line), &e)
		if e.Error == true && !strings.Contains(e.Result, "NetworkDenied") {
			t.Errorf("%s %s: %s", e.Agent, e.Tool, e.Result)
		}
	}
}
