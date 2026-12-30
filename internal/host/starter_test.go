package host

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/sandbox"
	"specter.dev/specter/internal/spec"
	"specter.dev/specter/internal/testmcp/image"
	"specter.dev/specter/internal/testmcp/server"
)

func say(t *testing.T, r Running, tool, text string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]string{"text": text})
	res, err := r.Call(t.Context(), tool, b)
	if err != nil {
		t.Fatal(err)
	}
	return res.Text
}

var testKey = spec.SecretRef{Name: "tool-key", Key: "token"}

func TestStartRemote(t *testing.T) {
	inner := new(server.Server).Handler()
	seen := make(chan http.Header, 99)
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		inner.ServeHTTP(w, r)
	}))
	defer h.Close()
	o := StartOptions{Name: "srv", Secrets: map[spec.SecretRef]model.Key{testKey: model.NewKey("pass word")}, Server: control.Server{Spec: spec.ToolServer{
		StartTimeout: spec.Duration(time.Minute), Remote: &spec.RemoteServer{URL: h.URL, Auth: &spec.ServerAuth{SecretRef: &testKey}}}}}
	r, err := NewStarter(nil, errors.New("none")).Start(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if got := say(t, r, "say", "hello"); got != "hello" {
		t.Error(got)
	}
	if got := (<-seen).Get("Authorization"); got != "Bearer pass word" {
		t.Error(got)
	}
	if e, err := r.Events(t.Context()); err != nil || e.OutOfMemory || r.Log() != "" || r.Collect(t.Context(), nil) != nil {
		t.Errorf("%+v, %v", e, err)
	}
	select {
	case <-r.Done():
		t.Error("done")
	default:
	}

	// A server may show its key in an error, just where that is cut.
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct{ ID json.RawMessage }
		json.NewDecoder(r.Body).Decode(&m)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":`+string(m.ID)+`,"error":{"code":-32000,"message":"`+strings.Repeat("x", 1900)+strings.Repeat("pass word", 40)+`"}}`)
	}))
	defer echo.Close()
	bad := o
	remote := *o.Server.Spec.Remote
	remote.URL, bad.Server.Spec.Remote = echo.URL, &remote
	if _, err := NewStarter(nil, nil).Start(t.Context(), bad); err == nil || strings.Contains(err.Error(), "pass") || !strings.Contains(err.Error(), "[secret") {
		t.Errorf("got %v", err)
	}

	h.Close()
	if _, err := NewStarter(nil, nil).Start(t.Context(), o); err == nil || !strings.Contains(err.Error(), "cannot be reached") {
		t.Errorf("got %v", err)
	}
}

func TestStartLocal(t *testing.T) {
	o := StartOptions{Name: "srv", Secrets: map[spec.SecretRef]model.Key{testKey: model.NewKey("pass word")}, Server: control.Server{
		Profile: &spec.SandboxProfile{Resources: spec.Resources{CPU: 1000, Memory: 128 << 20, Disk: 16 << 20, Pids: 40}, Network: spec.Network{Default: "deny"}, Env: map[string]string{"TEST_ARTIFACTS": "/artifacts"}},
		Spec: spec.ToolServer{StartTimeout: spec.Duration(20 * time.Second), Local: &spec.LocalServer{Command: []string{"/testmcp"}, Artifacts: "/artifacts", Secrets: []spec.ExposedSecret{
			{SecretRef: testKey, ExposeAs: spec.ExposeAs{Env: "TOKEN"}}, {SecretRef: testKey, ExposeAs: spec.ExposeAs{File: "/run/keys/token"}}}}}}}
	if _, err := NewStarter(nil, errors.New("no socket")).Start(t.Context(), o); !errors.Is(err, ErrNoRuntime) || !strings.Contains(err.Error(), "no socket") {
		t.Errorf("got %v", err)
	}

	address := image.Runtime(t)
	o.Server.Profile.Image = image.Load(t)
	dir := filepath.Join(os.TempDir(), "specter-start-local")
	defer os.RemoveAll(dir)
	rt, err := sandbox.Open(t.Context(), sandbox.Config{Address: address, Owner: "test-start-local", Helper: image.Build(t, "../sandbox/testdata/init"), Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()
	pinned, asked := "", 0
	o.Pin = func(_ context.Context, digest string) (string, error) {
		asked++
		if pinned == "" {
			pinned = digest
		}
		return pinned, nil
	}
	o.Progress = func(string) { t.Error("nothing is downloaded") }
	start := func() Running {
		r, err := NewStarter(rt, nil).Start(t.Context(), o)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	r := start()
	if !strings.Contains(pinned, "sha256:") || asked != 2 {
		t.Errorf("pinned %q, asked %d times", pinned, asked)
	}
	if a, b := say(t, r, "read", "$TOKEN"), say(t, r, "read", "/run/keys/token"); a != "pass word" || b != a {
		t.Errorf("%q and %q", a, b)
	}
	say(t, r, "save", "x.txt")
	var files []string
	if err := r.Collect(t.Context(), func(name string, _ int64, r io.Reader) error {
		files = append(files, name)
		_, err := io.Copy(io.Discard, r)
		return err
	}); err != nil || strings.Join(files, " ") != "x.txt" {
		t.Errorf("%v, %v", files, err)
	}
	r.Call(t.Context(), "crash", json.RawMessage(`{}`))
	select {
	case <-r.Done():
	case <-time.After(10 * time.Second):
		t.Error("it goes on after a crash")
	}
	r.Close()

	o.Server.Profile.Image = "example.com/moved" // the revision keeps its image
	r = start()
	if got := say(t, r, "say", "again"); got != "again" {
		t.Error(got)
	}
	r.Close()

	o.Server.Spec.Local.Command = []string{"/testmcp", "-complain", "TOKEN"}
	if _, err := NewStarter(rt, nil).Start(t.Context(), o); err == nil || strings.Contains(err.Error(), "word") || !strings.Contains(err.Error(), "[secret:tool-key]") {
		t.Errorf("got %v", err)
	}
	o.Server.Spec.Local.Command = []string{"/none"}
	if _, err := NewStarter(rt, nil).Start(t.Context(), o); err == nil || !strings.Contains(err.Error(), "none") {
		t.Errorf("got %v", err)
	}
}
