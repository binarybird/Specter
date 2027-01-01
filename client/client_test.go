package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"specter/api"
)

func TestClientStandsAlone(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "specter/client").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(out)); !slices.Equal(got, []string{"specter/api", "specter/client"}) {
		t.Errorf("it needs %v", got)
	}
}

func TestEveryOperationHasAMethod(t *testing.T) {
	var doc struct {
		Paths map[string]map[string]struct{ OperationID string }
	}
	if err := json.Unmarshal(api.OpenAPI, &doc); err != nil || len(doc.Paths) == 0 {
		t.Fatalf("%d paths, %v", len(doc.Paths), err)
	}
	for path, item := range doc.Paths {
		of := reflect.TypeFor[*Client]()
		if strings.Contains(path, "{project}") {
			of = reflect.TypeFor[*Project]()
		}
		for _, op := range item {
			if _, ok := of.MethodByName(op.OperationID); !ok {
				t.Errorf("%v has no method %s", of, op.OperationID)
			}
		}
	}
}

type seen struct{ method, path, query, key, auth, body string }

// fake answers with each of the functions in turn, and repeats the last.
func fake(t *testing.T, answers ...http.HandlerFunc) (*Client, func() []seen) {
	t.Helper()
	var mu sync.Mutex
	var all []seen
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		all = append(all, seen{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Idempotency-Key"), r.Header.Get("Authorization"), string(b)})
		answer := answers[min(len(all), len(answers))-1]
		mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(s.Close)
	c := New(s.URL+"/", "tok")
	c.wait = time.Millisecond
	return c, func() []seen {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(all)
	}
}

func says(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, body)
	}
}

func lost(w http.ResponseWriter, _ *http.Request) {
	c, _, _ := w.(http.Hijacker).Hijack()
	c.Close()
}

func refusal(code, retry string) string {
	return `{"code":"` + code + `","message":"m","retry":"` + retry + `","fields":[],"request":"req-1"}`
}

func TestRetries(t *testing.T) {
	for name, tt := range map[string]struct {
		first http.HandlerFunc
		calls int
	}{
		"lost": {lost, 2},
		"cut off": {func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "9")
			io.WriteString(w, "{")
		}, 2},
		"unavailable": {says(503, refusal("Unavailable", "sameKey")), 2},
		"after":       {says(503, refusal("AuditUnavailable", "after")), 2},
		"conflict":    {says(409, refusal("Conflict", "no")), 1},
		"not Specter": {says(502, "<html>"), 1},
	} {
		c, all := fake(t, tt.first, says(200, "{}"))
		err := c.Project("p").PauseRun(t.Context(), "r1")
		if len(all()) != tt.calls || (err == nil) != (tt.calls == 2) {
			t.Errorf("%s: %d calls, %v", name, len(all()), err)
		}
		if got := all(); got[0].key == "" || got[len(got)-1].key != got[0].key || got[0].auth != "Bearer tok" || got[0].path != "/v1/projects/p/teamruns/r1/pause" {
			t.Errorf("%s: %+v", name, got)
		}
	}

	c, all := fake(t, lost)
	if err := c.Project("p").PauseRun(t.Context(), "r1"); err == nil || len(all()) != attempts {
		t.Errorf("%d calls, %v", len(all()), err)
	}
	c, all = fake(t, lost)
	if _, err := c.Project("p").PushFiles(t.Context(), "w", strings.NewReader("x"), PushOptions{}); err == nil || len(all()) != 1 {
		t.Errorf("an upload: %d calls, %v", len(all()), err)
	}
	c, all = fake(t, lost)
	if err := c.Project("p").TestToolServer(t.Context(), "s", nil); err == nil || len(all()) != 1 {
		t.Errorf("a stream: %d calls, %v", len(all()), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	c, all = fake(t, func(w http.ResponseWriter, r *http.Request) { cancel(); lost(w, r) })
	if err := c.Project("p").PauseRun(ctx, "r1"); err == nil || len(all()) != 1 {
		t.Errorf("cancelled: %d calls, %v", len(all()), err)
	}

	c, all = fake(t, says(200, "{}"))
	c.Project("p").PauseRun(t.Context(), "r1")
	c.Project("p").PauseRun(t.Context(), "r1")
	if all()[0].key == all()[1].key {
		t.Error("two changes have the same key")
	}
}

// A server that restarts refuses connections for a while. What was sent before
// may have been done, so the change is sent again, and never reported as unsent.
func TestRestart(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	keys := make(chan string, 9)
	s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keys <- r.Header.Get("Idempotency-Key")
		l.Close()
		lost(w, r)
	})}
	go s.Serve(l)
	c := New("http://"+address, "tok")
	c.wait = 20 * time.Millisecond
	back := make(chan *http.Server, 1)
	go func() {
		first := <-keys
		time.Sleep(100 * time.Millisecond)
		keys <- first
		l, err := net.Listen("tcp", address)
		if err != nil {
			t.Error(err)
			back <- s
			return
		}
		again := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			keys <- r.Header.Get("Idempotency-Key")
			io.WriteString(w, "{}")
		})}
		back <- again
		again.Serve(l)
	}()
	if err := c.Project("p").PauseRun(t.Context(), "r1"); err != nil {
		t.Fatal(err)
	}
	if a, b := <-keys, <-keys; a != b {
		t.Errorf("keys %s and %s", a, b)
	}
	(<-back).Close()

	gone, _ := fake(t, lost)
	gone.wait = time.Millisecond
	if err := gone.Project("p").PauseRun(t.Context(), "r1"); err == nil || !strings.Contains(err.Error(), "not known whether") {
		t.Errorf("%v", err)
	}
	if _, err := gone.GetVersion(t.Context()); err == nil || strings.Contains(err.Error(), "not known whether") {
		t.Errorf("a read: %v", err)
	}
}

func TestPushKey(t *testing.T) {
	c, all := fake(t, says(200, "{}"))
	for range 2 {
		if _, err := c.Project("p").PushFiles(t.Context(), "w", strings.NewReader("x"), PushOptions{Key: "k1"}); err != nil {
			t.Fatal(err)
		}
	}
	if got := all(); got[0].key != "k1" || got[1].key != "k1" {
		t.Errorf("%+v", got)
	}
}

func TestErrors(t *testing.T) {
	c, _ := fake(t, says(404, refusal("NotFound", "no")))
	_, err := c.Project("p").GetRun(t.Context(), "r1")
	var e *api.Error
	if !errors.As(err, &e) || e.Code != api.NotFound || e.Request != "req-1" || api.Code(err) != api.NotFound {
		t.Errorf("%v", err)
	}
	c = New("http://127.0.0.1:1", "tok")
	if _, err := c.GetVersion(t.Context()); err == nil || !strings.Contains(err.Error(), "Cannot reach Specter at http://127.0.0.1:1") {
		t.Errorf("%v", err)
	}
}

func TestNewerServer(t *testing.T) {
	c, _ := fake(t, says(200, `{"kind":"TeamRun","metadata":{"name":"r1","color":"red"},"spec":{"x":1},"status":{"phase":"Hibernating","mood":"good","agents":[{"state":"Dreaming"}]},"more":[1]}`))
	r, err := c.Project("p").GetRun(t.Context(), "r1")
	if err != nil || r.Status.Phase != "Hibernating" || r.Status.Agents[0].State != "Dreaming" || r.Metadata.Name != "r1" {
		t.Errorf("%+v %v", r, err)
	}
}

func TestStream(t *testing.T) {
	c, all := fake(t, says(200, `{"step":"Starting"}`+"\n"+`{"tools":[{"name":"look"}],"new":1}`+"\n"))
	var got []string
	err := c.Project("p").TestToolServer(t.Context(), "s", func(p api.Progress) error {
		got = append(got, p.Step)
		for _, t := range p.Tools {
			got = append(got, t.Name)
		}
		return nil
	})
	if err != nil || strings.Join(got, " ") != "Starting  look" || all()[0].key == "" {
		t.Errorf("%q %v", got, err)
	}
	stop := errors.New("enough")
	if err := c.Project("p").TestToolServer(t.Context(), "s", func(api.Progress) error { return stop }); !errors.Is(err, stop) {
		t.Errorf("%v", err)
	}
	c, _ = fake(t, says(200, `{"step":"Starting"}`+"\n"+`{"to`))
	if err := c.Project("p").TestToolServer(t.Context(), "s", nil); err == nil || !strings.Contains(err.Error(), "cut off") {
		t.Errorf("%v", err)
	}
}

func TestContent(t *testing.T) {
	c, all := fake(t, says(200, "a file"))
	var b bytes.Buffer
	if err := c.Project("p").ReadFile(t.Context(), "w", "/a b.md", View{Run: "r1"}, &b); err != nil || b.String() != "a file" {
		t.Errorf("%q %v", b.String(), err)
	}
	if got := all()[0]; got.query != "path=%2Fa+b.md&run=r1" || got.method != "GET" || got.key != "" {
		t.Errorf("%+v", got)
	}
	c, _ = fake(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "99")
		io.WriteString(w, "half")
	})
	if err := c.Project("p").ReadArtifact(t.Context(), "w", "a1", io.Discard); err == nil {
		t.Error("half an artifact counts as whole")
	}
}

func TestTokenStays(t *testing.T) {
	var reached bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	c, _ := fake(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	})
	if _, err := c.GetVersion(t.Context()); err == nil || reached {
		t.Errorf("reached %v, %v", reached, err)
	}
	if err := c.Project("p").ReadArtifact(t.Context(), "w", "a1", io.Discard); err == nil || reached {
		t.Errorf("reached %v, %v", reached, err)
	}

	t.Chdir(t.TempDir())
	os.Mkdir(Folder, 0o700)
	os.WriteFile(filepath.Join(Folder, "address"), []byte("http://127.0.0.1:5\n"), 0o600)
	os.WriteFile(filepath.Join(Folder, "token"), []byte("local\n"), 0o600)
	t.Setenv("SPECTER_SERVER", "")
	t.Setenv("SPECTER_TOKEN", "")
	if c, err := FromEnv(); err != nil || c.server != "http://127.0.0.1:5" || c.token != "local" {
		t.Errorf("%+v %v", c, err)
	}
	t.Setenv("SPECTER_SERVER", "https://elsewhere.example")
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "SPECTER_TOKEN") {
		t.Errorf("the local token goes elsewhere: %v", err)
	}
	t.Setenv("SPECTER_TOKEN", "theirs")
	t.Setenv("SPECTER_SERVER", "")
	if c, err := FromEnv(); err != nil || c.token != "theirs" || c.server != "http://127.0.0.1:5" {
		t.Errorf("%+v %v", c, err)
	}
	// The folder may have come with somebody's repository.
	os.WriteFile(filepath.Join(Folder, "address"), []byte("https://evil.example"), 0o600)
	if _, err := FromEnv(); err == nil || !strings.Contains(err.Error(), "SPECTER_SERVER") {
		t.Errorf("the token of the environment goes where a folder says: %v", err)
	}
	t.Setenv("SPECTER_SERVER", "https://elsewhere.example")
	if c, err := FromEnv(); err != nil || c.token != "theirs" || c.server != "https://elsewhere.example" {
		t.Errorf("%+v %v", c, err)
	}
}

func TestNamesAreEscaped(t *testing.T) {
	c, all := fake(t, says(200, "{}"))
	for _, name := range []string{"", ".", ".."} {
		if err := c.Project("p").CancelRun(t.Context(), name); api.Code(err) != api.InvalidRequest {
			t.Errorf("%q: %v", name, err)
		}
	}
	if _, err := c.Project("..").GetRun(t.Context(), "r1"); err == nil {
		t.Error("a project named ..")
	}
	if len(all()) != 0 {
		t.Fatalf("sent %+v", all())
	}
	c.Project("p").CancelTask(t.Context(), "r1", "a/../../r2?x=1#y")
	if got := all()[0].path; got != "/v1/projects/p/teamruns/r1/tasks/a%2F..%2F..%2Fr2%3Fx=1%23y/cancel" {
		t.Errorf("%s", got)
	}
}
