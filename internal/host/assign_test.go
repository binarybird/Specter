package host

import (
	"strings"
	"testing"

	"specter.dev/specter/internal/control"
)

const delegating = "  entrypoint: lead\n" + crew + "  hierarchy:\n    - {supervisor: lead, over: [writer], powers: [assign, cancel]}\n    - {supervisor: checker, over: [writer], powers: [review]}\n"

func TestLeadDelegates(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/lead-0, toolCalls: [{name: task_create, args: {name: a, assignee: writer, text: Write one}}, {name: task_create, args: {name: b, assignee: writer, text: Write two}}]}
  - {match: You are r1/lead-0, toolCalls: [{name: task_complete, args: {text: Too early.}}]}
  - {match: You are r1/lead-0, text: I wait.}
  - {match: [You are r1/writer, Write one], delay: 200ms, toolCalls: [{name: task_complete, args: {text: Text one.}}]}
  - {match: [You are r1/writer, Write two], delay: 800ms, toolCalls: [{name: task_complete, args: {text: Text two.}}]}
  - {match: [You are r1/lead-0, Text one.], text: I wait for b.}
  - {match: [You are r1/lead-0, Text two.], toolCalls: [{name: task_complete, args: {text: Both done.}}]}
`, delegating, nil)
	r.endsWith("Both done.")
	lead := r.asked("r1/lead-0")
	last := textOf(lead[len(lead)-1])
	if len(lead) != 5 || strings.Contains(last, control.Reminder) || !strings.Contains(last, "SubtasksOpen") {
		t.Errorf("%d calls by the lead, last:\n%s", len(lead), last)
	}
	if !strings.Contains(lead[0].System, "You may give tasks to:\n- writer: Writes short texts. Its results may be reviewed by checker.") {
		t.Error(lead[0].System)
	}
	if n := r.count("task.created"); n != 3 {
		t.Errorf("%d tasks", n)
	}
}

func TestAssignDenied(t *testing.T) {
	r := startSmall(t, "  - {toolCalls: [{name: task_create, args: {name: a, assignee: checker, text: x}}, {name: task_status}, {name: task_cancel, args: {name: zzz}}]}\n"+done, delegating, nil)
	r.succeeds()
	q := textOf(r.asked("r1/lead-0")[1])
	if n := r.count("tool.denied"); n != 1 || !strings.Contains(q, "Denied") || !strings.Contains(q, `"name":"root"`) || !strings.Contains(q, "NotFound") {
		t.Errorf("%d tool.denied entries\n%s", n, q)
	}
}

func TestBlockedSubtaskSurfaces(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/lead-0, toolCalls: [{name: task_create, args: {name: a, assignee: writer, text: Write one}}]}
  - {match: You are r1/lead-0, text: I wait.}
  - {match: You are r1/writer, delay: 200ms, toolCalls: [{name: task_block, args: {reason: No pen}}]}
  - {match: You are r1/lead-0, text: Oh.}
  - {match: You are r1/lead-0, text: Well.}
`, delegating, nil)
	s := r.until("both are blocked", func(s *control.RunStatus) bool {
		return root(s).Phase == "Blocked" && len(s.Tasks) == 2 && s.Tasks[1].Phase == "Blocked"
	})
	if root(s).Reason != "NoProgress" || s.Tasks[1].Reason != "No pen" {
		t.Errorf("tasks %+v", s.Tasks)
	}
	lead := r.asked("r1/lead-0")
	if q := textOf(lead[len(lead)-1]); len(lead) != 4 || !strings.Contains(q, "Blocked subtasks: a") {
		t.Errorf("%d calls, last:\n%s", len(lead), q)
	}
}
