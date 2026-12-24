package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The README's commands must work as written, in order.
func TestQuickstart(t *testing.T) {
	root, _ := filepath.Abs("../..")
	readme, err := os.ReadFile(filepath.Join(root, "README"))
	if err != nil {
		t.Fatal(err)
	}
	var commands []string
	for _, m := range regexp.MustCompile(`(?m)^\$ (.*)$`).FindAllStringSubmatch(string(readme), -1) {
		commands = append(commands, m[1])
	}
	dir := t.TempDir()
	for from, to := range map[string]string{bin: "bin", filepath.Join(root, "examples"): "examples"} {
		if err := os.Symlink(from, filepath.Join(dir, to)); err != nil {
			t.Fatal(err)
		}
	}
	var name string
	output := map[string]string{}
	for _, c := range commands {
		switch {
		case strings.HasPrefix(c, "go build"):
			continue // TestMain did it
		case strings.HasPrefix(c, "./bin/specterd"):
			t.Chdir(dir)
			if !strings.HasPrefix(c, "./bin/specterd dev --script examples/one-agent/script.yaml") {
				t.Fatalf("unexpected: %s", c)
			}
			d := specterd(t, ".specter", "examples/one-agent/script.yaml")
			defer d.stop()
			continue
		}
		c = strings.ReplaceAll(c, "RUN", name)
		cmd := exec.Command("bash", "-c", c)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", c, err, out)
		}
		output[strings.Join(strings.Fields(c)[1:3], " ")] = string(out)
		if m := regexp.MustCompile(`hello-[a-z0-9]{6}`).FindString(string(out)); m != "" {
			name = m
		}
	}
	if out := output["run hello"]; !strings.Contains(out, "Succeeded") || !strings.Contains(out, "Welcome") {
		t.Errorf("run printed:\n%s", out)
	}
	if out := output["usage "+name]; !regexp.MustCompile(`tokens\s+600\b`).MatchString(out) {
		t.Errorf("usage printed:\n%s", out)
	}
	var order []string
	for _, a := range regexp.MustCompile(`(run|task)\.(created|finished)`).FindAllString(output["audit list"], -1) {
		order = append(order, a)
	}
	if !slices.Equal(order, []string{"run.created", "task.created", "task.finished", "run.finished"}) {
		t.Errorf("audit printed:\n%s", output["audit list"])
	}
}
