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

// quickstart runs a document's commands as written, from one start of specterd
// to the next. It returns what each printed, by its first two words.
func quickstart(t *testing.T, document, script string) (output map[string]string) {
	t.Helper()
	return quickstartWith(t, document, script, func(string) {})
}

// typed is what commands read that ask for a value.
const typed = "sk-typed-by-a-user"

// quickstartWith may change a copy of the examples first. Without a script,
// specterd calls real models.
func quickstartWith(t *testing.T, document, script string, edit func(examples string)) (output map[string]string) {
	t.Helper()
	root, _ := filepath.Abs("../..")
	text, err := os.ReadFile(filepath.Join(root, document))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(bin, filepath.Join(dir, "bin")); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dir, "examples"), os.DirFS(filepath.Join(root, "examples"))); err != nil {
		t.Fatal(err)
	}
	edit(filepath.Join(dir, "examples"))
	start := "./bin/specterd dev"
	if script != "" {
		start += " --script " + script
		script = filepath.Join(root, script)
	}
	var name string
	started := false
	output = map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\$ (.*)$`).FindAllStringSubmatch(string(text), -1) {
		c := m[1]
		if strings.HasPrefix(c, "./bin/specterd") {
			if started {
				break // the next example
			}
			if c != start {
				continue
			}
			d := specterd(t, filepath.Join(dir, ".specter"), script)
			t.Cleanup(d.stop)
			started = true
			continue
		}
		if !started {
			continue
		}
		c = strings.ReplaceAll(c, "RUN", name)
		cmd := exec.Command("bash", "-c", c)
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader(typed + "\n")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s: %v\n%s", c, err, out)
		}
		output[strings.Join(strings.Fields(m[1])[1:3], " ")] = string(out)
		if name == "" && strings.HasPrefix(c, "./bin/specter run ") {
			name = strings.Fields(string(out))[0]
		}
	}
	if !started {
		t.Fatalf("%s does not have %q", document, start)
	}
	return output
}

func audited(output string) []string {
	return regexp.MustCompile(`(run|task|review|message)\.[a-zA-Z]+`).FindAllString(output, -1)
}

func TestQuickstart(t *testing.T) {
	t.Parallel()
	output := quickstart(t, "docs/usage/quick-start.md", "examples/one-agent/script.yaml")
	if out := output["run hello"]; !strings.Contains(out, "Succeeded") || !strings.Contains(out, "Welcome") {
		t.Errorf("run printed:\n%s", out)
	}
	if out := output["usage RUN"]; !regexp.MustCompile(`tokens\s+600\b`).MatchString(out) {
		t.Errorf("usage printed:\n%s", out)
	}
	if got := audited(output["audit list"]); !slices.Equal(got, []string{"run.created", "task.created", "task.finished", "run.finished"}) {
		t.Errorf("audit printed:\n%s", output["audit list"])
	}
}

func TestReadme(t *testing.T) {
	t.Parallel()
	output := quickstart(t, "README.md", "examples/one-agent/script.yaml")
	if out := output["run hello"]; !strings.Contains(out, "Succeeded") || !strings.Contains(out, "Welcome") {
		t.Errorf("run printed:\n%s", out)
	}
}

func headings(file string) string {
	if filepath.Ext(file) != ".md" {
		return ""
	}
	b, _ := os.ReadFile(file)
	return string(b)
}

// Links between the documents, and to pictures and headings, lead somewhere.
func TestLinks(t *testing.T) {
	t.Parallel()
	root, _ := filepath.Abs("../..")
	files, _ := filepath.Glob(filepath.Join(root, "docs", "*", "*.md"))
	files = append(files, filepath.Join(root, "README.md"))
	read := func(file string) string {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Error(err)
		}
		return string(b)
	}
	code := regexp.MustCompile("(?s)```.*?```")
	heading := regexp.MustCompile(`(?m)^#+ (.*)$`)
	dropped := regexp.MustCompile(`[^\p{L}\p{N} _-]`)
	for _, file := range files {
		for _, m := range regexp.MustCompile(`\]\(([^)\s]+)\)`).FindAllStringSubmatch(code.ReplaceAllString(read(file), ""), -1) {
			path, anchor, _ := strings.Cut(m[1], "#")
			if strings.Contains(m[1], ":") {
				continue // another site
			}
			to := file
			if path != "" {
				to = filepath.Join(filepath.Dir(file), path)
			}
			if _, err := os.Stat(to); err != nil {
				t.Errorf("%s: %v", file, err)
				continue
			}
			found := anchor == ""
			for _, h := range heading.FindAllStringSubmatch(code.ReplaceAllString(headings(to), ""), -1) {
				found = found || strings.ReplaceAll(dropped.ReplaceAllString(strings.ToLower(h[1]), ""), " ", "-") == anchor
			}
			if !found {
				t.Errorf("%s: %s has no heading %s", file, to, anchor)
			}
		}
	}
}

func TestTeamQuickstart(t *testing.T) {
	t.Parallel()
	output := quickstart(t, "docs/usage/teams.md", "examples/small-team/script.yaml")
	for command, parts := range map[string][]string{
		"run notes":           {"  origins  InReview  ", "  root  Running  ", "Succeeded", "five seconds"},
		"run show":            {"  uses", "Succeeded", "/gatherer-2"},
		"task show":           {"A marine clock", "2 of 3 results", "workshop accounts"},
		"agent transcript":    {"Name the source", "approve"},
		"contacts RUN/lead-0": {"gatherer", "ask (text)"},
		"usage RUN":           {" 4300 "}, // the script's total
	} {
		for _, p := range parts {
			if !strings.Contains(output[command], p) {
				t.Errorf("%s lacks %q:\n%s", command, p, output[command])
			}
		}
	}
	if strings.Contains(output["contacts RUN/lead-0"], "checker") {
		t.Errorf("contacts:\n%s", output["contacts RUN/lead-0"])
	}
	want := []string{"run.created", "task.created", "task.created", "task.created", "task.created", "task.finished", "task.finished",
		"review.requested", "review.decided", "review.requested", "review.decided", "task.finished", "task.finished", "run.finished"}
	if got := audited(output["audit list"]); !slices.Equal(got, want) {
		t.Errorf("audited %v\nnot     %v", got, want)
	}
}

func TestSharedWorkQuickstart(t *testing.T) {
	t.Parallel()
	output := quickstart(t, "docs/usage/teams.md", "examples/shared-work/script.yaml")
	for command, parts := range map[string][]string{
		"workspace push": {"4 files sent to notes: 4 added"},
		"run study":      {"  checker-0  changed ", "  lead-0  made 1 commit in notes", "Succeeded", "four things"},
		"run show":       {"AGENT", "/lead-0     notes      1 "},
	} {
		for _, p := range parts {
			if !strings.Contains(output[command], p) {
				t.Errorf("%s lacks %q:\n%s", command, p, output[command])
			}
		}
	}
	for command, want := range map[string]map[string]int{
		"workspace work":      {"done": 4, "claimed": 0, "/sources/": 4, "as evidence": 4},
		"workspace records":   {"changed by": 4, `"confirmed":true`: 4, "revision 2": 4},
		"workspace artifacts": {"Quotation from": 4, "text/plain": 4},
		"workspace diff":      {"+++ ": 1, "+++ b/reports/summary.md": 1},
		"workspace cat":       {"# What the garden needs": 1, "(artifact:a": 4},
	} {
		for text, n := range want {
			if got := strings.Count(output[command], text); got != n {
				t.Errorf("%s has %q %d times, not %d:\n%s", command, text, got, n, output[command])
			}
		}
	}
}
