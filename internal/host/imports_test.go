package host

import (
	"os/exec"
	"slices"
	"strings"
	"testing"

	"specter.dev/specter/internal/audit"
)

func TestOnlyActorImportsErgo(t *testing.T) {
	out, err := exec.Command("go", "list", "-f", `{{.ImportPath}} {{join .Imports " "}} {{join .TestImports " "}}`, "specter.dev/specter/...").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	found := false
	for line := range strings.Lines(string(out)) {
		name, imports, _ := strings.Cut(line, " ")
		if !strings.Contains(imports, "ergo.services/") {
			continue
		}
		if name == "specter.dev/specter/internal/actor" {
			found = true
		} else {
			t.Errorf("%s imports Ergo", name)
		}
	}
	if !found {
		t.Error("the check no longer finds the package that uses Ergo")
	}
}

func TestToolsDeclareAudit(t *testing.T) {
	for _, tool := range slices.Concat(taskTools, assignTools, messageTools) {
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
