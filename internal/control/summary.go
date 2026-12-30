package control

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
)

const summaryHeading = "Earlier messages were replaced by this summary, which you wrote:\n\n"

// CommitSummary replaces what the model sees of a conversation by its own
// summary, and by the questions that it still has to answer. All turns stay
// stored. The call counts toward token budgets, but is no turn.
func (c *Control) CommitSummary(ctx context.Context, ref AgentRef, reservation, summary string, u *model.Usage, active time.Duration) (out model.Message, err error) {
	err = c.asAgent(ctx, ref, func(w *write, _ Run) error {
		conversation, err := w.settle(ctx, ref, reservation, u, active)
		if err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE ledger SET turns = 0 WHERE id = $1`, reservation); err != nil {
			return err
		}
		text := summaryHeading + summary
		open, err := openQuestions(ctx, w, conversation)
		if err != nil {
			return err
		}
		if len(open) > 0 {
			text += "\n\nThese messages still need your answer:"
			for _, q := range open {
				text += "\n\n" + q
			}
		}
		stored, err := w.storeTurns(ctx, ref, conversation, []model.Message{{Role: "user", Text: text, Summary: true}})
		if err != nil {
			return err
		}
		out = stored[0]
		// The edit makes the host read the turns again, whatever happens to its call.
		_, err = w.Exec(ctx, `UPDATE conversations SET view_from = (SELECT max(seq) FROM turns WHERE conversation_uid = $1), context_tokens = 0, edits = edits + 1
			WHERE uid = $1`, conversation)
		return err
	})
	return out, err
}

// openQuestions returns the questions that a conversation has read and not
// answered, as they were delivered.
func openQuestions(ctx context.Context, q queryer, conversation string) ([]string, error) {
	rows, err := q.Query(ctx, `SELECT i.number, coalesce(o.name || '/' || a.member || '-' || a.idx, ''), i.kind, i.type, i.body
		FROM inbox i LEFT JOIN agents a ON a.uid = i.from_agent LEFT JOIN objects o ON o.uid = a.run_uid
		WHERE i.conversation = $1 AND i.kind = 'ask' AND i.state = 'consumed' AND NOT i.answered ORDER BY i.number`, conversation)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (string, error) {
		var m incoming
		err := row.Scan(&m.number, &m.from, &m.kind, &m.typ, &m.body)
		return m.String(), err
	})
}
