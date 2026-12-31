//go:build linux

package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"specter.dev/specter/internal/secret"
	"specter.dev/specter/internal/spec"
)

func TestCheck(t *testing.T) {
	want := spec.Resources{CPU: 500, Memory: 256 << 20, Disk: 1 << 20, Pids: 64}
	good := report{UID: 1000, UIDMap: "0 1000 1\n1 100000 65536", NoNewPrivs: true, Seccomp: true, ReadOnlyRoot: true, CPU: "50000 100000", Memory: "268435456", Swap: "0", Pids: "64"}
	if err := check(good, 100999, 1000, want); err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		change func(*report)
		peer   int
	}{
		"as root":           {func(r *report) { r.UID = 0 }, 100999},
		"as root outside":   {func(*report) {}, 0},
		"no user namespace": {func(r *report) { r.UIDMap = "0 0 4294967295" }, 100999},
		"the same user":     {func(*report) {}, 1000},
		"the same ID":       {func(r *report) { r.UID = 2000 }, 2000},
		"capabilities":      {func(r *report) { r.Capabilities = []string{"CapBnd"} }, 100999},
		"privileges":        {func(r *report) { r.NoNewPrivs = false }, 100999},
		"seccomp":           {func(r *report) { r.Seccomp = false }, 100999},
		"root folder":       {func(r *report) { r.ReadOnlyRoot = false }, 100999},
		"network":           {func(r *report) { r.Interfaces = []string{"eth0"} }, 100999},
		"no CPU limit":      {func(r *report) { r.CPU = "max 100000" }, 100999},
		"other CPU limit":   {func(r *report) { r.CPU = "60000 100000" }, 100999},
		"no memory limit":   {func(r *report) { r.Memory = "max" }, 100999},
		"swap":              {func(r *report) { r.Swap = "max" }, 100999},
		"no process limit":  {func(r *report) { r.Pids = "max" }, 100999},
		"nothing":           {func(r *report) { *r = report{} }, 100999},
	} {
		r := good
		if tt.change(&r); check(r, tt.peer, 1000, want) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRepository(t *testing.T) {
	for in, want := range map[string]string{"alpine": "alpine", "alpine:3": "alpine", "localhost:5000/a/b": "localhost:5000/a/b", "localhost:5000/a:x@sha256:12": "localhost:5000/a"} {
		if got := repository(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

func buildHelper(t *testing.T, cgo string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "init")
	cmd := exec.Command("go", "build", "-o", name, "./testdata/init")
	cmd.Env = append(os.Environ(), "CGO_ENABLED="+cgo)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	return name
}

func TestRuntimeErrors(t *testing.T) {
	mux := http.NewServeMux()
	serve := func(name string, h http.Handler) string {
		l, err := net.Listen("unix", filepath.Join(t.TempDir(), name))
		if err != nil {
			t.Fatal(err)
		}
		s := &http.Server{Handler: h}
		go s.Serve(l)
		t.Cleanup(func() { s.Close() })
		return "unix://" + l.Addr().String()
	}
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"ApiVersion":"1.44"}`) })
	mux.HandleFunc("GET /images/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(404)
		io.WriteString(w, `{"message":"No such image"}`)
	})
	var asked []string
	mux.HandleFunc("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Query().Get("fromImage"))
		io.WriteString(w, "{\"status\":\"Pulling\"}\n{\"error\":\"connection lost\"}\n")
	})
	static, dir := buildHelper(t, "0"), t.TempDir()
	r, err := Open(t.Context(), Config{Address: serve("d", mux), Owner: "test", Helper: static, Dir: filepath.Join(dir, "x")})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	if _, err := r.Resolve(t.Context(), "example.com/a", func(s string) { said = append(said, s) }); err == nil || !strings.Contains(err.Error(), "connection lost") {
		t.Error(err)
	}
	if !slices.Equal(asked, []string{"example.com/a:latest"}) || len(said) != 1 {
		t.Errorf("asked for %v, said %v", asked, said)
	}
	if _, err := r.Resolve(t.Context(), "sha256:12", nil); err == nil || len(asked) != 1 {
		t.Errorf("%v, asked for %v", err, asked)
	}
	for name, c := range map[string]Config{
		"not Docker": {Address: serve("o", http.NotFoundHandler()), Helper: static}, "nobody": {Address: "unix://" + dir + "/none", Helper: static},
		"network": {Address: "tcp://10.0.0.1:2375", Helper: static}, "empty": {Helper: static},
	} {
		if c.Dir = filepath.Join(dir, name); true {
			if _, err := Open(t.Context(), c); err == nil {
				t.Errorf("%s: opened", name)
			}
		}
	}
	if _, err := exec.LookPath("gcc"); err == nil {
		if _, err := Open(t.Context(), Config{Address: "unix://" + strings.TrimPrefix(r.Address, "unix://"), Helper: buildHelper(t, "1"), Dir: filepath.Join(dir, "y")}); err == nil || !strings.Contains(err.Error(), "CGO_ENABLED=0") {
			t.Errorf("a program that needs libraries: %v", err)
		}
	}
}

// A log is cut at its beginning, where half a secret must not stay.
func TestLogHoldsNoPartOfSecret(t *testing.T) {
	value := "first-line-of-key\nsecond-line-of-key\nthird-line-of-key"
	for _, after := range []int{0, 10, maxLog - 60, maxLog - 30, maxLog - 10, maxLog} {
		l := tail{known: secret.NewScrubber([]secret.Known{{Name: "key", Value: value}})}
		for _, part := range []string{strings.Repeat("a", 5000), "\n" + value[:20], value[20:] + "\n", strings.Repeat("b", after), "end"} {
			io.WriteString(&l, part)
		}
		if got := l.String(); strings.Contains(got, "-of-key") || !strings.HasSuffix(got, "end") || len(got) > maxLog || len(got) < maxLog/2 {
			t.Errorf("%d after it: %d bytes, %.60q", after, len(got), got)
		}
	}
	var l tail
	if io.WriteString(&l, "short"); l.String() != "short" {
		t.Error(l.String())
	}
}

// fakeDocker answers like a container runtime. Containers are made when create returns.
func fakeDocker(t *testing.T, create func()) (r *Runtime, left func() int) {
	t.Helper()
	var made, gone atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"ApiVersion":"1.44"}`) })
	mux.HandleFunc("GET /images/", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"Id":"sha256:1","Config":{"Cmd":["x"]}}`)
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, _ *http.Request) {
		create()
		made.Add(1)
		io.WriteString(w, `{"Id":"c1"}`)
	})
	mux.HandleFunc("POST /containers/c1/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, `{"message":"no"}`)
	})
	mux.HandleFunc("DELETE /containers/c1", func(http.ResponseWriter, *http.Request) { gone.Add(1) })
	l, err := net.Listen("unix", filepath.Join(t.TempDir(), "d"))
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: mux}
	go s.Serve(l)
	t.Cleanup(func() { s.Close() })
	r, err = Open(t.Context(), Config{Address: "unix://" + l.Addr().String(), Owner: "test", Helper: buildHelper(t, "0"), Dir: filepath.Join(t.TempDir(), "x"), Memory: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	return r, func() int { return int(made.Load() - gone.Load()) }
}

// Closing waits until a container that is being made can be removed.
func TestCloseDuringCreate(t *testing.T) {
	creating := make(chan struct{})
	r, left := fakeDocker(t, func() {
		close(creating)
		time.Sleep(300 * time.Millisecond)
	})
	failed := make(chan error, 1)
	go func() {
		_, err := r.Start(t.Context(), Options{Profile: box(), Image: "a@sha256:1"})
		failed <- err
	}()
	<-creating
	if err := r.Close(); err != nil {
		t.Error(err)
	}
	if n := left(); n != 0 {
		t.Errorf("%d containers are left", n)
	}
	if err := <-failed; err == nil {
		t.Error("it started")
	}
	if n := left(); n != 0 {
		t.Errorf("%d containers are left after the start has ended", n)
	}
}

// Programs that clean up temporary files may remove what sandboxes need.
func TestHelperComesBack(t *testing.T) {
	var r *Runtime
	present := false
	r, _ = fakeDocker(t, func() {
		i, err := os.Stat(filepath.Join(r.Dir, "init"))
		present = err == nil && i.Size() > 0 && i.Mode() == 0o755
	})
	for what, remove := range map[string]func() error{
		"nothing": func() error { return nil }, "helper": func() error { return os.Remove(filepath.Join(r.Dir, "init")) }, "folder": func() error { return os.RemoveAll(r.Dir) },
	} {
		if err := remove(); err != nil {
			t.Fatal(err)
		}
		present = false
		if _, err := r.Start(t.Context(), Options{Profile: box(), Image: "a@sha256:1"}); err == nil || !present {
			t.Errorf("%s removed: helper there: %v; %v", what, present, err)
		}
	}
	// Somebody else may have taken the name.
	other := t.TempDir()
	os.RemoveAll(r.Dir)
	if err := os.Symlink(other, r.Dir); err != nil {
		t.Fatal(err)
	}
	present = false
	if _, err := r.Start(t.Context(), Options{Profile: box(), Image: "a@sha256:1"}); err == nil || present {
		t.Errorf("it uses a folder that is not its own: %v", err)
	}
	if all, _ := os.ReadDir(other); len(all) > 0 {
		t.Errorf("it wrote %v", all)
	}
}

// A program that took over the first process could send anything.
func TestEndlessAnswer(t *testing.T) {
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(t.TempDir(), "s"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	inside, err := net.DialUnix("unix", nil, l.Addr().(*net.UnixAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer inside.Close()
	s := &Sandbox{answers: make(chan answer, 1), done: make(chan struct{})}
	if s.control, err = l.AcceptUnix(); err != nil {
		t.Fatal(err)
	}
	defer s.control.Close()
	go s.read()
	for range 100_000 { // ordinary answers may go on forever
		if _, err := io.WriteString(inside, "{\"diskFull\":true}\n"); err != nil {
			t.Fatal(err)
		}
	}
	if a := <-s.answers; !a.DiskFull {
		t.Errorf("%+v", a)
	}
	inside.SetWriteDeadline(time.Now().Add(3 * time.Second))
	io.WriteString(inside, `{"problem":"`)
	sent := 0
	for chunk := strings.Repeat("a", 64<<10); sent < 50<<20; sent += len(chunk) {
		select {
		case <-s.done:
			return
		default:
		}
		if _, err := io.WriteString(inside, chunk); err != nil {
			break
		}
	}
	select {
	case <-s.done:
	case <-time.After(time.Second):
		t.Errorf("it still listens after %d MB", sent>>20)
	}
}

// Tests from here on need a container runtime.

const testImage = "alpine:3"

func containers(t *testing.T) string {
	t.Helper()
	address := os.Getenv("SPECTER_TEST_CONTAINERS")
	if address == "" {
		t.Skip("set SPECTER_TEST_CONTAINERS to the socket of a rootless Docker or Podman")
	}
	return address
}

func openRuntime(t *testing.T) (*Runtime, string) {
	t.Helper()
	r, err := Open(t.Context(), Config{Address: containers(t), Owner: "test-" + strings.ToLower(t.Name()), Helper: buildHelper(t, "0"), Dir: filepath.Join(os.TempDir(), "sandbox-"+t.Name())})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	image, err := r.Resolve(t.Context(), testImage, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(image, "@sha256:") {
		t.Errorf("image %s", image)
	}
	return r, image
}

func box() spec.SandboxProfile {
	return spec.SandboxProfile{Resources: spec.Resources{CPU: 1000, Memory: 128 << 20, Disk: 16 << 20, Pids: 40}, Network: spec.Network{Default: "deny"}, Env: map[string]string{"MODE": "test"}}
}

type shell struct {
	*Sandbox
	t   *testing.T
	in  io.Writer
	out *bufio.Reader
}

func startShell(t *testing.T, r *Runtime, o Options) *shell {
	t.Helper()
	o.Command = []string{"sh"}
	s, err := r.Start(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	out, in := s.Stdio()
	return &shell{s, t, in, bufio.NewReader(out)}
}

func (s *shell) run(script string) string {
	s.t.Helper()
	fmt.Fprintf(s.in, "{ %s\n} 2>&1; echo '<end>'\n", script)
	var b strings.Builder
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			s.t.Fatalf("%q: %v after %q, log %q", script, err, b.String(), s.Log())
		}
		if rest, ok := strings.CutSuffix(line, "<end>\n"); ok {
			return b.String() + rest
		}
		b.WriteString(line)
	}
}

func TestSandboxRules(t *testing.T) {
	r, image := openRuntime(t)
	s := startShell(t, r, Options{Profile: box(), Image: image, Artifacts: "/artifacts", Env: map[string]string{"TOKEN": "t0ken"}, Files: map[string][]byte{"/secrets/key": []byte("k3y")}})
	other := startShell(t, r, Options{Profile: box(), Image: image})
	l, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	lan := "192.0.2.1"
	if c, err := net.Dial("udp", "192.0.2.1:9"); err == nil {
		lan = c.LocalAddr().(*net.UDPAddr).IP.String()
	}
	for script, want := range map[string]string{
		"id -u": "1000\n", "echo $MODE $TOKEN $HOME": "test t0ken /home\n", "cat /secrets/key": "k3y", "stat -c %a /secrets/key": "400\n",
		"touch /x || touch /usr/x || touch /.specter/x || touch /.specter/io/x || echo refused": "touch: /x: Read-only file system\ntouch: /usr/x: Read-only file system\ntouch: /.specter/x: Read-only file system\ntouch: /.specter/io/x: Read-only file system\nrefused\n",
		"touch /tmp/a /home/a /artifacts/a && echo written":                                     "written\n",
		"mount -t tmpfs x /tmp 2>/dev/null || unshare -Ur id 2>/dev/null || echo refused":       "refused\n",
		"ls /var/run/docker.sock /run/docker.sock 2>/dev/null | wc -l":                          "0\n",
		"ls /sys/class/net": "lo\n",
	} {
		if got := s.run(script); got != want {
			t.Errorf("%s: %q, want %q", script, got, want)
		}
	}
	for _, a := range []string{"127.0.0.1 " + port, lan + " " + port, "172.17.0.1 " + port, "10.0.2.2 " + port, "169.254.169.254 80", "1.1.1.1 443"} {
		if got := s.run("nc -w 1 " + a + " </dev/null && echo REACHED"); strings.Contains(got, "REACHED") {
			t.Errorf("reached %s", a)
		}
	}
	if got := s.run("grep -c specter /proc/self/mountinfo; grep specter /proc/self/mountinfo"); strings.Contains(got, os.Getenv("USER")+"/") || !strings.HasPrefix(got, "2\n") {
		t.Errorf("mounts: %s", got)
	}
	if got := s.run("wget -qO- http://nowhere.example/ ; wget -qO- http://127.0.0.1:" + port); !strings.Contains(got, "error getting response") {
		t.Errorf("through the proxy: %s", got)
	}
	if e, err := s.Events(t.Context()); err != nil || !slices.Equal(e.Denied, []string{"nowhere.example:80", "127.0.0.1:" + port}) || e.OutOfMemory || e.DiskFull {
		t.Errorf("%+v %v", e, err)
	}
	// A process inside cannot pose as the first one.
	if got := s.run("printf c | nc -w 1 local:/.specter/io/s; printf i | nc -w 1 local:/.specter/io/s; kill -9 1; echo done"); !strings.HasSuffix(got, "done\n") {
		t.Error(got)
	}
	other.run("echo other > /tmp/x")
	if got := s.run("cat /tmp/x; ps | grep -c sh"); !strings.Contains(got, "No such file") {
		t.Errorf("sees the other sandbox: %s", got)
	}
	names := map[string]string{}
	s.run("echo shot > /artifacts/p.png; ln -s /etc/passwd /artifacts/link")
	err = s.Collect(t.Context(), func(name string, size int64, r io.Reader) error {
		b, err := io.ReadAll(r)
		names[name] = string(b)
		return err
	})
	if err != nil || len(names) != 2 || names["p.png"] != "shot\n" {
		t.Errorf("%v %v", names, err)
	}
	fmt.Fprintln(s.in, "echo last words >&2; exit 1")
	select {
	case <-s.Done():
	case <-time.After(5 * time.Second):
		t.Error("the end of the command was not noticed")
	}
	if !strings.Contains(s.Log(), "last words") {
		t.Errorf("log %q", s.Log())
	}
}

func TestLimits(t *testing.T) {
	r, image := openRuntime(t)
	s := startShell(t, r, Options{Profile: box(), Image: image})
	if got := s.run("dd if=/dev/zero of=/tmp/big bs=1M count=100 2>&1 | grep -c 'No space'"); got != "1\n" {
		t.Errorf("disk: %s", got)
	}
	if e, err := s.Events(t.Context()); err != nil || !e.DiskFull || e.OutOfMemory {
		t.Errorf("disk: %+v %v", e, err)
	}
	s.run("rm /tmp/big")
	if got := s.run("tail /dev/zero; echo $?"); !strings.Contains(got, "137") {
		t.Errorf("memory: %s", got)
	}
	if e, err := s.Events(t.Context()); err != nil || !e.OutOfMemory || e.DiskFull {
		t.Errorf("memory: %+v %v", e, err)
	}
	if e, err := s.Events(t.Context()); err != nil || e.OutOfMemory {
		t.Errorf("told twice: %+v %v", e, err)
	}
	used := func() (n int64) {
		for line := range strings.Lines(s.run("cat /sys/fs/cgroup/cpu.stat")) {
			fmt.Sscanf(line, "usage_usec %d", &n)
		}
		return n
	}
	s.run("for i in 1 2 3; do timeout 2 sh -c 'while :; do :; done' >/dev/null & done")
	before, start := used(), time.Now()
	time.Sleep(1500 * time.Millisecond)
	if share := float64(used()-before) / float64(time.Since(start).Microseconds()); share > 1.2 || share < 0.5 {
		t.Errorf("three loops took %.2f processors", share)
	}
	s.run("wait")
	fmt.Fprintln(s.in, "for i in $(seq 100); do sleep 5 & done; echo no")
	for {
		line, err := s.out.ReadString('\n')
		if err != nil {
			break // the shell gave up: it cannot fork
		}
		if line == "no\n" {
			t.Fatal("started 100 processes")
		}
	}
	if !strings.Contains(s.Log(), "fork") {
		t.Errorf("log %q", s.Log())
	}
	small := box()
	small.Resources.Memory = spec.Size(r.Memory)
	if _, err := r.Start(t.Context(), Options{Profile: small, Image: image, Command: []string{"sh"}}); !errors.Is(err, ErrNoRoom) {
		t.Errorf("no room: %v", err)
	}
}

func TestSecretsStayOut(t *testing.T) {
	r, image := openRuntime(t)
	const secret = "sEcReT-1234567890"
	s := startShell(t, r, Options{Profile: box(), Image: image, Env: map[string]string{"TOKEN": secret}, Files: map[string][]byte{"/run/secrets/key": []byte(secret)}})
	if got := s.run("echo $TOKEN; cat /run/secrets/key"); got != secret+"\n"+secret {
		t.Error(got)
	}
	res, err := r.send(t.Context(), "GET", "/containers/"+s.id+"/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if len(b) < 100 || bytes.Contains(b, []byte(secret)) {
		t.Errorf("the container's description holds the secret, or nothing: %d bytes", len(b))
	}
	var info struct{ DockerRootDir string }
	if err := r.call(t.Context(), "GET", "/info", nil, &info); err != nil || info.DockerRootDir == "" {
		t.Fatal(err)
	}
	found := 0
	filepath.WalkDir(filepath.Join(info.DockerRootDir, "containers"), func(name string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			b, _ := os.ReadFile(name)
			if found++; bytes.Contains(b, []byte(secret)) {
				t.Errorf("%s holds the secret", name)
			}
		}
		return nil
	})
	if found == 0 {
		t.Log("the runtime's own files could not be read")
	}
}

// hold is a specterd that a test kills.
func hold() {
	r, err := Open(context.Background(), Config{Address: os.Getenv("SPECTER_TEST_CONTAINERS"), Owner: os.Getenv("TEST_HOLD"), Helper: os.Getenv("TEST_HELPER"), Dir: os.Getenv("TEST_DIR")})
	if err == nil {
		var image string
		if image, err = r.Resolve(context.Background(), testImage, nil); err == nil {
			_, err = r.Start(context.Background(), Options{Profile: box(), Image: image, Command: []string{"sleep", "1000"}})
		}
	}
	fmt.Println("started", err)
	time.Sleep(time.Minute)
}

func (r *Runtime) count(t *testing.T, owner string) int {
	t.Helper()
	filter, _ := json.Marshal(map[string][]string{"label": {ownerLabel + "=" + owner}})
	var all []any
	if err := r.call(t.Context(), "GET", "/containers/json?all=1&filters="+string(bytes.ReplaceAll(filter, []byte(`"`), []byte("%22"))), nil, &all); err != nil {
		t.Fatal(err)
	}
	return len(all)
}

func TestKilledHost(t *testing.T) {
	r, _ := openRuntime(t)
	const owner = "test-killed"
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "TEST_HOLD="+owner, "TEST_HELPER="+filepath.Join(r.Dir, "init"), "TEST_DIR="+filepath.Join(t.TempDir(), "d"))
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(out).ReadString('\n')
	if line != "started <nil>\n" || r.count(t, owner) != 1 {
		t.Fatalf("%q, %d", line, r.count(t, owner))
	}
	cmd.Process.Kill()
	cmd.Wait()
	for start := time.Now(); r.count(t, owner) != 0; time.Sleep(100 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("its sandbox is still there")
		}
	}
}

func TestSweep(t *testing.T) {
	r, image := openRuntime(t)
	left := func(owner string) string {
		var made struct{ Id string }
		body := map[string]any{"Image": image, "Cmd": []string{"sleep", "100"}, "Labels": map[string]string{ownerLabel: owner}, "HostConfig": map[string]any{"NetworkMode": "none"}}
		if err := r.call(t.Context(), "POST", "/containers/create", body, &made); err != nil {
			t.Fatal(err)
		}
		if err := r.call(t.Context(), "POST", "/containers/"+made.Id+"/start", nil, nil); err != nil {
			t.Fatal(err)
		}
		return made.Id
	}
	mine := startShell(t, r, Options{Profile: box(), Image: image})
	left(r.Owner)
	theirs := left("somebody-else")
	defer r.remove(context.Background(), theirs)
	if n, err := r.Sweep(t.Context()); n != 1 || err != nil || r.count(t, r.Owner) != 1 || r.count(t, "somebody-else") != 1 {
		t.Errorf("removed %d, %v", n, err)
	}
	if got := mine.run("echo on"); got != "on\n" {
		t.Errorf("its own sandbox: %q", got)
	}
}

func TestWeakRuntime(t *testing.T) {
	r, image := openRuntime(t)
	host := func(name string, v any) func(map[string]any) {
		return func(b map[string]any) { b["HostConfig"].(map[string]any)[name] = v }
	}
	for name, alter := range map[string]func(map[string]any){
		"runs as root":             func(b map[string]any) { b["User"] = "0:0" },
		"capabilities":             host("CapDrop", nil),
		"gain privileges":          host("SecurityOpt", nil),
		"not filtered":             host("SecurityOpt", []string{"no-new-privileges", "seccomp=unconfined"}),
		"can be written to":        host("ReadonlyRootfs", false),
		"has a network":            host("NetworkMode", "bridge"),
		"CPU limit is not set":     host("NanoCpus", 0),
		"memory limit is not set":  host("MemorySwap", 512<<20),
		"process limit is not set": host("PidsLimit", 0),
	} {
		t.Run(name, func(t *testing.T) {
			r.alter = alter
			_, err := r.Start(t.Context(), Options{Profile: box(), Image: image, Command: []string{"sh"}})
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Errorf("%v", err)
			}
			for start := time.Now(); r.count(t, r.Owner) != 0; time.Sleep(50 * time.Millisecond) {
				if time.Since(start) > 5*time.Second {
					t.Fatal("something is left")
				}
			}
		})
	}
	r.alter = nil
	if len(r.all) != 0 || r.reserved != 0 {
		t.Errorf("still reserved: %d", r.reserved)
	}
	if _, err := r.Start(t.Context(), Options{Profile: box(), Image: image, Command: []string{"no-such-program"}}); err == nil || !strings.Contains(err.Error(), "no-such-program") {
		t.Errorf("no such program: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r.alter = func(map[string]any) { cancel() } // just before the container is made
	if _, err := r.Start(ctx, Options{Profile: box(), Image: image, Command: []string{"sh"}}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled, but got %v", err)
	}
	if n := r.count(t, r.Owner); n != 0 {
		t.Errorf("%d containers are left", n)
	}
}
