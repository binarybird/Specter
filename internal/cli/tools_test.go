package cli

import (
	"errors"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/host"
	"specter.dev/specter/internal/server"
	testserver "specter.dev/specter/internal/testmcp/server"
)

func TestToolsCommands(t *testing.T) {
	pool := dbtest.New(t)
	c := control.New(pool, t.TempDir())
	if err := c.Open(t.Context()); err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(server.New(c, "tok", func() {}, slog.New(slog.DiscardHandler), host.NewStarter(nil, errors.New("no socket here"))))
	defer api.Close()
	t.Setenv("SPECTER_SERVER", api.URL)
	t.Setenv("SPECTER_TOKEN", "tok")
	outside := new(testserver.Server)
	text := "Says\nit. Not a-long-token."
	outside.Description.Store(&text)
	remote := httptest.NewServer(outside.Handler())
	defer remote.Close()

	path := filepath.Join(t.TempDir(), "servers.yaml")
	os.WriteFile(path, []byte(`apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: db}
spec: {keys: [password]}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: outside}
spec:
  remote: {url: "`+remote.URL+`", auth: {secretRef: {name: db, key: password}}}
  tools: [{name: say, effect: read}]
---
apiVersion: specter/v1alpha1
kind: SandboxProfile
metadata: {name: box}
spec:
  image: example.com/x
  resources: {cpu: 1, memory: 256Mi, disk: 64Mi, pids: 100}
  network: {default: deny}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: inside}
spec: {local: {profileRef: box}}
`), 0o600)
	want(t, specter("apply", "-f", path), 0, "4 objects created")
	want(t, specter("tools"), 2, "list, test or accept")
	want(t, specter("tools", "list", "nobody"), 1, "nobody")
	want(t, specter("tools", "list", "outside"), 0, "say   read    not seen", "specter tools test outside")
	want(t, specter("tools", "test", "outside"), 1, "SecretNotSet")
	want(t, given("a-long-token", "secret", "set", "db", "password"), 0)
	r := specter("tools", "test", "outside")
	want(t, r, 0, "Starting outside", "It answers after", "say      read    Says\n", "write    write")
	if strings.Contains(r.out, "a-long-token") {
		t.Error(r.out)
	}
	if all, err := audit.List(t.Context(), pool, audit.Filter{Stream: "default", Action: "tool.tested"}); err != nil || len(all) != 2 || all[0].Outcome+all[1].Outcome != "failedsucceeded" && all[1].Outcome+all[0].Outcome != "failedsucceeded" {
		t.Errorf("%+v %v", all, err)
	}

	t.Run("without runtime", func(t *testing.T) {
		want(t, specter("tools", "test", "inside"), 1, "inside does not work", "no socket here")
	})

	// What agents saw, one description after another.
	see := func(accepted bool, hash, description string) {
		t.Helper()
		if _, err := pool.Exec(t.Context(), `INSERT INTO tool_definitions (server_uid, revision, name, hash, description, schema, seen_at, accepted_at)
			SELECT uid, revision, 'say', $1, $2, '{"type":"object"}', clock_timestamp(), CASE WHEN $3 THEN clock_timestamp() END FROM objects WHERE name = 'outside'`, hash, description, accepted); err != nil {
			t.Fatal(err)
		}
	}
	see(true, "h1", "Says it.\nTwice.")
	want(t, specter("tools", "list", "outside"), 0, "say   read    accepted  Says it.\n")
	want(t, specter("tools", "accept", "outside"), 0, "No tool of outside has changed.")
	see(false, "h2", "Says it to all.")
	want(t, specter("tools", "list", "outside"), 0, "say   read    changed", "accept outside --dry-run")
	shown := []string{"say\n  old description:\n    Says it.\n    Twice.\n  new description:\n    Says it to all.\n"}
	want(t, specter("tools", "accept", "outside", "--dry-run"), 0, append(shown, "Nothing is accepted yet.")...)
	want(t, specter("tools", "accept", "outside", "look"), 1, "look of outside has not changed")
	want(t, specter("tools", "accept", "outside", "say"), 0, append(shown, "Accepted: say.")...)
	want(t, specter("tools", "list", "outside"), 0, "accepted  Says it to all.")
}
