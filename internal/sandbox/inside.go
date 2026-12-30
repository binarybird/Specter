//go:build linux

package sandbox

import (
	"archive/tar"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Inside is the first process of a sandbox. It returns the exit status.
func Inside() int {
	if err := inside(socketPath, findOut()); err != nil {
		fmt.Fprintln(os.Stderr, "sandbox:", err)
		return 125
	}
	return 0
}

func connect(socket string, use byte) (*net.UnixConn, error) {
	c, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: socket, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if _, err := c.Write([]byte{use}); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func inside(socket string, r report) error {
	control, err := connect(socket, forControl)
	if err != nil {
		return err
	}
	defer control.Close()
	// The command will have the same user. Without this it could, on some
	// machines, take over this process, or read the secrets out of it.
	const setDumpable = 4
	if _, _, e := syscall.RawSyscall(syscall.SYS_PRCTL, setDumpable, 0, 0); e != 0 {
		return e
	}
	out, in := json.NewEncoder(control), json.NewDecoder(control)
	if err := out.Encode(r); err != nil {
		return err
	}
	var s setup
	if err := in.Decode(&s); err != nil {
		return err // the host did not like the report
	}
	pid, err := start(socket, s)
	if err != nil {
		out.Encode(answer{Problem: err.Error()})
		return err
	}
	ended := make(chan struct{})
	go func() {
		wait(pid)
		close(ended)
	}()
	var mu sync.Mutex // for out
	say := func(a answer) {
		mu.Lock()
		defer mu.Unlock()
		out.Encode(a)
	}
	orders := make(chan order)
	go func() {
		defer close(orders)
		for {
			var o order
			if in.Decode(&o) != nil {
				return
			}
			orders <- o
		}
	}()
	sent := map[string]fileState{}
	kills := outOfMemory()
	exited := ended
	for {
		select {
		case o, ok := <-orders:
			if !ok {
				syscall.Kill(pid, syscall.SIGKILL) // for tests; when this process ends, all others do
				return nil
			}
			if o.Collect {
				if c, err := connect(socket, forFiles); err == nil {
					collect(c, s.Artifacts, sent)
					c.Close()
				}
			}
			if o.Events {
				now := outOfMemory()
				say(answer{OutOfMemory: now > kills, DiskFull: slices.ContainsFunc(s.Writable, full)})
				kills = now
			}
		case <-exited:
			// The host may still want files and events. It ends the sandbox.
			exited = nil
			say(answer{Exited: true})
		}
	}
}

// start sets up what the command needs, and starts it.
func start(socket string, s setup) (pid int, err error) {
	for name, content := range s.Files {
		if err := os.WriteFile(name, content, 0o400); err != nil {
			return 0, err
		}
	}
	l, err := net.Listen("tcp", proxyPort)
	if err != nil {
		return 0, err
	}
	go forward(l, socket)
	env := map[string]string{}
	for _, e := range os.Environ() {
		k, v, _ := strings.Cut(e, "=")
		env[k] = v
	}
	maps.Copy(env, s.Env)
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		env[k], env[strings.ToLower(k)] = "http://"+proxyPort, "http://"+proxyPort
	}
	env["NO_PROXY"], env["no_proxy"] = "localhost,127.0.0.1,::1", "localhost,127.0.0.1,::1"
	var list []string
	for _, k := range slices.Sorted(maps.Keys(env)) {
		list = append(list, k+"="+env[k])
	}
	program, err := exec.LookPath(s.Command[0])
	if err != nil {
		return 0, err
	}
	stdio, err := connect(socket, forStdio)
	if err != nil {
		return 0, err
	}
	errorsTo, err := connect(socket, forErrors)
	if err != nil {
		return 0, err
	}
	var theirs, ours [3]*os.File
	for i := range theirs {
		r, w, err := os.Pipe()
		if err != nil {
			return 0, err
		}
		if theirs[i], ours[i] = w, r; i == 0 {
			theirs[i], ours[i] = r, w
		}
	}
	p, err := os.StartProcess(program, s.Command, &os.ProcAttr{Env: list, Files: theirs[:]})
	if err != nil {
		return 0, err
	}
	for _, f := range theirs {
		f.Close()
	}
	// If memory runs out, a child has to go, not this process.
	os.WriteFile(fmt.Sprintf("/proc/%d/oom_score_adj", p.Pid), []byte("500"), 0)
	go func() {
		io.Copy(ours[0], stdio)
		ours[0].Close()
	}()
	go func() {
		io.Copy(stdio, ours[1])
		stdio.CloseWrite()
	}()
	go func() {
		io.Copy(errorsTo, ours[2])
		errorsTo.Close()
	}()
	return p.Pid, nil
}

// wait collects ended processes, including those whose parents are gone,
// until the command itself ends.
func wait(pid int) {
	for ended := false; ; {
		got, err := syscall.Wait4(-1, nil, 0, nil)
		if got == pid && !ended {
			ended = true
			return
		}
		if err != nil && !errors.Is(err, syscall.EINTR) {
			return
		}
	}
}

func forward(l net.Listener, socket string) {
	for {
		c, err := l.Accept()
		if err != nil {
			time.Sleep(50 * time.Millisecond) // too many open files; some will close
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		go func() {
			defer c.Close()
			up, err := connect(socket, forProxy)
			if err != nil {
				return
			}
			defer up.Close()
			go func() {
				io.Copy(up, c)
				up.CloseWrite()
			}()
			io.Copy(c, up)
		}()
	}
}

type fileState struct {
	size  int64
	time  time.Time
	inode uint64
}

// collect sends regular files that are new or changed since the last time.
func collect(to io.Writer, dir string, sent map[string]fileState) error {
	out := tar.NewWriter(to)
	if dir != "" {
		root, err := os.OpenRoot(dir)
		if err != nil {
			return err
		}
		defer root.Close()
		fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			f, err := root.Open(name)
			if err != nil {
				return nil
			}
			defer f.Close()
			i, err := f.Stat()
			if err != nil || !i.Mode().IsRegular() {
				return nil
			}
			now := fileState{i.Size(), i.ModTime(), i.Sys().(*syscall.Stat_t).Ino}
			if sent[name] == now {
				return nil
			}
			if err := out.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: now.size, Format: tar.FormatPAX}); err != nil {
				return err
			}
			n, _ := io.CopyN(out, f, now.size)
			if n < now.size { // it is being written to; the next time has all of it
				_, err = io.CopyN(out, zeros{}, now.size-n)
				return err
			}
			sent[name] = now
			return nil
		})
	}
	return out.Close()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func outOfMemory() (n int) {
	b, _ := os.ReadFile("/sys/fs/cgroup/memory.events")
	for line := range strings.Lines(string(b)) {
		if v, ok := strings.CutPrefix(line, "oom_kill "); ok {
			n, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	return n
}

func full(dir string) bool {
	var s syscall.Statfs_t
	return syscall.Statfs(dir, &s) == nil && s.Blocks > 0 && (s.Bavail*100 < s.Blocks || s.Files > 0 && s.Ffree == 0)
}

func findOut() report {
	r := report{UID: os.Getuid()}
	text := func(name string) string {
		b, err := os.ReadFile(name)
		if err != nil && !os.IsNotExist(err) {
			r.Problem = err.Error()
		}
		return strings.TrimSpace(string(b))
	}
	r.UIDMap = text("/proc/self/uid_map")
	for line := range strings.Lines(text("/proc/self/status")) {
		k, v, _ := strings.Cut(line, ":")
		switch v = strings.TrimSpace(v); {
		case strings.HasPrefix(k, "Cap") && strings.Trim(v, "0") != "":
			r.Capabilities = append(r.Capabilities, k)
		case k == "NoNewPrivs":
			r.NoNewPrivs = v == "1"
		case k == "Seccomp":
			r.Seccomp = v == "2"
		}
	}
	var s syscall.Statfs_t
	if err := syscall.Statfs("/", &s); err != nil {
		r.Problem = err.Error()
	}
	r.ReadOnlyRoot = s.Flags&1 != 0 // ST_RDONLY
	all, err := net.Interfaces()
	if err != nil {
		r.Problem = err.Error()
	}
	for _, i := range all {
		if i.Flags&net.FlagUp != 0 && i.Flags&net.FlagLoopback == 0 {
			r.Interfaces = append(r.Interfaces, i.Name)
		}
	}
	const cgroup = "/sys/fs/cgroup"
	r.CPU, r.Memory, r.Pids = text(filepath.Join(cgroup, "cpu.max")), text(filepath.Join(cgroup, "memory.max")), text(filepath.Join(cgroup, "pids.max"))
	r.Swap = text(filepath.Join(cgroup, "memory.swap.max"))
	return r
}

// own reports whether a file belongs to this user.
func own(i os.FileInfo) bool {
	s, ok := i.Sys().(*syscall.Stat_t)
	return ok && int(s.Uid) == os.Getuid()
}

// peerUID is the user at the other end of a socket, as this process sees it.
func peerUID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	if cerr := raw.Control(func(fd uintptr) {
		cred, err = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); cerr != nil {
		return 0, cerr
	}
	if err != nil {
		return 0, err
	}
	return int(cred.Uid), nil
}
