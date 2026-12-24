package control

import (
	"context"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
)

// Conversation returns a task's messages in order.
func (c *Control) Conversation(ctx context.Context, taskUID string) ([]model.Message, error) {
	rows, err := c.db.Query(ctx, `SELECT body FROM messages WHERE task_uid = $1 ORDER BY seq`, taskUID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[model.Message])
}

func (w *write) addMessages(ctx context.Context, ref AgentRef, task string, ms ...model.Message) error {
	for _, m := range ms {
		if _, err := w.Exec(ctx, `INSERT INTO messages (task_uid, seq, epoch, body)
			SELECT $1, coalesce(max(seq), 0) + 1, $2, $3 FROM messages WHERE task_uid = $1`, task, ref.Epoch, m); err != nil {
			return err
		}
	}
	return nil
}

// CommitResult adds the results of tool calls.
func (c *Control) CommitResult(ctx context.Context, ref AgentRef, task string, m model.Message) error {
	return c.asAgent(ctx, ref, func(w *write, _ Run) error {
		t, err := getTask(ctx, w, `uid = $1`, task)
		if err != nil || t.AgentUID != ref.UID {
			return refuse("NotFound", "there is no such task")
		}
		return w.addMessages(ctx, ref, task, m)
	})
}
