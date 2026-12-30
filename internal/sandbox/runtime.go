package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"debug/elf"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"specter.dev/specter/internal/spec"
)

const ownerLabel, instanceLabel = "dev.specter.owner", "dev.specter.instance"

type Config struct {
	Address string // the socket of a rootless Docker or Podman, such as unix:///run/user/1000/docker.sock
	Owner   string // names this installation. Its leftovers are removed, and nobody else's
	Helper  string // the program that runs first in each sandbox; default: this one
	Dir     string // for sockets; default: a new one in the system's folder for temporary files
	Memory  int64  // that all sandboxes may reserve; default: three quarters of the machine's
}

// Runtime starts containers through the Docker Engine API, using only what
// Podman offers too.
type Runtime struct {
	Config
	instance string // tells its sandboxes from those of an earlier process
	http     *http.Client
	alter    func(map[string]any) // for tests: weakens a container's settings

	preparing sync.Mutex

	mu       sync.Mutex
	reserved int64
	all      map[*Sandbox]bool
	closed   bool
}

// Find returns the socket of the user's own Docker or Podman, or "".
func Find() string {
	run := os.Getenv("XDG_RUNTIME_DIR")
	for _, s := range []string{"docker.sock", "podman/podman.sock"} {
		if c, err := net.Dial("unix", filepath.Join(run, s)); run != "" && err == nil {
			c.Close()
			return "unix://" + filepath.Join(run, s)
		}
	}
	return ""
}

// Open connects to a container runtime.
func Open(ctx context.Context, c Config) (*Runtime, error) {
	socket, ok := strings.CutPrefix(c.Address, "unix://")
	if !ok || !filepath.IsAbs(socket) {
		return nil, fmt.Errorf("%q is not the address of a container runtime on this machine, such as unix:///run/user/1000/docker.sock", c.Address)
	}
	r := &Runtime{Config: c, instance: rand.Text(), all: map[*Sandbox]bool{}, http: &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "unix", socket)
		}}}}
	var version struct{ ApiVersion string }
	if err := r.call(ctx, "GET", "/version", nil, &version); err != nil {
		return nil, fmt.Errorf("the container runtime does not answer: %w", err)
	}
	if version.ApiVersion == "" {
		return nil, fmt.Errorf("%s does not speak the Docker Engine API", socket)
	}
	if r.Memory == 0 {
		total, err := machineMemory()
		if err != nil {
			return nil, err
		}
		r.Memory = total / 4 * 3
	}
	if r.Helper == "" {
		var err error
		if r.Helper, err = os.Executable(); err != nil {
			return nil, err
		}
	}
	if err := static(r.Helper); err != nil {
		return nil, err
	}
	if r.Dir == "" {
		r.Dir = filepath.Join(os.TempDir(), "sandbox-"+c.Owner)
	}
	// An earlier process may have left it. Only its owner can remove it.
	if err := os.RemoveAll(r.Dir); err != nil {
		return nil, err
	}
	if err := r.prepare(); err != nil {
		return nil, err
	}
	return r, nil
}

// prepare makes the folder and the helper in it, if they are missing. Programs
// that clean up temporary files may have removed them.
func (r *Runtime) prepare() error {
	r.preparing.Lock()
	defer r.preparing.Unlock()
	i, err := os.Lstat(r.Dir)
	if errors.Is(err, os.ErrNotExist) {
		if err = os.Mkdir(r.Dir, 0o700); err == nil {
			i, err = os.Lstat(r.Dir)
		}
	}
	if err != nil {
		return err
	}
	if !i.IsDir() || !own(i) || i.Mode().Perm() != 0o700 {
		return fmt.Errorf("the folder %s is not Specter's own", r.Dir)
	}
	// Mounts show where they come from, so a copy with a dull name is mounted.
	name := filepath.Join(r.Dir, "init")
	if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	os.Remove(name + ".new")
	if err := copyFile(name+".new", r.Helper); err != nil {
		return err
	}
	return os.Rename(name+".new", name)
}

func machineMemory() (int64, error) {
	b, err := os.ReadFile("/proc/meminfo")
	var kb int64
	if err == nil {
		_, err = fmt.Sscanf(string(b), "MemTotal: %d kB", &kb)
	}
	return kb << 10, err
}

// static checks that a program needs nothing from the image that it runs in.
func static(program string) error {
	f, err := elf.Open(program)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, p := range f.Progs {
		if p.Type == elf.PT_INTERP {
			return errors.New("build specterd with CGO_ENABLED=0 to use sandboxes")
		}
	}
	return nil
}

func copyFile(to, from string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Chmod(0o755), out.Close())
}

// apiError is a refusal by the runtime.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return e.Message }

func isStatus(err error, status int) bool {
	var e *apiError
	return errors.As(err, &e) && e.Status == status
}

func (r *Runtime) send(ctx context.Context, method, path string, body any) (*http.Response, error) {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://containers"+path, in)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := r.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 300 {
		defer res.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		var e struct{ Message string }
		if json.Unmarshal(b, &e) != nil || e.Message == "" {
			e.Message = fmt.Sprintf("the container runtime answered %s", res.Status)
		}
		return nil, &apiError{res.StatusCode, e.Message}
	}
	return res, nil
}

func (r *Runtime) call(ctx context.Context, method, path string, body, into any) error {
	res, err := r.send(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if into == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return err
	}
	return json.NewDecoder(res.Body).Decode(into)
}

type image struct {
	ID          string `json:"Id"`
	RepoDigests []string
	Config      struct {
		User            string
		Entrypoint, Cmd []string
		WorkingDir      string
	}
}

func (r *Runtime) inspect(ctx context.Context, name string) (i image, err error) {
	return i, r.call(ctx, "GET", "/images/"+name+"/json", nil, &i)
}

// repository is an image's name without its tag and digest.
func repository(name string) string {
	name, _, _ = strings.Cut(name, "@")
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name = name[:i]
	}
	return name
}

// Resolve returns a name that always means the same image, and gets the image
// if it is missing. Progress is told what happens, if that takes a while.
func (r *Runtime) Resolve(ctx context.Context, name string, progress func(string)) (string, error) {
	i, err := r.inspect(ctx, name)
	if isStatus(err, http.StatusNotFound) {
		if strings.HasPrefix(name, "sha256:") {
			return "", fmt.Errorf("the image %s, which was made on this machine, is gone", name)
		}
		if progress != nil {
			progress("Downloading the image " + name)
		}
		if err := r.pull(ctx, name); err != nil {
			return "", fmt.Errorf("cannot download the image %s: %w", name, err)
		}
		i, err = r.inspect(ctx, name)
	}
	if err != nil {
		return "", err
	}
	if strings.Contains(name, "@") {
		return name, nil
	}
	want := repository(name)
	for _, d := range i.RepoDigests {
		// Runtimes add what a short name leaves out, such as docker.io/library.
		if got := repository(d); got == want || strings.HasSuffix(got, "/"+want) || strings.HasSuffix(want, "/"+got) {
			return d, nil
		}
	}
	return i.ID, nil // it was never in a registry
}

func (r *Runtime) pull(ctx context.Context, name string) error {
	if !strings.Contains(name, "@") && repository(name) == name {
		name += ":latest" // without a tag, all of them would come
	}
	res, err := r.send(ctx, "POST", "/images/create?fromImage="+url.QueryEscape(name), nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	for d := json.NewDecoder(res.Body); ; {
		var line struct{ Error string }
		switch err := d.Decode(&line); {
		case err == io.EOF:
			return nil
		case err != nil:
			return err
		case line.Error != "":
			return errors.New(line.Error)
		}
	}
}

// Sweep removes what earlier processes of the same owner left behind.
func (r *Runtime) Sweep(ctx context.Context) (removed int, err error) {
	filter, _ := json.Marshal(map[string][]string{"label": {ownerLabel + "=" + r.Owner}})
	var all []struct {
		ID     string `json:"Id"`
		Labels map[string]string
	}
	if err := r.call(ctx, "GET", "/containers/json?all=1&filters="+url.QueryEscape(string(filter)), nil, &all); err != nil {
		return 0, err
	}
	for _, c := range all {
		if c.Labels[instanceLabel] == r.instance {
			continue
		}
		if e := r.remove(ctx, c.ID); e != nil {
			err = errors.Join(err, e)
		} else {
			removed++
		}
	}
	return removed, err
}

func (r *Runtime) remove(ctx context.Context, id string) error {
	err := r.call(ctx, "DELETE", "/containers/"+id+"?force=1&v=1", nil, nil)
	if isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusConflict) { // it is gone, or going
		return nil
	}
	return err
}

// ErrNoRoom means that a sandbox would reserve too much of the memory.
var ErrNoRoom = errors.New("there is no room for another sandbox")

func (r *Runtime) reserve(s *Sandbox) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("Specter is stopping")
	}
	if r.reserved+s.memory > r.Memory {
		return fmt.Errorf("%w: it needs %v of memory, and %v of %v are taken", ErrNoRoom, spec.Size(s.memory), about(r.reserved), about(r.Memory))
	}
	r.reserved += s.memory
	r.all[s] = true
	return nil
}

// about rounds down to whole mebibytes.
func about(n int64) spec.Size { return spec.Size(n >> 20 << 20) }

func (r *Runtime) release(s *Sandbox) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.all[s] {
		delete(r.all, s)
		r.reserved -= s.memory
	}
}

// closeTime is how long Close waits for sandboxes that are being started.
const closeTime = 15 * time.Second

// Close ends all sandboxes.
func (r *Runtime) Close() error {
	r.mu.Lock()
	r.closed = true
	var all []*Sandbox
	for s := range r.all {
		all = append(all, s)
	}
	r.mu.Unlock()
	var wg sync.WaitGroup
	errs := make([]error, len(all))
	for i, s := range all {
		wg.Go(func() {
			s.cancel()
			select {
			case <-s.ready:
				errs[i] = s.Close()
			case <-time.After(closeTime):
				errs[i] = errors.New("a sandbox is still being started; the next start of specterd removes it")
			}
		})
	}
	wg.Wait()
	return errors.Join(append(errs, os.RemoveAll(r.Dir))...)
}
