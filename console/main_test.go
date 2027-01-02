package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/creack/pty"
)

// run gives what the console prints, with or without a terminal.
func run(t *testing.T, terminal bool, args ...string) (int, string) {
	t.Helper()
	in, out := file(t), file(t)
	if terminal {
		a, b, err := pty.Open()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { a.Close(); b.Close() })
		in, out = b, b
	}
	var errs bytes.Buffer
	code := start(args, in, out, &errs)
	if terminal {
		return code, errs.String()
	}
	b, _ := os.ReadFile(out.Name())
	return code, string(b) + errs.String()
}

func file(t *testing.T) *os.File {
	f, err := os.Create(filepath.Join(t.TempDir(), "f"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

func TestStart(t *testing.T) {
	t.Chdir(t.TempDir())
	old := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"version":"0.9","api":"v1","features":["later"]}`))
	}))
	t.Cleanup(old.Close)
	for _, tt := range []struct {
		terminal      bool
		server, token string
		args          string
		code          int
		says          string
	}{
		{false, "", "", "--help", 0, "--project NAME"},
		{false, "", "", "help", 0, "--project NAME"},
		{false, "", "", "--colour", 2, "colour"},
		{false, "", "", "runs", 2, `"runs"`},
		{false, "", "", "", 1, "needs a terminal"},
		{true, "", "", "", 1, "there is no token"},
		{true, "http://127.0.0.1:1", "tok", "", 1, "127.0.0.1:1"},
		{true, old.URL, "tok", "", 1, "version 0.9, which cannot tell what changes"},
	} {
		t.Setenv("SPECTER_SERVER", tt.server)
		t.Setenv("SPECTER_TOKEN", tt.token)
		if code, said := run(t, tt.terminal, strings.Fields(tt.args)...); code != tt.code || !strings.Contains(said, tt.says) {
			t.Errorf("%q: returned %d, and said %s", tt.args, code, said)
		}
	}
}

// The console must stay possible for anybody to write: it uses nothing of
// Specter but the two public packages.
func TestImports(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Fields(string(out)) {
		if strings.HasPrefix(p, "specter/") && p != "specter/api" && p != "specter/client" {
			t.Errorf("it imports %s", p)
		}
	}
}
