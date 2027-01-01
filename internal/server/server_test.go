package server

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"specter/internal/apitest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/audit"
	"specter/internal/control"
	"specter/internal/db/dbtest"
	"specter/internal/spec"
)

func TestMain(m *testing.M) {
	code := dbtest.Main(m)
	// After all tests, each operation was used with success and with an error.
	if only := flag.Lookup("test.run").Value.String() + flag.Lookup("test.skip").Value.String(); code == 0 && only == "" {
		if all := apitest.Untried(); len(all) != 0 {
			fmt.Println("no test uses these operations of the API:", strings.Join(all, ", "))
			code = 1
		}
	}
	os.Exit(code)
}

type rig struct {
	*testing.T
	url     string
	control *control.Control
	pool    *pgxpool.Pool
	data    string
	log     bytes.Buffer
	woken   atomic.Int32
	server  *server

	ref  control.AgentRef // the lead and its conversation, after full
	conv string
}

func start(t *testing.T) *rig {
	t.Helper()
	pool := dbtest.New(t)
	data := t.TempDir()
	r := &rig{T: t, control: control.New(pool, data), pool: pool, data: data}
	h := New(r.control, "secret-token", func() { r.woken.Add(1) }, slog.New(slog.NewTextHandler(&r.log, nil)), nil)
	s := apitest.Server(t, h)
	r.server = h.server
	r.url = s.URL
	return r
}

type reply struct {
	code int
	body string
}

func (r *rig) do(method, path, key, body string, headers ...string) reply {
	r.Helper()
	req, _ := http.NewRequest(method, r.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer secret-token")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, string(b)}
}

func (r *rig) want(got reply, code int, parts ...string) {
	r.Helper()
	if got.code != code {
		r.Fatalf("status %d, want %d: %s", got.code, code, got.body)
	}
	for _, p := range parts {
		if !strings.Contains(got.body, p) {
			r.Errorf("%s lacks %s", got.body, p)
		}
	}
}

func applyBody(t *testing.T, replace ...string) string {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/one-agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(b) + "---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: solo, task: {input: {text: Say hello}}}\n"
	objs, problems := spec.Decode("x", strings.NewReader(text))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	out, _ := json.Marshal(map[string]any{"objects": objs})
	return strings.NewReplacer(replace...).Replace(string(out))
}

func TestAuth(t *testing.T) {
	r := start(t)
	r.want(r.do("POST", "/v1/apply", "1", applyBody(t)), 200)
	var bodies []string
	for _, path := range []string{"/v1/projects/default/roles/writer", "/v1/projects/default/roles/nobody", "/v1/nonsense"} {
		for _, token := range []string{"", "Bearer wrong", "Bearer ", "secret-token"} {
			got := r.do("GET", path, "", "", "Authorization", token)
			r.want(got, 401, `"Unauthenticated"`)
			var e map[string]any
			json.Unmarshal([]byte(got.body), &e)
			delete(e, "request")
			b, _ := json.Marshal(e)
			bodies = append(bodies, string(b))
		}
	}
	for _, b := range bodies {
		if b != bodies[0] {
			t.Errorf("replies differ: %s, %s", b, bodies[0])
		}
	}
}

func TestErrorShape(t *testing.T) {
	r := start(t)
	got := r.do("POST", "/v1/apply", "1", applyBody(t, `"prompt"`, `"promt"`))
	r.want(got, 422)
	var e struct {
		Code, Message, Request, Retry string
		Fields                        []spec.Problem
	}
	json.Unmarshal([]byte(got.body), &e)
	if e.Code != "ValidationFailed" || e.Retry != "no" || !strings.HasPrefix(e.Request, "req-") || len(e.Fields) == 0 || e.Fields[0].Field != "spec.promt" {
		t.Errorf("error %+v", e)
	}
	r.want(r.do("GET", "/v1/projects/default/roles/nobody", "", ""), 404, `"NotFound"`)
	r.want(r.do("GET", "/v1/projects/default/potatoes", "", ""), 404, `"NotFound"`)
	r.want(r.do("GET", "/v1/projects/default/roles/a/b/c", "", ""), 404, `"NotFound"`, "older than the program")
	r.want(r.do("POST", "/v1/apply", "2", "{"), 400, `"InvalidRequest"`)
	r.want(r.do("POST", "/v1/apply", "3", `{"objects": [], "dryrun": true}`), 400, `"InvalidRequest"`)
	r.want(r.do("POST", "/v1/apply", "4", `{"objects": []}`), 400, `"InvalidRequest"`)
	r.want(r.do("POST", "/v1/apply", "5", strings.Repeat(" ", 11<<20)), 400, `"InvalidRequest"`)
}

func TestMissingKey(t *testing.T) {
	r := start(t)
	r.want(r.do("POST", "/v1/apply", "", applyBody(t)), 400, `"InvalidRequest"`, "Idempotency-Key")
}

func TestRunLifecycle(t *testing.T) {
	r := start(t)
	r.want(r.do("POST", "/v1/apply", "1", applyBody(t)), 200, `"created"`)
	if r.woken.Load() != 1 {
		t.Errorf("woken %d times", r.woken.Load())
	}
	run := "/v1/projects/default/teamruns/r1"
	r.want(r.do("GET", run, "", ""), 200, `"phase":"Running"`, `"address":"r1/writer-0"`, `"tokens":10000`)
	r.want(r.do("GET", "/v1/projects/default/teamruns", "", ""), 200, `"items":[`, `"r1"`)
	r.want(r.do("POST", run+"/pause", "2", ""), 200)
	r.want(r.do("GET", run, "", ""), 200, `"RunPaused"`)
	r.want(r.do("POST", run+"/resume", "3", ""), 200)
	r.want(r.do("POST", run+"/budget", "4", `{"tokens": 5}`), 200)
	r.want(r.do("GET", run, "", ""), 200, `"tokens":5`)
	r.want(r.do("POST", run+"/budget", "4b", `{"turns": 7}`), 200)
	r.want(r.do("GET", run, "", ""), 200, `"budget":{"tokens":5,"turns":7}`) // the other limit stays
	r.want(r.do("POST", run+"/budget", "5", `{"tokens": -5}`), 422, "spec.budget.tokens")
	r.want(r.do("POST", run+"/budget", "5b", `{}`), 400, "InvalidRequest")
	r.want(r.do("GET", run+"/agents/writer-0/transcript", "", ""), 200, `"kind":"task"`, `"task":"root"`, `"turns":[]`)
	r.want(r.do("GET", run+"/agents/nobody-0/transcript", "", ""), 404, "nobody-0")
	r.want(r.do("GET", run+"/agents/writer-0/contacts", "", ""), 200, `"contacts":[]`)
	r.want(r.do("GET", run+"/can-send?from=writer-0&to=writer-0&kind=tell", "", ""), 200, `"allowed":false`)
	r.want(r.do("GET", run+"/can-send?from=writer-0&to=writer-0&kind=shout", "", ""), 400, "tell")
	r.want(r.do("POST", run+"/agents/writer-0/pause", "a1", ""), 200)
	r.want(r.do("GET", run, "", ""), 200, `"PausedByOperator"`)
	r.want(r.do("POST", run+"/agents/writer-0/resume", "a2", ""), 200)
	r.want(r.do("POST", run+"/tasks/root/resume", "a3", `{"text": "x"}`), 400, "not blocked")
	r.want(r.do("POST", run+"/tasks/root/cancel", "a4", ""), 400, "specter run cancel r1")
	r.want(r.do("DELETE", run, "6", ""), 400, "still running")
	r.want(r.do("POST", run+"/cancel", "7", ""), 200)
	r.want(r.do("DELETE", run, "8", ""), 200)
	r.want(r.do("DELETE", "/v1/projects/default/roles/writer", "9", ""), 409, `"StillReferenced"`)
}

func TestRoutesDeclareAudit(t *testing.T) {
	for _, rt := range routes {
		changes := !strings.HasPrefix(rt.pattern, "GET ")
		if changes && len(rt.audit) == 0 {
			t.Errorf("%s changes something and declares no audit actions", rt.pattern)
		}
		for _, a := range rt.audit {
			if _, ok := audit.Actions[a]; !ok {
				t.Errorf("%s declares unknown action %s", rt.pattern, a)
			}
		}
	}
}

func TestAuditRead(t *testing.T) {
	r := start(t)
	r.want(r.do("POST", "/v1/apply", "1", applyBody(t)), 200)
	path := "/v1/projects/default/audit"
	first := r.do("GET", path, "", "")
	r.want(first, 200, "object.applied")
	if strings.Contains(first.body, "audit.queried") {
		t.Error("the read is in its own result")
	}
	r.want(r.do("GET", path+"?action=audit.queried", "", ""), 200, `"audit.queried"`)
	var list struct{ Items []audit.Entry }
	json.Unmarshal([]byte(r.do("GET", path+"?run=r1&action=run.created", "", "").body), &list)
	if len(list.Items) != 1 {
		t.Fatalf("items %+v", list.Items)
	}
	r.want(r.do("GET", path+"/"+list.Items[0].ID, "", ""), 200, "run.created")
	r.want(r.do("GET", path+"/none", "", ""), 404)
	r.want(r.do("GET", path+"?since=yesterday", "", ""), 400, "InvalidRequest")
	r.want(r.do("GET", path+"?acton=x", "", ""), 400, "InvalidRequest")
}

func TestLoopbackOnly(t *testing.T) {
	for _, addr := range []string{"0.0.0.0:7070", ":7070", "192.0.2.1:7070", "example.com:80"} {
		err := Dev(context.Background(), DevOptions{Data: t.TempDir(), Listen: addr, Script: strings.NewReader("replies: [{text: a}]"), Log: &bytes.Buffer{}})
		if err == nil || !strings.Contains(err.Error(), "127.0.0.1") {
			t.Errorf("%s: %v", addr, err)
		}
	}
}

// A page open in the user's browser must not reach the API through a name that
// resolves to this machine.
func TestForeignHostRefused(t *testing.T) {
	r := start(t)
	req, _ := http.NewRequest("GET", r.url+"/v1/projects/default/roles", nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	req.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Errorf("status %d", res.StatusCode)
	}
}

// The caller is not told the cause of an unexpected error, so the log must hold it.
func TestUnexpectedErrorsLogged(t *testing.T) {
	r := start(t)
	r.pool.Close()
	got := r.do("GET", "/v1/projects/default/roles", "", "")
	r.want(got, 503, `"Unavailable"`)
	if strings.Contains(got.body, "closed pool") {
		t.Error("the cause was sent")
	}
	var e struct{ Request string }
	json.Unmarshal([]byte(got.body), &e)
	if log := r.log.String(); !strings.Contains(log, "closed pool") || !strings.Contains(log, e.Request) {
		t.Errorf("log %q", log)
	}
}

// Anything that lets a run go on may end it.
func TestRoutesDeclareTheEnd(t *testing.T) {
	for _, rt := range routes {
		if !strings.Contains(rt.pattern, "/teamruns/{name}/") || !strings.HasPrefix(rt.pattern, "POST ") || strings.Contains(rt.pattern, "/deadletters/") {
			continue
		}
		for _, a := range []string{"task.finished", "run.finished"} {
			if !slices.Contains(rt.audit, a) {
				t.Errorf("%s does not declare %s", rt.pattern, a)
			}
		}
	}
}

func TestDeadLetterRoutes(t *testing.T) {
	r := start(t)
	r.want(r.do("POST", "/v1/apply", "1", applyBody(t)), 200)
	r.want(r.do("GET", "/v1/projects/default/deadletters", "", ""), 200, `"items":[]`)
	r.want(r.do("GET", "/v1/projects/default/deadletters?run=r1", "", ""), 200, `"items":[]`)
	letter := "/v1/projects/default/teamruns/r1/deadletters/"
	r.want(r.do("GET", letter+"m1", "", ""), 404, "no dead letter m1")
	r.want(r.do("GET", letter+"x1", "", ""), 400, "such as m12")
	r.want(r.do("POST", letter+"m1/discard", "2", ""), 404, "no dead letter m1")
	r.want(r.do("POST", letter+"m1/resend", "3", `{"deadline": "soon"}`), 400, "deadline")
	r.want(r.do("POST", letter+"m1/resend", "4", `{"deadline": "5m"}`), 404, "no dead letter m1")
	r.want(r.do("POST", letter+"m1/resend", "5", `{}`), 404, "no dead letter m1")
}
