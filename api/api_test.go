package api

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// Programs of others contain this package, so it brings nothing with it.
func TestAPIStandsAlone(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.ImportPath}}{{end}}", "specter/api").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != "specter/api" {
		t.Errorf("it needs\n%s", got)
	}
}

func TestOldKeyForm(t *testing.T) {
	want := Key{"p", "Role", "n"}
	for _, form := range []string{`{"Project":"p","Kind":"Role","Name":"n"}`, `{"project":"p","kind":"Role","name":"n"}`} {
		var k Key
		if err := json.Unmarshal([]byte(form), &k); err != nil || k != want {
			t.Errorf("%s: %+v %v", form, k, err)
		}
	}
	if b, _ := json.Marshal(want); string(b) != `{"project":"p","kind":"Role","name":"n"}` {
		t.Errorf("%s", b)
	}
}
