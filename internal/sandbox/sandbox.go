package sandbox

import (
	"archive/tar"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"specter.dev/specter/internal/secret"
	"specter.dev/specter/internal/spec"
)

type Options struct {
	Profile   spec.SandboxProfile
	Image     string            // from Resolve
	Command   []string          // empty: the image's
	Args      []string          // empty: the image's, unless there is a command
	Env       map[string]string // secrets; never seen by the container runtime
	Files     map[string][]byte // secrets by path; held in memory
	Artifacts string            // the folder to collect from, or empty
	Known     *secret.Scrubber  // what must not show in logs and errors; may be nil
}

// Events are things that went wrong since they were last asked for.
type Events struct {
	OutOfMemory, DiskFull bool
	Denied                []string // destinations as host:port
}

// Sandbox is one running container.
type Sandbox struct {
	r      *Runtime
	memory int64
	id     string        // of the container
	cancel func()        // the start
	ready  chan struct{} // closed when the start has ended, well or not. Before, only the start uses the fields
	dir    string
	l      *net.UnixListener
	proxy  *Proxy
	routed *routed // connections for the proxy

	control *net.UnixConn
	orders  *json.Encoder
	stdio   *net.UnixConn
	log     tail

	expected chan *net.UnixConn // connections besides those for the proxy
	answers  chan answer
	files    chan *net.UnixConn
	wanted   atomic.Bool // files
	ordering sync.Mutex  // one order at a time

	done    chan struct{}
	ended   sync.Once
	closing sync.Once
	err     error // of closing
}

const (
	connectTime = 30 * time.Second // for the first process to appear
	maxProxied  = 512              // connections of one sandbox
	maxFiles    = 1000             // in one collection
	maxAnswer   = 64 << 10
)

// Start runs a command in a new container, after the container has shown that
// it is as restricted as it must be. ctx limits only the start.
func (r *Runtime) Start(ctx context.Context, o Options) (_ *Sandbox, err error) {
	i, err := r.inspect(ctx, o.Image)
	if err != nil {
		return nil, err
	}
	command := slices.Concat(o.Command, o.Args)
	if len(o.Command) == 0 {
		args := o.Args
		if len(args) == 0 {
			args = i.Config.Cmd
		}
		command = slices.Concat(i.Config.Entrypoint, args)
	}
	if len(command) == 0 {
		return nil, fmt.Errorf("the image %s does not say what to run, so the tool server needs a command", o.Image)
	}
	b := make([]byte, 6)
	rand.Read(b)
	s := &Sandbox{r: r, memory: int64(o.Profile.Resources.Memory), dir: filepath.Join(r.Dir, hex.EncodeToString(b)),
		proxy: &Proxy{Network: o.Profile.Network}, routed: &routed{next: make(chan net.Conn), done: make(chan struct{})},
		expected: make(chan *net.UnixConn), ready: make(chan struct{}), log: tail{known: o.Known}, answers: make(chan answer, 1), files: make(chan *net.UnixConn, 1), done: make(chan struct{})}
	ctx, s.cancel = context.WithCancel(ctx)
	defer s.cancel()
	if err := r.reserve(s); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			s.Close()
		}
		close(s.ready)
	}()
	if err := r.prepare(); err != nil {
		return nil, err
	}
	if err := os.Mkdir(s.dir, 0o755); err != nil {
		return nil, err
	}
	socket := filepath.Join(s.dir, "s")
	if s.l, err = net.ListenUnix("unix", &net.UnixAddr{Name: socket, Net: "unix"}); err != nil {
		return nil, err
	}
	if err := os.Chmod(socket, 0o666); err != nil { // the folder above is closed to others
		return nil, err
	}
	go s.accept()
	go s.proxy.Serve(s.routed)

	body, writable := r.container(o, i, s.dir)
	if r.alter != nil {
		r.alter(body)
	}
	// Even if the caller gives up, the answer is needed to remove what was made.
	making, cancelMaking := context.WithTimeout(context.WithoutCancel(ctx), 2*connectTime)
	defer cancelMaking()
	var made struct {
		ID string `json:"Id"`
	}
	if err := r.call(making, "POST", "/containers/create", body, &made); err != nil {
		return nil, fmt.Errorf("cannot create a container: %w", err)
	}
	s.id = made.ID
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := r.call(making, "POST", "/containers/"+s.id+"/start", nil, nil); err != nil {
		return nil, fmt.Errorf("cannot start a container: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, connectTime)
	defer cancel()
	if s.control, err = s.expect(ctx); err != nil {
		return nil, fmt.Errorf("the container did not come up: %w", err)
	}
	stop := context.AfterFunc(ctx, func() { s.control.Close() })
	in := json.NewDecoder(io.LimitReader(s.control, 64<<10))
	var found report
	if err := in.Decode(&found); err != nil {
		return nil, fmt.Errorf("the container did not come up: %w", err)
	}
	uid, err := peerUID(s.control)
	if err != nil {
		return nil, err
	}
	if err := check(found, uid, os.Getuid(), o.Profile.Resources); err != nil {
		return nil, fmt.Errorf("the container runtime does not enforce a restriction: %w", err)
	}
	env := maps.Clone(o.Profile.Env)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, o.Env)
	s.orders = json.NewEncoder(s.control)
	if err := s.orders.Encode(setup{command, env, o.Files, o.Artifacts, writable}); err != nil {
		return nil, err
	}
	go s.read()
	for _, c := range []**net.UnixConn{&s.stdio, nil} {
		got, err := s.expect(ctx)
		if err != nil {
			select {
			case a := <-s.answers:
				problem, _ := o.Known.Text(a.Problem)
				return nil, fmt.Errorf("cannot run the command: %s", clip(problem))
			default:
				return nil, fmt.Errorf("cannot run the command: %w", err)
			}
		}
		if c != nil {
			*c = got
		} else {
			go func() {
				io.Copy(&s.log, got)
				got.Close()
			}()
		}
	}
	if !stop() {
		return nil, ctx.Err()
	}
	return s, nil
}

// container describes a container for the Docker Engine API.
func (r *Runtime) container(o Options, i image, dir string) (body map[string]any, writable []string) {
	res := o.Profile.Resources
	tmpfs := map[string]string{}
	for _, d := range []string{"/tmp", "/home", o.Artifacts} {
		if d != "" {
			tmpfs[d] = fmt.Sprintf("size=%d,mode=1777,nosuid,nodev", int64(res.Disk))
			writable = append(writable, d)
		}
	}
	for f := range o.Files {
		tmpfs[path.Dir(f)] = "size=1m,mode=1777,nosuid,nodev,noexec"
	}
	user := i.Config.User
	if name, _, _ := strings.Cut(user, ":"); name == "" || name == "root" || strings.Trim(name, "0") == "" {
		user = "1000:1000"
	}
	work := i.Config.WorkingDir
	if work == "" || work == "/home" || strings.HasPrefix(work, "/home/") {
		work = "/home" // which is new and empty
	}
	shm := int64(res.Shm)
	if shm == 0 {
		shm = min(64<<20, int64(res.Disk))
	}
	return map[string]any{
		"Image": o.Image, "Entrypoint": []string{insideDir + "/init", InitArg}, "Cmd": []string{},
		"User": user, "WorkingDir": work, "Env": []string{"HOME=/home"},
		"Labels": map[string]string{ownerLabel: r.Owner, instanceLabel: r.instance},
		"HostConfig": map[string]any{
			"NetworkMode": "none", "IpcMode": "private", "ReadonlyRootfs": true, "AutoRemove": true,
			"CapDrop": []string{"ALL"}, "SecurityOpt": []string{"no-new-privileges"},
			"NanoCpus": int64(res.CPU) * 1e6, "Memory": int64(res.Memory), "MemorySwap": int64(res.Memory),
			"PidsLimit": res.Pids, "ShmSize": shm, "Tmpfs": tmpfs,
			"Binds":     []string{filepath.Join(r.Dir, "init") + ":" + insideDir + "/init:ro", dir + ":" + insideDir + "/io:ro"},
			"LogConfig": map[string]any{"Type": "none"},
		},
	}, append(writable, "/dev/shm")
}

// check compares what the first process found with what must be so.
func check(r report, peer, self int, want spec.Resources) error {
	var quota, period int64
	fmt.Sscan(r.CPU, &quota, &period)
	number := func(n int64) string { return strconv.FormatInt(n, 10) }
	switch fields := strings.Fields(r.UIDMap); {
	case r.Problem != "":
		return errors.New(clip(r.Problem))
	case r.UID == 0 || peer == 0:
		return errors.New("it runs as root")
	case len(fields) == 3 && fields[0] == "0" && fields[1] == "0" || peer == self || peer == r.UID:
		return errors.New("it has no user namespace. Specter needs a rootless Docker or Podman")
	case len(r.Capabilities) > 0:
		return fmt.Errorf("it holds capabilities (%s)", clip(strings.Join(r.Capabilities, ", ")))
	case !r.NoNewPrivs:
		return errors.New("it can gain privileges")
	case !r.Seccomp:
		return errors.New("system calls are not filtered")
	case !r.ReadOnlyRoot:
		return errors.New("its root folder can be written to")
	case len(r.Interfaces) > 0:
		return fmt.Errorf("it has a network (%s)", clip(strings.Join(r.Interfaces, ", ")))
	case period <= 0 || quota*1000 != int64(want.CPU)*period:
		return errors.New("the CPU limit is not set")
	case r.Memory != number(int64(want.Memory)) || r.Swap != "" && r.Swap != "0":
		return errors.New("the memory limit is not set")
	case r.Pids != number(want.Pids):
		return errors.New("the process limit is not set")
	}
	return nil
}

func clip(s string) string {
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return strings.ToValidUTF8(s, "?")
}

// accept sorts the connections that the sandbox opens. The first process opens
// the first three before anything else runs, so nothing can take their place.
func (s *Sandbox) accept() {
	order, slots := []byte{forControl, forStdio, forErrors}, make(chan struct{}, maxProxied)
	for {
		c, err := s.l.AcceptUnix()
		if err != nil {
			return
		}
		use := make([]byte, 1)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(c, use); err != nil {
			c.Close()
			continue
		}
		c.SetReadDeadline(time.Time{})
		to := s.expected
		switch {
		case len(order) > 0 && use[0] == order[0]:
			order = order[1:]
		case len(order) > 0:
			to = nil
		case use[0] == forFiles:
			if s.wanted.CompareAndSwap(true, false) {
				s.files <- c
				continue
			}
			to = nil
		case use[0] == forProxy:
			select {
			case slots <- struct{}{}:
				s.routed.hand(&counted{UnixConn: c, free: func() { <-slots }})
				continue
			default:
				to = nil
			}
		default:
			to = nil
		}
		if to == nil {
			c.Close()
			continue
		}
		select {
		case to <- c:
		case <-s.done:
			c.Close()
		}
	}
}

func (s *Sandbox) expect(ctx context.Context) (*net.UnixConn, error) {
	select {
	case c := <-s.expected:
		return c, nil
	case <-s.done:
		return nil, errors.New("it ended at once")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// read passes on answers until the sandbox ends.
func (s *Sandbox) read() {
	defer s.end()
	limited := &io.LimitedReader{R: s.control}
	in := json.NewDecoder(limited)
	for {
		limited.N = maxAnswer
		var a answer
		if in.Decode(&a) != nil {
			return
		}
		if a.Exited {
			s.end()
			continue
		}
		select {
		case s.answers <- a:
		default: // nobody asked
		}
		if a.Problem != "" {
			return
		}
	}
}

func (s *Sandbox) end() { s.ended.Do(func() { close(s.done) }) }

// Done is closed when the command has ended. Files can still be collected.
func (s *Sandbox) Done() <-chan struct{} { return s.done }

// Stdio returns the command's standard output and input.
func (s *Sandbox) Stdio() (io.ReadCloser, io.WriteCloser) {
	return struct {
			io.Reader
			io.Closer
		}{s.stdio, closer(func() error { return nil })}, struct {
			io.Writer
			io.Closer
		}{s.stdio, closer(s.stdio.CloseWrite)}
}

type closer func() error

func (c closer) Close() error { return c() }

// Log returns the end of what the command wrote to standard error.
func (s *Sandbox) Log() string { return s.log.String() }

// Collect passes on files that are new or changed since the last time. What
// they hold and are called was chosen inside, except that names stay relative.
func (s *Sandbox) Collect(ctx context.Context, each func(name string, size int64, r io.Reader) error) error {
	s.ordering.Lock()
	defer s.ordering.Unlock()
	select {
	case c := <-s.files: // of an earlier call that gave up
		c.Close()
	default:
	}
	s.wanted.Store(true)
	if err := s.orders.Encode(order{Collect: true}); err != nil {
		return err
	}
	var c *net.UnixConn
	select {
	case c = <-s.files:
	case <-time.After(connectTime):
		return errors.New("the sandbox does not answer")
	case <-ctx.Done():
		return ctx.Err()
	}
	defer c.Close()
	defer context.AfterFunc(ctx, func() { c.Close() })()
	in := tar.NewReader(c)
	for n := 0; ; n++ {
		h, err := in.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if n == maxFiles {
			return fmt.Errorf("there are more than %d new files", maxFiles)
		}
		if h.Typeflag != tar.TypeReg || !filepath.IsLocal(h.Name) {
			continue
		}
		if err := each(path.Clean(h.Name), h.Size, in); err != nil {
			return err
		}
	}
}

// Events asks what went wrong since the last call.
func (s *Sandbox) Events(ctx context.Context) (Events, error) {
	s.ordering.Lock()
	defer s.ordering.Unlock()
	e := Events{Denied: s.proxy.Denied()}
	select {
	case <-s.answers: // of an earlier call that gave up
	default:
	}
	if err := s.orders.Encode(order{Events: true}); err != nil {
		return e, err
	}
	select {
	case a := <-s.answers:
		e.OutOfMemory, e.DiskFull = a.OutOfMemory, a.DiskFull
		return e, nil
	case <-time.After(connectTime):
		return e, errors.New("the sandbox does not answer")
	case <-ctx.Done():
		return e, ctx.Err()
	}
}

// Close ends the sandbox and removes everything of it.
func (s *Sandbox) Close() error {
	s.closing.Do(func() {
		if s.l != nil {
			s.l.Close()
		}
		if s.control != nil {
			s.control.Close()
		}
		if s.stdio != nil {
			s.stdio.Close()
		}
		s.end()
		s.routed.Close()
		if s.id != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s.err = s.r.remove(ctx, s.id)
		}
		s.err = errors.Join(s.err, os.RemoveAll(s.dir))
		s.r.release(s)
	})
	return s.err
}

// tail keeps the end of a text, and shows it without secrets.
type tail struct {
	known *secret.Scrubber
	mu    sync.Mutex
	b     []byte
	cut   bool // at the beginning
}

const maxLog = 4 << 10

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := maxLog + t.known.Longest()
	t.cut = t.cut || len(t.b)+len(p) > kept
	t.b = append(t.b, p[max(0, len(p)-kept):]...)
	t.b = slices.Clone(t.b[max(0, len(t.b)-kept):])
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text, _ := t.known.Text(string(t.b))
	if t.cut { // the first bytes may be the rest of a secret
		text = text[min(len(text), t.known.Longest()):]
	}
	return strings.ToValidUTF8(text[max(0, len(text)-maxLog):], "?")
}

// routed is a listener for connections that were accepted elsewhere.
type routed struct {
	next chan net.Conn
	done chan struct{}
	once sync.Once
}

func (l *routed) hand(c net.Conn) {
	select {
	case l.next <- c:
	case <-l.done:
		c.Close()
	}
}

func (l *routed) Accept() (net.Conn, error) {
	select {
	case c := <-l.next:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *routed) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *routed) Addr() net.Addr { return &net.UnixAddr{Name: "sandbox", Net: "unix"} }

// counted gives its place free when it closes.
type counted struct {
	*net.UnixConn
	once sync.Once
	free func()
}

func (c *counted) Close() error {
	c.once.Do(c.free)
	return c.UnixConn.Close()
}
