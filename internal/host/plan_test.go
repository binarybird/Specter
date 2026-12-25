package host

import (
	"strings"
	"testing"
)

func TestPlanRuns(t *testing.T) {
	r := startSmall(t, `  - {match: Write one, toolCalls: [{name: task_complete, args: {text: Text one.}}]}
  - {match: Write two, toolCalls: [{name: task_complete, args: {text: Text two., data: {n: 2}}}]}
  - {match: Compare, toolCalls: [{name: task_complete, args: {text: Compared.}}]}
`, crew+`  plan:
    - {name: a, assignee: writer, input: Write one, budget: {tokens: 9000}}
    - {name: b, assignee: writer, input: Write two}
    - {name: c, assignee: checker, input: Compare, dependsOn: [a, b]}
`, nil)
	if s := r.succeeds(); s.Result.Text != "Compared." {
		t.Errorf("result %+v", s.Result)
	}
	limited := 0
	for _, q := range r.model.requests() {
		text := q.Messages[0].Text
		if strings.Contains(text, "9000 tokens") {
			limited++
		}
		if strings.Contains(text, "Compare") && !strings.Contains(text, "## a\nText one.\n\n## b\nText two.\n\nData:\n{\"n\":2}") {
			t.Errorf("the task does not have the earlier results:\n%s", text)
		}
	}
	if n := len(r.model.requests()); n != 3 || limited != 1 {
		t.Errorf("%d requests, %d with a limit", n, limited)
	}
}
