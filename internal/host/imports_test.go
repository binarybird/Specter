package host

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"specter.dev/specter/internal/audit"
)

func TestOnlyActorImportsErgo(t *testing.T) {
	onlyOne(t, "ergo.services/", "specter.dev/specter/internal/actor")
}

func TestOnlyProviderImportsSDK(t *testing.T) {
	onlyOne(t, "github.com/anthropics/", "specter.dev/specter/internal/provider")
}

// onlyOne checks that one package of Specter imports a library, and no other.
func onlyOne(t *testing.T, library, user string) {
	t.Helper()
	out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}} {{join .TestImports " "}}`, "specter.dev/specter/...").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	found := false
	for line := range strings.Lines(string(out)) {
		name, imports, _ := strings.Cut(line, " ")
		if !strings.Contains(imports, library) {
			continue
		}
		if name == user {
			found = true
		} else {
			t.Errorf("%s imports %s", name, library)
		}
	}
	if !found {
		t.Error("the check no longer finds the package that uses " + library)
	}
}

func TestToolsDeclareAudit(t *testing.T) {
	for _, tool := range allTools {
		if tool.AuditActions == nil { // an empty list says that it records nothing
			t.Errorf("%s declares no audit actions", tool.Name)
		}
		for _, a := range tool.AuditActions {
			if _, ok := audit.Actions[a]; !ok {
				t.Errorf("%s declares unknown action %s", tool.Name, a)
			}
		}
	}
}

func TestBlockingDeclaresTheEnd(t *testing.T) { // in a run that is not interactive
	for _, tool := range allTools {
		if tool.Name == "task_block" && !(slices.Contains(tool.AuditActions, "task.finished") && slices.Contains(tool.AuditActions, "run.finished")) {
			t.Errorf("%s declares %v", tool.Name, tool.AuditActions)
		}
	}
}
