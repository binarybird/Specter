// Package image puts the test server into a container image.
package image

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Runtime is the address of the container runtime for tests, which are skipped
// without one.
func Runtime(t *testing.T) string {
	t.Helper()
	address := os.Getenv("SPECTER_TEST_CONTAINERS")
	if address == "" {
		t.Skip("set SPECTER_TEST_CONTAINERS to the socket of a rootless Docker or Podman")
	}
	return address
}

// Build makes a static program from a package.
func Build(t *testing.T, pkg string) string {
	t.Helper()
	name := filepath.Join(t.TempDir(), "program")
	cmd := exec.Command("go", "build", "-o", name, pkg)
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s", out)
	}
	return name
}

// Load makes an image that holds only the test server, as /testmcp, and removes
// it after the test.
func Load(t *testing.T) string {
	t.Helper()
	program, err := os.ReadFile(Build(t, "specter.dev/specter/internal/testmcp"))
	if err != nil {
		t.Fatal(err)
	}
	var files bytes.Buffer
	w := tar.NewWriter(&files)
	if err := w.WriteHeader(&tar.Header{Name: "testmcp", Mode: 0o755, Size: int64(len(program))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(program); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	socket := strings.TrimPrefix(Runtime(t), "unix://")
	c := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}}
	send := func(method, path string, body io.Reader) error {
		r, err := http.NewRequest(method, "http://runtime/v1.41"+path, body)
		if err != nil {
			return err
		}
		res, err := c.Do(r)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err == nil && (res.StatusCode >= 300 || strings.Contains(string(b), `"error"`)) {
			err = fmt.Errorf("%s: %s", res.Status, b)
		}
		return err
	}
	name := "localhost/specter-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	if err := send("POST", "/images/create?fromSrc=-&tag=test&repo="+url.QueryEscape(name), &files); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := send("DELETE", "/images/"+name+":test?force=true", nil); err != nil {
			t.Error(err)
		}
	})
	return name + ":test"
}
