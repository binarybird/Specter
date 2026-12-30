// Package image puts the test server into a container image.
package image

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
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
	address := Runtime(t)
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
	name := "localhost/specter-" + strings.ToLower(strings.ReplaceAll(t.Name(), "/", "-"))
	if err := call(address, "POST", "/images/create?fromSrc=-&tag=test&repo="+url.QueryEscape(name), &files, nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := call(address, "DELETE", "/images/"+name+":test?force=true", nil, nil); err != nil {
			t.Error(err)
		}
	})
	return name + ":test"
}

// Count tells how many containers have a label.
func Count(t *testing.T, label string) int {
	t.Helper()
	var all []json.RawMessage
	filter, _ := json.Marshal(map[string][]string{"label": {label}})
	if err := call(Runtime(t), "GET", "/containers/json?all=1&filters="+url.QueryEscape(string(filter)), nil, &all); err != nil {
		t.Fatal(err)
	}
	return len(all)
}

func call(address, method, path string, body io.Reader, into any) error {
	socket := strings.TrimPrefix(address, "unix://")
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return new(net.Dialer).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	r, err := http.NewRequest(method, "http://runtime/v1.41"+path, body)
	if err != nil {
		return err
	}
	if body != nil {
		r.Header.Set("Content-Type", "application/json")
		if _, archive := body.(*bytes.Buffer); archive {
			r.Header.Set("Content-Type", "application/x-tar")
		}
	}
	res, err := (&http.Client{Transport: transport}).Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode >= 300 || strings.Contains(string(b), `"error"`) {
		return fmt.Errorf("%s: %s", res.Status, b)
	}
	if into == nil {
		return nil
	}
	return json.Unmarshal(b, into)
}

// Leave makes a container as a program that was killed does.
func Leave(t *testing.T, image, label string) {
	t.Helper()
	key, value, _ := strings.Cut(label, "=")
	b, _ := json.Marshal(map[string]any{"Image": image, "Cmd": []string{"/testmcp"}, "Labels": map[string]string{key: value}})
	if err := call(Runtime(t), "POST", "/containers/create", bytes.NewReader(b), nil); err != nil {
		t.Fatal(err)
	}
}
