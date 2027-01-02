package main

import (
	"bufio"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/charmbracelet/x/vt"
	"github.com/creack/pty"
	"golang.org/x/term"
)

// slow is an agent that is never done.
const slow = `  - match: "Your role: Writes short welcome"
    text: I look around first.
    usage: {tokens: 100}
  - match: "Your role: Writes short welcome"
    text: I am still thinking.
    delay: 4s
    usage: {tokens: 100}
  - match: "Your role: Writes short welcome"
    text: I see what you mean.
    delay: 1s
    usage: {tokens: 100}
  - match: "Your role: Writes short welcome"
    text: This never comes.
    delay: 1h
`

// machine is a folder with the programs, the examples and a specterd.
type machine struct {
	*testing.T
	dir, address string
	daemon       *exec.Cmd
}

func (m *machine) env() []string {
	env := []string{"TERM=xterm-256color", "PATH=" + filepath.Join(m.dir, "bin") + ":" + os.Getenv("PATH")}
	for _, e := range os.Environ() {
		if !strings.HasPrefix(e, "SPECTER_") && !strings.HasPrefix(e, "PATH=") && !strings.HasPrefix(e, "TERM=") {
			env = append(env, e)
		}
	}
	return env
}

func (m *machine) specter(args ...string) string {
	m.Helper()
	c := exec.Command(filepath.Join(m.dir, "bin", "specter"), args...)
	c.Dir, c.Env = m.dir, m.env()
	out, err := c.CombinedOutput()
	if err != nil {
		m.Fatalf("specter %q: %v\n%s", args, err, out)
	}
	return string(out)
}

func (m *machine) start() {
	m.Helper()
	m.daemon = exec.Command(filepath.Join(m.dir, "bin", "specterd"), "dev", "--data", ".specter", "--listen", m.address, "--script", "script.yaml")
	m.daemon.Dir, m.daemon.Env, m.daemon.Stderr = m.dir, m.env(), os.Stderr
	out, _ := m.daemon.StdoutPipe()
	if err := m.daemon.Start(); err != nil {
		m.Fatal(err)
	}
	ready := make(chan bool, 1)
	go func() {
		defer close(ready)
		for s := bufio.NewScanner(out); s.Scan(); {
			if strings.Contains(s.Text(), "listening on ") {
				ready <- true
			}
		}
	}()
	select {
	case ok := <-ready:
		if !ok {
			m.Fatal("specterd ended instead of starting")
		}
	case <-time.After(time.Minute):
		m.Fatal("specterd did not start")
	}
}

func (m *machine) stop(s syscall.Signal) {
	m.daemon.Process.Signal(s)
	m.daemon.Wait()
}

// tty is a terminal with a program in it.
type tty struct {
	*testing.T
	screen *vt.SafeEmulator
	keys   *os.File
}

func (x *tty) until(what string, ok func(screen string) bool) {
	x.Helper()
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		s := x.screen.String()
		if ok(s) {
			return
		}
		if time.Now().After(end) {
			x.Fatalf("never %s:\n%s", what, s)
		}
	}
}

func (x *tty) shows(parts ...string) {
	x.Helper()
	for _, p := range parts {
		x.until("shows "+p, func(s string) bool { return strings.Contains(s, p) })
	}
}

func (x *tty) types(s string) {
	x.Helper()
	if _, err := io.WriteString(x.keys, s); err != nil {
		x.Fatal(err)
	}
}

// back presses Esc, and waits until the path ends as it should. Keys that
// follow Esc at once would mean something else.
func (x *tty) back(path string) {
	x.Helper()
	x.types("\x1b")
	x.until("goes back to "+path, func(s string) bool {
		lines := strings.Split(s, "\n")
		return len(lines) > 1 && strings.HasSuffix(strings.TrimSpace(lines[1]), path)
	})
}

func TestTerminal(t *testing.T) {
	m := &machine{T: t, dir: t.TempDir()}
	bin := filepath.Join(m.dir, "bin") + "/"
	for _, args := range [][]string{{"build", "-C", "..", "-o", bin, "./cmd/..."}, {"build", "-o", bin, "."}} {
		if out, err := exec.Command("go", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	if err := os.CopyFS(filepath.Join(m.dir, "examples"), os.DirFS("../examples")); err != nil {
		t.Fatal(err)
	}
	script, err := os.ReadFile("../examples/shared-work/script.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.dir, "script.yaml"), []byte(strings.Replace(string(script), "replies:\n", "replies:\n"+slow, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	m.address = l.Addr().String()
	l.Close()
	m.start()
	t.Cleanup(func() { m.stop(syscall.SIGTERM) })
	m.specter("apply", "-f", "examples/shared-work/team.yaml")
	m.specter("apply", "-f", "examples/one-agent/team.yaml")
	m.specter("workspace", "push", "notes", "examples/shared-work/files")

	keys, screen, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer keys.Close()
	defer screen.Close()
	pty.Setsize(screen, &pty.Winsize{Rows: 40, Cols: 140})
	before, err := term.GetState(int(screen.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(filepath.Join(m.dir, "bin", "specter"), "console")
	c.Dir, c.Env = m.dir, m.env()
	c.Stdin, c.Stdout, c.Stderr = screen, screen, screen
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	left := make(chan error, 1)
	go func() { left <- c.Wait() }()
	t.Cleanup(func() { syscall.Kill(-c.Process.Pid, syscall.SIGKILL) })
	x := &tty{t, vt.NewSafeEmulator(140, 40), keys}
	go io.Copy(x.screen, keys)
	go io.Copy(keys, x.screen) // what a terminal answers

	// A whole run, from its start to its end.
	x.shows("No runs yet", "live")
	x.types(":run study \"What does the garden need?\"\r")
	x.shows("has started in project default", "TASKS", "reader-0", "Running")
	x.shows("RESULT", "four things", "Succeeded")
	x.types("/reader-0\rG\r") // not its task, which comes first
	x.shows("reader-0 (following)", "Marked as done")
	x.types("g")
	x.shows("work_claim")

	// What it left in the workspace, which main does not have yet.
	x.back("(2 of 16: reader-0)")
	x.types("\x1b")
	x.shows("WORKSPACES")
	x.types("/1 commit\r\r")
	x.shows("records in findings", "the files as the run sees them")
	x.types("/changes\r\r")
	x.shows("+++ b/")
	x.back("(1 of 7: changes)")
	x.types("/history\r\r")
	x.shows("history (", "MESSAGE", "lead-0")
	x.types("\r")
	x.shows("+++ b/")
	x.back("history (2)")
	x.back("(1 of 7: history)")
	x.types("/findings\r\r")
	x.shows("The soil drains badly.")
	x.types(":workspaces\r")
	x.shows("notes")
	x.types(":audit\r")
	x.shows("run.finished", "succeeded")
	x.types(":usage\r")
	x.shows("TOKENS", "study-")

	// An agent that gets a message, a server that is killed, and a run that is
	// cancelled.
	x.types(":run hello Welcome a new member\r")
	x.shows("has started", "greeter-0")
	x.types("/greeter-0\rG\r")
	x.shows("I look around first.")
	x.types("@Mention the library.\r")
	x.shows("greeter-0 has the message", "Mention the library.")
	m.stop(syscall.SIGKILL)
	x.shows("connection lost", "I look around first.")
	m.start()
	x.shows("live")
	x.back("greeter-0)")
	x.types(":cancel\r")
	x.shows("an agent cannot be cancelled")
	x.types("g:cancel\r") // the task is above the agent
	x.shows("Cancel the task")
	x.types("n")
	x.shows("Nothing was changed")

	x.types(":run hello Once more\r")
	x.shows("has started", "greeter-0")
	x.types(":runs\r")
	x.shows("Runs (3)")
	x.types("g:cancel\r") // the newest is the first
	x.shows("Cancel the run hello-")
	x.types("y")
	x.shows("is cancelled", "Cancelled")

	// Leaving changes nothing, and gives the terminal back.
	x.types("q")
	select {
	case err := <-left:
		if err != nil {
			t.Errorf("the console ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the console does not end")
	}
	after, err := term.GetState(int(screen.Fd()))
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Errorf("the terminal is not as it was: %+v, %+v, %v", before, after, err)
	}
	if out := m.specter("run", "list"); !strings.Contains(out, "Running") || !strings.Contains(out, "Succeeded") || strings.Count(out, "Cancelled") != 1 {
		t.Errorf("after leaving:\n%s", out)
	}
}
