// Package test holds tests of Specter as a whole.
package test

import (
	"bytes"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"specter/internal/apitest"
	"specter/internal/cli"
	"specter/internal/control"
	"specter/internal/db/dbtest"
	"specter/internal/server"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

// A program outside this module can use the packages api and client, and needs
// nothing else.
func TestConsumer(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "consumer")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = "consumer"
	build.Env = append(os.Environ(), "GOPROXY=off", "GOFLAGS=-mod=readonly", "GOWORK=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	url := apitest.Server(t, server.New(control.New(dbtest.New(t), t.TempDir()), "tok", func() {}, slog.New(slog.DiscardHandler), nil)).URL
	t.Setenv("SPECTER_SERVER", url)
	t.Setenv("SPECTER_TOKEN", "tok")
	def := filepath.Join(t.TempDir(), "run.yaml")
	if err := os.WriteFile(def, []byte("apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: small, task: {input: {text: Say hello}}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"../internal/spec/testdata/small-team.yaml", def} {
		var out bytes.Buffer
		if code := cli.Main([]string{"apply", "-f", f}, strings.NewReader(""), &out, &out); code != 0 {
			t.Fatal(out.String())
		}
	}
	run := func(token string) (string, error) {
		c := exec.Command(bin)
		c.Env = append(os.Environ(), "SPECTER_SERVER="+url, "SPECTER_TOKEN="+token)
		out, err := c.CombinedOutput()
		return string(out), err
	}
	out, err := run("tok")
	if err != nil || !strings.Contains(out, "r1 Running") {
		t.Errorf("%v\n%s", err, out)
	}
	if out, err := run("wrong"); err == nil || !strings.Contains(out, "Unauthenticated") {
		t.Errorf("%v\n%s", err, out)
	}
}
