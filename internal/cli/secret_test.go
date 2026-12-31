package cli

import (
	"bytes"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/server"
)

func startOpened(t *testing.T) {
	t.Helper()
	c := control.New(dbtest.New(t), t.TempDir())
	if err := c.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(server.New(c, "tok", func() {}, slog.New(slog.DiscardHandler), nil))
	t.Cleanup(s.Close)
	t.Setenv("SPECTER_SERVER", s.URL)
	t.Setenv("SPECTER_TOKEN", "tok")
}

func given(input string, args ...string) result {
	var out, errs bytes.Buffer
	code := Main(args, strings.NewReader(input), &out, &errs)
	return result{code, out.String(), errs.String()}
}

func TestSecretCommands(t *testing.T) {
	startOpened(t)
	path := filepath.Join(t.TempDir(), "secret.yaml")
	os.WriteFile(path, []byte(`apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: db}
spec:
  keys: [user, password]
  values: {host: db.internal}
  derived: {url: "https://{{user}}:{{password}}@{{host}}"}
`), 0o600)
	want(t, specter("apply", "-f", path), 0, "1 object created")
	wantExactly(t, given("somebody\n", "secret", "set", "db", "user"), "db.user is set\n")
	wantExactly(t, specter("secret", "show", "db"), `KEY       KIND     CONTENT
user      stored   set
password  stored   not set
host      plain    db.internal
url       derived  https://{{user}}:{{password}}@{{host}}

Used by: nothing
`)
	want(t, specter("secret", "check", "db"), 1, "url cannot be built: SecretNotSet: password")
	want(t, given("hunter2", "secret", "set", "db", "password"), 1, "under 8 characters", "--allow-short")
	want(t, given("1234567\n\n", "secret", "set", "db", "password"), 0) // one line break belongs to the value
	want(t, given("hunter2", "secret", "set", "db", "password", "--allow-short"), 0, "db.password is set")
	wantExactly(t, specter("secret", "check", "db"), "url can be built\n")
	want(t, given("", "secret", "set", "db", "user"), 1, "the value is empty")
	want(t, given(strings.Repeat("a", 64<<10)+"\n", "secret", "set", "big", "k"), 0)
	want(t, given(strings.Repeat("a", 64<<10+1)+"\n", "secret", "set", "big", "k"), 1, "over 64 KiB")
	if r := given("", "secret", "set", "db", "user", "my-secret-value"); r.code != 2 || strings.Contains(r.err+r.out, "my-secret") {
		t.Errorf("a value as an argument: %+v", r)
	}
	want(t, given("a new secret", "secret", "set", "anthropic-key", "apiKey"), 0, "anthropic-key.apiKey is set") // makes the secret
	want(t, specter("get", "secrets"), 0, "anthropic-key", "db")
	want(t, specter("secret", "check", "anthropic-key"), 0, "there are no derived keys")
	r := specter("get", "secret", "db", "-o", "yaml")
	want(t, r, 0, "password: true", "ValuesSet")
	os.WriteFile(path, []byte(r.out), 0o600)
	want(t, specter("apply", "-f", path), 0, "1 object unchanged")
}

func TestRunWithoutSecret(t *testing.T) {
	startOpened(t)
	b, err := os.ReadFile("../spec/testdata/one-agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "team.yaml")
	os.WriteFile(path, []byte("apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: anthropic-key}\nspec: {keys: [apiKey]}\n---\n"+
		strings.Replace(string(b), "provider: anthropic\n", "provider: anthropic\n  auth: {secretRef: {name: anthropic-key, key: apiKey}}\n", 1)), 0o600)
	want(t, specter("apply", "-f", path), 0)
	r := specter("run", "solo", "Say hello")
	want(t, r, 0)
	want(t, specter("run", "show", strings.TrimSpace(r.out)), 0, "Failed: SecretNotSet: anthropic-key.apiKey")
	want(t, specter("secret", "show", "anthropic-key"), 0, "Used by: ModelEndpoint scripted")
}
