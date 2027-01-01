package host

import (
	"context"
	"strings"
	"testing"
	"time"

	"specter/internal/control"
	"specter/internal/model"
	"specter/internal/spec"
)

const delegating = "  entrypoint: lead\n" + crew + "  hierarchy:\n    - {supervisor: lead, over: [writer], powers: [assign, cancel]}\n    - {supervisor: checker, over: [writer], powers: [review]}\n"

// inStep holds back a writer's replies until the lead has begun some calls, so
// that the order of events does not depend on how fast the machine is.
type inStep struct {
	*recorder
	after map[string]int // the lead's calls, by a text in the writer's task
}

func (s inStep) Call(ctx context.Context, q model.Request) (model.Message, *model.Usage, error) {
	for text, calls := range s.after {
		for strings.Contains(q.System, "You are r1/writer") && strings.Contains(textOf(q), text) && len((&rig{model: s.recorder}).asked("r1/lead-0")) < calls {
			select {
			case <-time.After(time.Millisecond):
			case <-ctx.Done():
				return model.Message{}, nil, ctx.Err()
			}
		}
	}
	return s.recorder.Call(ctx, q)
}

func writerAfter(calls map[string]int) func(*Options) {
	return func(o *Options) {
		made := o.Providers
		o.Providers = func(e spec.ModelEndpoint) (model.Provider, error) {
			p, err := made(e)
			if err != nil {
				return nil, err
			}
			return inStep{p.(*recorder), calls}, nil
		}
	}
}

func TestLeadDelegates(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/lead-0, toolCalls: [{name: task_create, args: {name: a, assignee: writer, text: Write one}}, {name: task_create, args: {name: b, assignee: writer, text: Write two}}]}
  - {match: You are r1/lead-0, toolCalls: [{name: task_complete, args: {text: Too early.}}]}
  - {match: You are r1/lead-0, text: I wait.}
  - {match: [You are r1/writer, Write one], toolCalls: [{name: task_complete, args: {text: Text one.}}]}
  - {match: [You are r1/writer, Write two], toolCalls: [{name: task_complete, args: {text: Text two.}}]}
  - {match: [You are r1/lead-0, Text one.], text: I wait for b.}
  - {match: [You are r1/lead-0, Text two.], toolCalls: [{name: task_complete, args: {text: Both done.}}]}
`, delegating, writerAfter(map[string]int{"Write one": 3, "Write two": 4}))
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
  - {match: You are r1/writer, toolCalls: [{name: task_block, args: {reason: No pen}}]}
  - {match: You are r1/lead-0, text: Oh.}
  - {match: You are r1/lead-0, text: Well.}
`, delegating, writerAfter(map[string]int{"Write one": 2}))
	s := r.until("both are blocked", func(s *control.RunStatus) bool {
		return root(s).Phase == "Blocked" && len(s.Tasks) == 2 && s.Tasks[1].Phase == "Blocked"
	})
	if root(s).Reason != "NoProgress" || s.Tasks[1].Note != "No pen" {
		t.Errorf("tasks %+v", s.Tasks)
	}
	lead := r.asked("r1/lead-0")
	if q := textOf(lead[len(lead)-1]); len(lead) != 4 || !strings.Contains(q, "Blocked subtasks: a") {
		t.Errorf("%d calls, last:\n%s", len(lead), q)
	}
}
