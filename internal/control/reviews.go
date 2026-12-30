package control

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
)

// ReviewWork is what a reviewer decides about.
type ReviewWork struct {
	UID     string
	Round   int
	Result  Result
	Earlier []string // the reasons for which earlier results were rejected
}

const (
	reviewStalled  = "ReviewStalled"
	reviewRejected = "ReviewRejected"
)

// handIn passes a task's result on for review. The task's conversation rests
// until there is a decision.
func (w *write) handIn(ctx context.Context, run Run, conversation string, t Task, r Result) error {
	w.changed = true
	if _, err := w.Exec(ctx, `UPDATE tasks SET phase = 'InReview', reason = '', result = $2, round = round + 1 WHERE uid = $1`, t.UID, r); err != nil {
		return err
	}
	if _, err := w.Exec(ctx, `INSERT INTO reviews (uid, task_uid, round, created_at) VALUES ($1, $2, $3, now())`, uuid.NewString(), t.UID, t.Round+1); err != nil {
		return err
	}
	if err := w.rest(ctx, conversation); err != nil {
		return err
	}
	e := run.taskEntry("review.requested", "succeeded", t.UID, t.Name)
	e.Details = map[string]any{"round": t.Round + 1, "reviewer": t.Review.By}
	return w.audit(ctx, e)
}

// reviewOfConversation returns the review that a conversation is about.
func reviewOfConversation(ctx context.Context, q queryer, conversation string, t Task) (*ReviewWork, error) {
	var r ReviewWork
	err := q.QueryRow(ctx, `SELECT uid, round, ARRAY(SELECT reasons FROM reviews e WHERE e.task_uid = r.task_uid AND e.round < r.round AND e.decision = 'rejected' ORDER BY e.round)
		FROM reviews r WHERE conversation_uid = $1`, conversation).Scan(&r.UID, &r.Round, &r.Earlier)
	if err != nil {
		return nil, err
	}
	if t.Result != nil {
		r.Result = *t.Result
	}
	return &r, nil
}

// DecideReview approves or rejects the result that a review is about. A
// rejected result goes back to its author, with the reasons.
func (c *Control) DecideReview(ctx context.Context, ref AgentRef, conversation string, approve bool, reasons string, record ...model.Message) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if t.kind != "review" {
			return refuse("InvalidRequest", "this conversation has nothing to review")
		}
		reasons = strings.ReplaceAll(reasons, "\x00", "")
		if !approve && strings.TrimSpace(reasons) == "" {
			return refuse("InvalidRequest", "say what is wrong with the result, in reasons")
		}
		if err := w.clean(ctx, run.Project, &reasons); err != nil {
			return err
		}
		if err := w.addTurns(ctx, ref, conversation, record...); err != nil {
			return err
		}
		decision := "approved"
		if !approve {
			decision = "rejected"
		}
		if _, err := w.Exec(ctx, `UPDATE reviews SET decision = $2, reasons = $3 WHERE conversation_uid = $1`, conversation, decision, reasons); err != nil {
			return err
		}
		e := run.taskEntry("review.decided", "succeeded", t.task.UID, t.task.Name)
		e.Details = map[string]any{"round": t.task.Round, "decision": decision}
		if err := w.audit(ctx, e); err != nil {
			return err
		}
		if approve {
			return w.endTask(ctx, run, t.task, "Succeeded", "", t.task.Result)
		}
		if err := w.closeConversation(ctx, run, conversation); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE tasks SET phase = 'Running' WHERE uid = $1`, t.task.UID); err != nil {
			return err
		}
		var author string
		if err := w.QueryRow(ctx, `SELECT uid FROM conversations WHERE task_uid = $1 AND kind = 'task' AND open`, t.task.UID).Scan(&author); err != nil {
			return err
		}
		if err := w.notify(ctx, run, author, fmt.Sprintf("Your result was rejected (review %d). Improve it and call task_complete again. The reasons:\n%s", t.task.Round, reasons)); err != nil {
			return err
		}
		if t.task.Round%t.task.Review.MaxRounds == 0 { // so that help gives as many rounds again
			return w.block(ctx, run, t.task, reviewRejected, nil)
		}
		return nil
	})
}

// stallReview blocks a task whose review will not be decided.
func (w *write) stallReview(ctx context.Context, run Run, t Task) error {
	if _, err := w.Exec(ctx, `UPDATE reviews SET decision = 'stalled' WHERE task_uid = $1 AND decision = ''`, t.UID); err != nil {
		return err
	}
	return w.block(ctx, run, t, reviewStalled, nil)
}

// placeReviews gives open reviews to agents of the member that must approve
// them, but never to the author. They use no capacity: a review must not wait
// for work that has nothing to do with it.
func (w *write) placeReviews(ctx context.Context, run Run, _ time.Time) error {
	if run.Paused {
		return nil
	}
	open, err := getTasks(ctx, w, `t.run_uid = $1 AND t.phase = 'InReview' AND EXISTS (SELECT FROM reviews r LEFT JOIN agents b ON b.uid = r.agent_uid
		WHERE r.task_uid = t.uid AND r.decision = '' AND (b.uid IS NULL OR b.state = 'Failed')) ORDER BY t.position`, run.UID)
	if err != nil {
		return err
	}
	for _, t := range open {
		var failed *string
		if err := w.QueryRow(ctx, `SELECT conversation_uid FROM reviews WHERE task_uid = $1 AND decision = ''`, t.UID).Scan(&failed); err != nil {
			return err
		}
		if failed != nil {
			if err := w.closeConversation(ctx, run, *failed); err != nil {
				return err
			}
		}
		var agent string
		err := w.QueryRow(ctx, `SELECT a.uid FROM agents a WHERE a.run_uid = $1 AND a.member = $2 AND a.uid <> $3 AND a.state NOT IN ('Failed', 'Stopped')
			ORDER BY a.state = 'Paused', (SELECT count(*) FROM conversations v WHERE v.agent_uid = a.uid AND v.open AND NOT v.resting), a.idx LIMIT 1`,
			run.UID, t.Review.By, t.agentUID).Scan(&agent)
		if errors.Is(err, pgx.ErrNoRows) {
			if err := w.stallReview(ctx, run, t); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		uid, err := w.openConversation(ctx, run, agent, "review", &t.UID)
		if err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE reviews SET agent_uid = $2, conversation_uid = $3 WHERE task_uid = $1 AND decision = ''`, t.UID, agent, uid); err != nil {
			return err
		}
	}
	return nil
}
