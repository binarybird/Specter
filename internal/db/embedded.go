package db

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	embedded "github.com/fergusstrange/embedded-postgres"
)

const embeddedVersion = "17"

// Embedded starts PostgreSQL with its files in dir. The first start on a
// machine downloads it.
func Embedded(ctx context.Context, dir string) (string, func() error, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", nil, err
	}
	// Links are resolved, because stopLeftover compares this with a process's own folder.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return "", nil, err
	}
	unlock, err := lock(filepath.Join(dir, "lock"))
	if err != nil {
		return "", nil, fmt.Errorf("the data directory %s is in use by another process", dir)
	}
	fail := func(err error) (string, func() error, error) {
		unlock()
		return "", nil, fmt.Errorf("start PostgreSQL: %w", err)
	}

	data := filepath.Join(dir, "data")
	// The library deletes a data directory whose version differs.
	if entries, err := os.ReadDir(data); err == nil && len(entries) > 0 {
		v, err := os.ReadFile(filepath.Join(data, "PG_VERSION"))
		if err != nil {
			return fail(fmt.Errorf("%s holds files that are not a complete database; move it away to start afresh", data))
		}
		if v := strings.TrimSpace(string(v)); v != embeddedVersion {
			return fail(fmt.Errorf("%s was made by PostgreSQL version %s, and this program uses %s", data, v, embeddedVersion))
		}
	}
	if err := stopLeftover(ctx, data); err != nil {
		return fail(err)
	}
	password, err := Secret(filepath.Join(dir, "db-password"))
	if err != nil {
		return fail(err)
	}
	programs, unpacked, err := programs()
	if err != nil {
		return fail(err)
	}
	var pg *embedded.EmbeddedPostgres
	var port int
	for range 5 {
		if port, err = FreePort(); err != nil {
			break
		}
		var log bytes.Buffer
		pg = embedded.NewDatabase(embedded.DefaultConfig().Version(embedded.V17).
			Port(uint32(port)).Username("postgres").Password(password).
			DataPath(data).RuntimePath(filepath.Join(dir, "runtime")).BinariesPath(programs).
			StartParameters(map[string]string{"listen_addresses": "127.0.0.1", "unix_socket_directories": "", "max_connections": "200"}).
			StartTimeout(time.Minute).Logger(&log))
		if err = pg.Start(); err == nil || !taken(port) {
			break
		}
		// Another program was quicker to use the port.
	}
	unpacked(err == nil)
	if err != nil {
		return fail(err)
	}
	u := url.URL{Scheme: "postgres", User: url.UserPassword("postgres", password), Host: fmt.Sprintf("127.0.0.1:%d", port),
		Path: "/postgres", RawQuery: "sslmode=disable"}
	return u.String(), func() error { defer unlock(); return pg.Stop() }, nil
}

// programs finds the shared folder for PostgreSQL's programs. If they are not
// there yet, it returns holding a lock, so that one process unpacks them.
// The caller reports whether that worked.
func programs() (dir string, unpacked func(ok bool), err error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", nil, err
	}
	base = filepath.Join(base, "specter")
	if err := os.MkdirAll(base, 0o700); err != nil {
		return "", nil, err
	}
	dir = filepath.Join(base, "postgres-"+string(embedded.V17))
	marker := dir + ".complete"
	f, err := os.OpenFile(dir+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return "", nil, err
	}
	if _, err := os.Stat(marker); err == nil {
		f.Close()
		return dir, func(bool) {}, nil
	}
	if err := os.RemoveAll(dir); err != nil { // left half-unpacked by an interrupted start
		f.Close()
		return "", nil, err
	}
	return dir, func(ok bool) {
		if ok {
			os.WriteFile(marker, nil, 0o600)
		}
		f.Close()
	}, nil
}

// Secret reads a random value from a private file, creating it if needed.
func Secret(path string) (string, error) {
	if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
		return strings.TrimSpace(string(b)), nil
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	s := hex.EncodeToString(b)
	return s, os.WriteFile(path, []byte(s+"\n"), 0o600)
}

func lock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}

func taken(port int) bool {
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err == nil {
		l.Close()
	}
	return err != nil
}

// FreePort is a variable for tests.
var FreePort = func() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// stopLeftover stops a PostgreSQL that outlived a killed specterd. It holds the
// directory lock, so no live specterd is using it. The process must be running
// in this data directory, in case its number now belongs to something else.
func stopLeftover(ctx context.Context, data string) error {
	b, err := os.ReadFile(filepath.Join(data, "postmaster.pid"))
	if err != nil {
		return nil
	}
	first, _, _ := strings.Cut(string(b), "\n")
	pid, err := strconv.Atoi(strings.TrimSpace(first))
	if err != nil || pid <= 1 {
		return nil
	}
	ours := func() bool {
		cwd, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid))
		return err == nil && cwd == data
	}
	if !ours() {
		return nil
	}
	if err := syscall.Kill(pid, syscall.SIGINT); err != nil { // SIGINT: a fast, clean shutdown
		return err
	}
	for range 300 {
		if !ours() {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("process %d from an earlier run did not stop", pid)
}
