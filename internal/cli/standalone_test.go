package cli

import (
	"os/exec"
	"strings"
	"testing"
)

// specter calls the API like any other program, so nothing of the server is in it.
func TestSpecterHasNoServer(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "specter/cmd/specter").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range strings.Fields(string(out)) {
		for _, no := range []string{"specter/internal/control", "specter/internal/server", "specter/internal/host", "specter/internal/db", "specter/internal/sandbox", "specter/internal/audit", "specter/internal/gitrepo", "github.com/jackc/pgx", "ergo.services/"} {
			if strings.HasPrefix(p, no) {
				t.Errorf("it has %s", p)
			}
		}
	}
}
