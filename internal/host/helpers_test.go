package host

import (
	"os"
	"strings"
	"testing"

	"specter.dev/specter/internal/model"
)

// startSmall runs the small team. If teamSpec is not empty, it takes the
// place of the team's spec.
func startSmall(t *testing.T, script, teamSpec string, edit func(*Options)) *rig {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/small-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(b)
	if teamSpec != "" {
		text = text[:strings.Index(text, "kind: Team\n")] + "kind: Team\nmetadata: {name: small}\nspec:\n" + teamSpec
	}
	if edit == nil {
		edit = func(*Options) {}
	}
	return startDefs(t, script, text+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: small, task: {input: {text: Say hello}}}\n", edit)
}

const crew = `  members:
    - {name: lead, roleRef: lead}
    - {name: writer, roleRef: writer, count: 2}
    - {name: checker, roleRef: checker}
`

func textOf(q model.Request) string {
	var b strings.Builder
	b.WriteString(q.System)
	for _, m := range q.Messages {
		b.WriteString("\n" + m.Text)
		for _, r := range m.ToolResults {
			b.WriteString("\n" + r.Error + " " + r.Text)
		}
	}
	return b.String()
}
