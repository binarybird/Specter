package cli

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/server"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

const example = "../spec/testdata/one-agent.yaml"

func start(t *testing.T) (url string) {
	t.Helper()
	s := httptest.NewServer(server.New(control.New(dbtest.New(t), t.TempDir()), "tok", func() {}, slog.New(slog.DiscardHandler), nil))
	t.Cleanup(s.Close)
	t.Setenv("SPECTER_SERVER", s.URL)
	t.Setenv("SPECTER_TOKEN", "tok")
	return s.URL
}

type result struct {
	code     int
	out, err string
}

func specter(args ...string) result {
	var out, errs bytes.Buffer
	code := Main(args, strings.NewReader(""), &out, &errs)
	return result{code, out.String(), errs.String()}
}

func want(t *testing.T, r result, code int, parts ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("returned %d, want %d: %s%s", r.code, code, r.out, r.err)
	}
	for _, p := range parts {
		if !strings.Contains(r.out+r.err, p) {
			t.Errorf("no %q in:\n%s%s", p, r.out, r.err)
		}
	}
}

func file(t *testing.T, replace ...string) string {
	t.Helper()
	b, err := os.ReadFile(example)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "team.yaml")
	if err := os.WriteFile(path, []byte(strings.NewReplacer(replace...).Replace(string(b))), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestApplyOutput(t *testing.T) {
	start(t)
	want(t, specter("apply", "-f", example, "--dry-run"), 0, "4 objects created", "nothing was changed")
	want(t, specter("apply", "-f", example), 0, "4 objects created")
	want(t, specter("apply", "-f", example), 0, "4 objects unchanged")
	want(t, specter("apply", "-f", file(t, "turns: 10", "turns: 11")), 0, "1 object updated, 3 objects unchanged")
	want(t, specter("apply", "-f", filepath.Dir(file(t, "turns: 10", "turns: 12"))), 0, "1 object updated") // a folder
	want(t, specter("apply", "-f", "missing.yaml"), 1, "missing.yaml")
}

func TestServerProblemsHavePositions(t *testing.T) {
	start(t)
	want(t, specter("apply", "-f", file(t, "roleRef: writer", "roleRef: nobody")), 1, "team.yaml:31: spec.members[0].roleRef: there is no Role named nobody")
}

func TestLintOffline(t *testing.T) {
	t.Setenv("SPECTER_SERVER", "http://127.0.0.1:1")
	want(t, specter("lint", "-f", example), 0, "4 objects are valid")
	want(t, specter("lint", "-f", file(t, "  prompt: {text", "  promt: {text")), 1, "team.yaml:20: spec.promt: unknown field")
	// Something missing here may exist on the server.
	want(t, specter("lint", "-f", file(t, "roleRef: writer", "roleRef: elsewhere")), 0, "warning: ", "elsewhere")
}

func TestLintCredential(t *testing.T) {
	secret := func(template string) string {
		path := filepath.Join(t.TempDir(), "secret.yaml")
		text := "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: s}\nspec:\n  keys: [a]\n  derived: {u: '" + template + "'}\n"
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, bad := range []string{"https://bob:hunter2hunter2@host/{{a}}", "{{a}} sk0abcdefgh1234567890"} {
		want(t, specter("lint", "-f", secret(bad)), 0, "secret.yaml:6: spec.derived.u", "looks like a credential", "1 object is valid")
	}
	if r := specter("lint", "-f", secret("https://bob:{{a}}@averylonghostnamewithoutdigits.example")); strings.Contains(r.err, "credential") {
		t.Error(r.err)
	}
}

func TestGetRoundTrip(t *testing.T) {
	start(t)
	want(t, specter("apply", "-f", example), 0)
	r := specter("get", "role", "writer", "-o", "yaml")
	want(t, r, 0, "kind: Role", "revision: 1", "turns: 10")
	path := filepath.Join(t.TempDir(), "role.yaml")
	os.WriteFile(path, []byte(r.out), 0o600)
	want(t, specter("apply", "-f", path), 0, "1 object unchanged")
	want(t, specter("get", "roles"), 0, "NAME", "writer")
	want(t, specter("get", "role", "nobody"), 1, "there is no Role nobody")
	want(t, specter("get", "potato"), 2, "potato")
	want(t, specter("delete", "role", "writer"), 1, "still used by Team solo")
	want(t, specter("delete", "team", "solo"), 0, "deleted")
}

func TestRunCommands(t *testing.T) {
	start(t)
	want(t, specter("apply", "-f", example), 0)
	r := specter("run", "solo", "Say hello")
	want(t, r, 0, "solo-")
	name := strings.Fields(r.out)[0]
	want(t, specter("run", "list"), 0, name, "Running")
	want(t, specter("run", "pause", name), 0)
	want(t, specter("run", "show", name), 0, "RunPaused", name+"/writer-0")
	want(t, specter("run", "show", name, "--follow"), 1, "paused") // it will not finish by itself
	want(t, specter("run", "resume", name), 0)
	want(t, specter("run", "budget", name, "--tokens", "1234"), 0)
	want(t, specter("usage", name), 0, "1234")
	want(t, specter("run", "cancel", name), 0)
	want(t, specter("run", "show", name), 0, "Cancelled")
	want(t, specter("run", "show", name, "--follow"), 1, "Cancelled")
	r = specter("audit", "list", "--run", name)
	want(t, r, 0, "run.created", "run.paused", "run.cancelled")
	want(t, specter("run", "nobody", "x"), 1, "there is no Team named nobody")
}

func TestUsageErrors(t *testing.T) {
	for _, args := range [][]string{{}, {"fly"}, {"apply"}, {"run"}, {"run", "solo"}, {"run", "pause"}, {"get"}, {"apply", "-f", example, "--nope"}, {"run", "budget", "r"}, {"audit"}} {
		if r := specter(args...); r.code != 2 || r.err == "" {
			t.Errorf("%v: %+v", args, r)
		}
	}
	want(t, specter("help"), 0, "specter apply")
}

func TestRetrySameKey(t *testing.T) {
	target, _ := url.Parse(start(t))
	want(t, specter("apply", "-f", example), 0)
	var calls atomic.Int32
	proxy := httputil.NewSingleHostReverseProxy(target)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) > 1 {
			proxy.ServeHTTP(w, r)
			return
		}
		proxy.ServeHTTP(httptest.NewRecorder(), r) // it happens, and the answer is lost
		c, _, _ := w.(http.Hijacker).Hijack()
		c.Close()
	}))
	defer s.Close()
	t.Setenv("SPECTER_SERVER", s.URL)
	r := specter("run", "solo", "Say hello")
	want(t, r, 0, "solo-")
	if out := specter("run", "list").out; strings.Count(out, "solo-") != 1 || calls.Load() < 3 {
		t.Errorf("%d calls, runs:\n%s", calls.Load(), out)
	}
}

func TestUnreachable(t *testing.T) {
	t.Setenv("SPECTER_SERVER", "http://127.0.0.1:1")
	t.Setenv("SPECTER_TOKEN", "x")
	want(t, specter("get", "roles"), 1, "Cannot reach Specter at http://127.0.0.1:1. Is `specterd dev` running?")
	t.Setenv("SPECTER_SERVER", "")
	t.Setenv("SPECTER_TOKEN", "")
	t.Chdir(t.TempDir())
	want(t, specter("get", "roles"), 1, "SPECTER_TOKEN", ".specter")
}

func TestControlCharactersRemoved(t *testing.T) {
	if got := clean("a\x1b[31mred\x07\n\tb\u009b"); got != "a[31mred\n\tb" {
		t.Errorf("%q", got)
	}
}

func TestApplyDuplicate(t *testing.T) {
	start(t)
	rule := "text: Write in plain English.\n"
	path := file(t, rule, rule+"---\napiVersion: specter/v1alpha1\nkind: RuleSet\nmetadata: {name: house-rules}\nspec: {text: Other.}\n")
	r := specter("apply", "-f", path)
	want(t, r, 1, "defined twice", "team.yaml:9 and ", "team.yaml:15")
}

func TestStuckSaysWhatToDo(t *testing.T) {
	agent := control.AgentStatus{Address: "r1/writer-0", State: "Paused", Reason: "BudgetExceeded", Limit: &control.Limit{Level: "run", Field: "tokens", Max: 500}}
	if got := stuckAgent("r1", agent); !strings.Contains(got, "run's limit of 500 tokens") || !strings.Contains(got, "run budget r1") {
		t.Error(got)
	}
	agent = control.AgentStatus{Address: "r1/writer-0", State: "Failed", Reason: "CrashLimit"}
	if got := stuckAgent("r1", agent); !strings.Contains(got, "CrashLimit") || !strings.Contains(got, "run resume r1") {
		t.Error(got)
	}
}
