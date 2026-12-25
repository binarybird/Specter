package host

import (
	"strings"
	"testing"

	"specter.dev/specter/internal/control"
)

const reviewed = `  members:
    - {name: writer, roleRef: writer}
    - {name: checker, roleRef: checker}
  hierarchy:
    - {supervisor: checker, over: [writer], powers: [review]}
  plan:
    - {name: a, assignee: writer, input: Write a line, review: {by: checker}}
`

func TestReview(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/writer, toolCalls: [{name: task_complete, args: {text: First line.}}]}
  - {match: [You are r1/writer, Too dull.], toolCalls: [{name: task_complete, args: {text: Second line.}}]}
  - {match: [You are r1/checker, Second line.], toolCalls: [{name: task_review, args: {decision: approve}}]}
  - {match: You are r1/checker, toolCalls: [{name: task_review, args: {decision: reject}}, {name: task_review, args: {decision: reject, reasons: Too dull.}}]}
`, reviewed, nil)
	if s := r.succeeds(); s.Tasks[0].Result.Text != "Second line." || s.Tasks[0].Round != 2 {
		t.Errorf("task %+v", s.Tasks[0])
	}
	checks := r.asked("r1/checker-0")
	if len(checks) != 2 {
		t.Fatalf("%d calls by the reviewer", len(checks))
	}
	text := textOf(checks[1])
	for _, want := range []string{"Write a line", "Second line.", "Too dull.", "round 2"} {
		if !strings.Contains(text, want) {
			t.Errorf("the review lacks %q:\n%s", want, text)
		}
	}
	if !strings.Contains(checks[0].System, "Finish by calling task_review.") || strings.Contains(checks[0].System, "task_complete") {
		t.Error(checks[0].System)
	}
	if n := r.count("review.decided"); n != 2 {
		t.Errorf("%d decisions", n)
	}
}

func TestReviewerStalls(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/writer, toolCalls: [{name: task_complete, args: {text: First line.}}]}
  - {match: You are r1/checker, text: Hm.}
  - {match: You are r1/checker, text: Hm.}
`, reviewed, nil)
	s := r.until("blocked", func(s *control.RunStatus) bool { return s.Tasks[0].Phase == "Blocked" })
	if s.Tasks[0].Reason != "ReviewStalled" || len(r.asked("r1/checker-0")) != 2 {
		t.Errorf("task %+v", s.Tasks[0])
	}
}

func TestReviewSurvivesCrash(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/writer, toolCalls: [{name: task_complete, args: {text: First line.}}]}
  - {match: You are r1/checker, delay: 300ms, toolCalls: [{name: task_review, args: {decision: approve}}]}
`, reviewed, nil)
	r.calls(2)
	for _, a := range r.status().Agents {
		if a.Epoch > 0 {
			r.host.kill(a.UID)
		}
	}
	r.succeeds()
	if n := r.number(`SELECT count(*) FROM reviews`); n != 1 || r.count("review.decided") != 1 || r.count("review.requested") != 1 {
		t.Errorf("%d reviews, %d decisions", n, r.count("review.decided"))
	}
	if n := len(r.asked("r1/writer-0")); n != 1 {
		t.Errorf("%d calls by the writer", n)
	}
}

// Even a message that arrived before the hand-in is read only afterwards.
func TestNoCallWhileInReview(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/writer, toolCalls: [{name: set_timer, args: {after: 1s, note: Tick}}]}
  - {match: You are r1/writer, delay: 1300ms, toolCalls: [{name: task_complete, args: {text: First line.}}]}
  - {match: [You are r1/writer, Too dull.], toolCalls: [{name: task_complete, args: {text: Second line.}}]}
  - {match: [You are r1/writer, Tick], toolCalls: [{name: task_complete, args: {text: Second line.}}]}
  - {match: [You are r1/checker, Second line.], toolCalls: [{name: task_review, args: {decision: approve}}]}
  - {match: You are r1/checker, delay: 400ms, toolCalls: [{name: task_review, args: {decision: reject, reasons: Too dull.}}]}
`, reviewed, nil)
	r.until("in review", func(*control.RunStatus) bool { return r.phase("a") == "InReview" })
	r.until("being reviewed", func(*control.RunStatus) bool { return len(r.asked("r1/checker-0")) == 1 })
	for r.phase("a") == "InReview" && r.number(`SELECT max(round) FROM tasks`) == 1 {
		if n := len(r.asked("r1/writer-0")); n != 2 && r.phase("a") == "InReview" && r.number(`SELECT max(round) FROM tasks`) == 1 {
			t.Fatalf("%d calls by the writer", n)
		}
	}
	r.succeeds()
	if n := len(r.asked("r1/writer-0")); n != 3 && n != 4 {
		t.Errorf("%d calls by the writer in all", n)
	}
}

func TestCrashWhileRevising(t *testing.T) {
	r := startSmall(t, `  - {match: You are r1/writer, toolCalls: [{name: task_complete, args: {text: First line.}}]}
  - {match: [You are r1/writer, Too dull.], delay: 300ms, toolCalls: [{name: task_complete, args: {text: Second line.}}]}
  - {match: [You are r1/checker, Second line.], toolCalls: [{name: task_review, args: {decision: approve}}]}
  - {match: You are r1/checker, toolCalls: [{name: task_review, args: {decision: reject, reasons: Too dull.}}]}
`, reviewed, nil)
	r.until("revising", func(*control.RunStatus) bool { return len(r.asked("r1/writer-0")) == 2 })
	for _, a := range r.status().Agents {
		if a.Epoch > 0 {
			r.host.kill(a.UID)
		}
	}
	if s := r.succeeds(); s.Tasks[0].Result.Text != "Second line." {
		t.Errorf("task %+v", s.Tasks[0])
	}
}
