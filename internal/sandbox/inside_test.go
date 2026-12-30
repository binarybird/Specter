//go:build linux

package sandbox

import (
	"archive/tar"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test program can also be a first process, or a specterd that is killed.
func TestMain(m *testing.M) {
	switch {
	case os.Getenv("TEST_SOCKET") != "":
		if err := inside(os.Getenv("TEST_SOCKET"), report{UID: 7}); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case os.Getenv("TEST_HOLD") != "":
		hold()
	}
	os.Exit(m.Run())
}

type helper struct {
	t       *testing.T
	l       *net.UnixListener
	control *net.UnixConn
	in      *json.Decoder
	exited  chan error
	pid     int
}

func (h *helper) accept(use byte) *net.UnixConn {
	h.t.Helper()
	h.l.SetDeadline(time.Now().Add(10 * time.Second))
	c, err := h.l.AcceptUnix()
	if err != nil {
		h.t.Fatal(err)
	}
	b := make([]byte, 1)
	if io.ReadFull(c, b); b[0] != use {
		h.t.Fatalf("got a connection for %q, want %q", b, use)
	}
	return c
}

func startHelper(t *testing.T) *helper {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "s")
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "TEST_SOCKET="+socket)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	h := &helper{t: t, l: l, exited: make(chan error, 1), pid: cmd.Process.Pid}
	go func() { h.exited <- cmd.Wait() }()
	t.Cleanup(func() { cmd.Process.Kill() })
	h.control = h.accept(forControl)
	h.in = json.NewDecoder(h.control)
	var r report
	if err := h.in.Decode(&r); err != nil || r.UID != 7 {
		t.Fatalf("%+v %v", r, err)
	}
	return h
}

func (h *helper) send(v any) {
	if err := json.NewEncoder(h.control).Encode(v); err != nil {
		h.t.Fatal(err)
	}
}

func (h *helper) collect() map[string]string {
	h.t.Helper()
	h.send(order{Collect: true})
	c := h.accept(forFiles)
	defer c.Close()
	got := map[string]string{}
	for in := tar.NewReader(c); ; {
		f, err := in.Next()
		if err == io.EOF {
			return got
		}
		if err != nil {
			h.t.Fatal(err)
		}
		b, err := io.ReadAll(in)
		if err != nil {
			h.t.Fatal(err)
		}
		got[f.Name] = string(b)
	}
}

func TestInside(t *testing.T) {
	h := startHelper(t)
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "password")
	h.send(setup{Command: []string{"sh", "-c", `echo "$PASSWORD $(cat ` + secret + `) $HTTPS_PROXY"; echo oops >&2; while read line; do eval "$line"; done; exit 3`},
		Env: map[string]string{"PASSWORD": "p1"}, Files: map[string][]byte{secret: []byte("p2")}, Artifacts: dir})
	stdio, errs := h.accept(forStdio), h.accept(forErrors)
	b := make([]byte, 100)
	n, _ := stdio.Read(b)
	if got := string(b[:n]); got != "p1 p2 http://127.0.0.1:3128\n" {
		t.Errorf("output %q", got)
	}
	if n, _ := errs.Read(b); string(b[:n]) != "oops\n" {
		t.Errorf("errors %q", b[:n])
	}
	if i, err := os.Stat(secret); err != nil || i.Mode() != 0o400 {
		t.Errorf("%v %v", i.Mode(), err)
	}

	// The command has the same user as the first process, and must not read or change it.
	for _, f := range []string{"mem", "environ"} {
		if c, err := os.Open(fmt.Sprintf("/proc/%d/%s", h.pid, f)); err == nil && os.Getuid() != 0 {
			c.Close()
			t.Errorf("the first process's %s can be read", f)
		}
	}

	big := strings.Repeat("0123456789abcdef", 200_000)
	write := func(name, text string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	os.Mkdir(filepath.Join(dir, "sub"), 0o700)
	os.Symlink("/etc/passwd", filepath.Join(dir, "link"))
	os.Symlink("/etc", filepath.Join(dir, "folder"))
	write("sub/big.png", big)
	write("a.txt", "one")
	if got := h.collect(); len(got) != 2 || got["sub/big.png"] != big || got["a.txt"] != "one" {
		t.Errorf("%d files", len(got))
	}
	if got := h.collect(); len(got) != 0 {
		t.Errorf("sent again: %v", got)
	}
	write("a.txt", "two")
	os.Rename(filepath.Join(dir, "sub/big.png"), filepath.Join(dir, "moved.png"))
	if got := h.collect(); len(got) != 2 || got["moved.png"] != big || got["a.txt"] != "two" {
		t.Errorf("%d files after changes", len(got))
	}

	c, err := net.Dial("tcp", proxyPort)
	if err != nil {
		t.Fatal(err)
	}
	io.WriteString(c, "to the proxy")
	p := h.accept(forProxy)
	if n, _ := p.Read(b); string(b[:n]) != "to the proxy" {
		t.Errorf("%q", b[:n])
	}
	h.send(order{Events: true})
	var a answer
	if err := h.in.Decode(&a); err != nil || a != (answer{}) {
		t.Errorf("%+v %v", a, err)
	}

	// Files can be collected after the command has ended.
	write("last.txt", "last")
	stdio.CloseWrite()
	if err := h.in.Decode(&a); err != nil || !a.Exited {
		t.Errorf("%+v %v", a, err)
	}
	if got := h.collect(); got["last.txt"] != "last" {
		t.Errorf("%v", got)
	}
	h.control.Close()
	if err := <-h.exited; err != nil {
		t.Error(err)
	}
}

func TestInsideEndsWithHost(t *testing.T) {
	h := startHelper(t)
	pid := filepath.Join(t.TempDir(), "pid")
	h.send(setup{Command: []string{"sh", "-c", "echo $$ > " + pid + "; echo ready; exec sleep 100"}})
	h.accept(forStdio).Read(make([]byte, 6))
	b, err := os.ReadFile(pid)
	if err != nil {
		t.Fatal(err)
	}
	h.control.Close()
	select {
	case <-h.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("still there")
	}
	time.Sleep(100 * time.Millisecond)
	if b, err := os.ReadFile("/proc/" + strings.TrimSpace(string(b)) + "/stat"); err == nil && !strings.Contains(string(b), ") Z ") {
		t.Errorf("the command still runs: %s", b)
	}
}

func TestInsideCannotStart(t *testing.T) {
	h := startHelper(t)
	h.send(setup{Command: []string{"no-such-program"}})
	var a answer
	if err := h.in.Decode(&a); err != nil || !strings.Contains(a.Problem, "no-such-program") {
		t.Errorf("%+v %v", a, err)
	}
}
