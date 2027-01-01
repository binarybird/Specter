// Package e2e tests the built programs as a user runs them.
package e2e

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"specter/internal/apitest"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"specter/internal/spec"
)

var bin string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "specter-e2e-")
	if err != nil {
		panic(err)
	}
	bin = dir
	build := exec.Command("go", "build", "-o", dir, "specter/cmd/...")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := build.CombinedOutput()
	if err != nil {
		fmt.Printf("%s", out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

type daemon struct {
	*testing.T
	cmd   *exec.Cmd
	url   string
	token string

	script string
	more   []string // arguments
	mu     sync.Mutex
	output []byte // all it printed, also before a crash
}

func (d *daemon) Write(b []byte) (int, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.output = append(d.output, b...)
	return len(b), nil
}

func (d *daemon) printed() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return string(d.output)
}

// again starts a daemon on the same data.
func (d *daemon) again(data string) *daemon {
	d.Helper()
	next := specterd(d.T, data, d.script, d.more...)
	next.Write([]byte(d.printed()))
	return next
}

// specterd starts the daemon and waits until it is ready. Without a script it
// calls the providers that endpoints name.
func specterd(t *testing.T, data, script string, more ...string) *daemon {
	t.Helper()
	args := []string{"dev", "--data", data, "--listen", "127.0.0.1:0"}
	if script != "" {
		args = append(args, "--script", script)
	}
	d := &daemon{T: t, script: script, more: more, cmd: exec.Command(filepath.Join(bin, "specterd"), append(args, more...)...)}
	out, _ := d.cmd.StdoutPipe()
	d.cmd.Stderr = io.MultiWriter(os.Stderr, d)
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan string, 1)
	go func() {
		for s := bufio.NewScanner(out); s.Scan(); {
			d.Write(append(s.Bytes(), '\n'))
			if _, url, ok := strings.Cut(s.Text(), "listening on "); ok {
				ready <- url
			}
		}
		close(ready) // it has exited
	}()
	select {
	case d.url = <-ready:
		if d.url == "" {
			d.cmd.Wait()
			t.Fatal("specterd ended instead of starting")
		}
	case <-time.After(60 * time.Second):
		d.cmd.Process.Kill()
		t.Fatal("specterd did not start")
	}
	b, err := os.ReadFile(filepath.Join(data, "token"))
	if err != nil {
		t.Fatal(err)
	}
	d.token = strings.TrimSpace(string(b))
	return d
}

func (d *daemon) stop() {
	d.Helper()
	d.cmd.Process.Signal(syscall.SIGTERM)
	if err := d.cmd.Wait(); err != nil {
		d.Errorf("specterd did not stop cleanly: %v", err)
	}
}

func (d *daemon) request(method, path, body string) string {
	d.Helper()
	req, _ := http.NewRequest(method, d.url+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+d.token)
	req.Header.Set("Idempotency-Key", fmt.Sprintf("%x", sha256.Sum256([]byte(d.Name()+path+body))))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		d.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if err := apitest.Check(req, []byte(body), res.StatusCode, res.Header, b); err != nil {
		d.Errorf("%s %s: %v\n%.2000s", method, path, err, b)
	}
	if res.StatusCode != 200 {
		d.Fatalf("%s %s: %d %s", method, path, res.StatusCode, b)
	}
	return string(b)
}

func (d *daemon) until(path, text string) string {
	d.Helper()
	var last string
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if last = d.request("GET", path, ""); strings.Contains(last, text) {
			return last
		}
		if strings.Contains(last, `"phase":"Blocked"`) || strings.Contains(last, `"state":"Paused"`) {
			break // it will not get further by itself
		}
	}
	d.Fatalf("%s never held %s: %s", path, text, last)
	return ""
}

func TestKillDuringModelCall(t *testing.T) {
	t.Parallel()
	data := filepath.Join(t.TempDir(), "link") // a symbolic link must not hide the leftover PostgreSQL
	if err := os.Symlink(t.TempDir(), data); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(data, "script.yaml")
	os.WriteFile(script, []byte(`replies:
  - {text: First., usage: {tokens: 10}}
  - {toolCalls: [{name: no_such_tool}], delay: 3s, usage: {tokens: 10}}
  - {toolCalls: [{name: task_complete, args: {text: Survived.}}], usage: {tokens: 10}}
`), 0o600)
	b, _ := os.ReadFile("../../internal/spec/testdata/one-agent.yaml")
	objs, problems := spec.Decode("x", strings.NewReader(string(b)+
		"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: solo, task: {input: {text: Say hello}}}\n"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	body, _ := json.Marshal(map[string]any{"objects": objs})

	const run = "/v1/projects/default/teamruns/r1"
	d := specterd(t, data, script)
	d.request("POST", "/v1/apply", string(body))
	d.until(run, `"turns":2`) // the second call is reserved, so it is in progress
	d.cmd.Process.Kill()
	d.cmd.Wait()

	d = specterd(t, data, script)
	defer d.stop()
	var s struct {
		Status struct {
			Used   spec.Budget
			Agents []struct{ Epoch int64 }
			Result struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(d.until(run, `"phase":"Succeeded"`)), &s); err != nil {
		t.Fatal(err)
	}
	if s.Status.Result.Text != "Survived." || s.Status.Agents[0].Epoch != 2 {
		t.Errorf("status %+v", s)
	}
	// Three replies, and the lost call as an estimate.
	if s.Status.Used.Turns != 4 || s.Status.Used.Tokens <= 30 {
		t.Errorf("used %+v", s.Status.Used)
	}
	if n := strings.Count(d.request("GET", "/v1/projects/default/audit?action=task.finished", ""), `"task.finished"`); n != 1 {
		t.Errorf("%d task.finished entries", n)
	}
}

func TestKillWhileWaiting(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	script := filepath.Join(data, "script.yaml")
	os.WriteFile(script, []byte(`replies:
  - {match: You are r1/lead-0, toolCalls: [{name: ask, args: {to: writer, text: "Which color?"}}]}
  - {match: You are r1/writer, delay: 2s, toolCalls: [{name: reply, args: {message: $message, text: Blue is the answer to $message}}]}
  - {match: You are r1/writer, text: Answered.}
  - {match: [You are r1/lead-0, Blue is the answer to m1], toolCalls: [{name: task_complete, args: {text: Survived.}}]}
`), 0o600)
	b, _ := os.ReadFile("../../internal/spec/testdata/small-team.yaml")
	objs, problems := spec.Decode("x", strings.NewReader(string(b)+
		"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: small, task: {input: {text: Say hello}}}\n"))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	body, _ := json.Marshal(map[string]any{"objects": objs})
	const run = "/v1/projects/default/teamruns/r1"
	d := specterd(t, data, script)
	d.request("POST", "/v1/apply", string(body))
	d.until(run, `"turns":2`) // the lead waits, and the writer is about to answer
	d.cmd.Process.Kill()
	d.cmd.Wait()

	d = specterd(t, data, script)
	defer d.stop()
	if s := d.until(run, `"phase":"Succeeded"`); !strings.Contains(s, "Survived.") {
		t.Error(s)
	}
	transcript := d.request("GET", run+"/agents/lead-0/transcript", "")
	if n := strings.Count(transcript, "Blue is the answer to m1"); n != 1 || strings.Contains(transcript, "m2") {
		t.Errorf("the answer appears %d times: %s", n, transcript)
	}
}

// A command that follows a run outlives a crash of specterd.
func TestFollowThroughKill(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	script := filepath.Join(data, "script.yaml")
	os.WriteFile(script, []byte(`replies:
  - {match: You are r1/lead-0, toolCalls: [{name: ask, args: {to: writer, text: "Which color?"}}]}
  - {match: You are r1/writer, delay: 2s, toolCalls: [{name: reply, args: {message: $message, text: Blue is the answer to $message}}]}
  - {match: You are r1/writer, text: Answered.}
  - {match: [You are r1/lead-0, Blue is the answer to m1], toolCalls: [{name: task_complete, args: {text: Survived.}}]}
`), 0o600)
	b, _ := os.ReadFile("../../internal/spec/testdata/small-team.yaml")
	team := filepath.Join(data, "team.yaml")
	os.WriteFile(team, append(b, "---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: small, task: {input: {text: Say hello}}}\n"...), 0o600)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l.Close()
	d := specterd(t, data, script, "--listen", l.Addr().String()) // the same address after the crash
	specter := func(args ...string) *exec.Cmd {
		c := exec.Command(filepath.Join(bin, "specter"), args...)
		c.Env = append(os.Environ(), "SPECTER_SERVER="+d.url, "SPECTER_TOKEN="+d.token)
		return c
	}
	if out, err := specter("apply", "-f", team).CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	follow := specter("run", "show", "r1", "--follow")
	var out bytes.Buffer
	follow.Stdout, follow.Stderr = &out, &out
	if err := follow.Start(); err != nil {
		t.Fatal(err)
	}
	d.until("/v1/projects/default/teamruns/r1", `"turns":2`)
	d.cmd.Process.Kill()
	d.cmd.Wait()
	d = d.again(data)
	defer d.stop()
	timer := time.AfterFunc(60*time.Second, func() { follow.Process.Kill() })
	defer timer.Stop()
	if err := follow.Wait(); err != nil || !strings.HasPrefix(out.String(), "r1  Running\n") || strings.Count(out.String(), "r1  Running\n") != 1 || !strings.Contains(out.String(), "r1  Succeeded") || !strings.Contains(out.String(), "Survived.") {
		t.Errorf("%v:\n%s", err, &out)
	}
}
