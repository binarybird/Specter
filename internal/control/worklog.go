package control

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/policy"
)

const (
	maxWorkItems  = 100 // named in one call
	maxWorkResult = 4 << 10
	workPage      = 1000
)

// WorkItem is a piece of work that a task has claimed or finished.
type WorkItem struct {
	Name      string     `json:"name"`
	State     string     `json:"state"` // claimed or done
	Holder    string     `json:"holder"`
	Task      string     `json:"task,omitempty"`
	Result    string     `json:"result,omitempty"`
	ClaimedAt time.Time  `json:"claimedAt"`
	DoneAt    *time.Time `json:"doneAt,omitempty"`
	Yours     bool       `json:"yours,omitempty"` // claimed by the task that asks

	key string
}

// Finished is a work item that is done, and what came of it.
type Finished struct {
	Name   string `json:"name"`
	Result string `json:"result"`
}

// workKeys checks names. It returns each item's key once, with its name.
func (w *write) workKeys(ctx context.Context, run Run, names []string) (keys, clean []string, err error) {
	if len(names) == 0 || len(names) > maxWorkItems {
		return nil, nil, refuse("InvalidRequest", "name 1 to %d items", maxWorkItems)
	}
	for _, name := range names {
		if err := w.clean(ctx, run.Project, &name); err != nil {
			return nil, nil, err
		}
		name, err := cleanName("a work item", name)
		if err != nil {
			return nil, nil, err
		}
		if key := strings.ToLower(name); !slices.Contains(keys, key) {
			keys, clean = append(keys, key), append(clean, name)
		}
	}
	return keys, clean, nil
}

const selectWork = `SELECT key, name, state, holder, task_uid::text, result, claimed_at, done_at FROM work_items WHERE workspace_uid = $1 AND scope = $2 `

func collectWork(ctx context.Context, q queryer, task, sql string, args ...any) ([]WorkItem, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (i WorkItem, err error) {
		err = row.Scan(&i.key, &i.Name, &i.State, &i.Holder, &i.Task, &i.Result, &i.ClaimedAt, &i.DoneAt)
		i.Yours = i.State == "claimed" && i.Task == task
		return i, err
	})
}

// findWork returns those of the items that exist, by key.
func (w *write) findWork(ctx context.Context, sp space, task string, keys []string) (map[string]WorkItem, error) {
	all, err := collectWork(ctx, w, task, selectWork+`AND key = ANY($3)`, sp.uid, sp.scope, keys)
	found := map[string]WorkItem{}
	for _, i := range all {
		found[i.key] = i
	}
	return found, err
}

// changeWork makes a change to the work log while no other claim can.
func (c *Control) changeWork(ctx context.Context, ref AgentRef, conversation, workspace string, fn func(*write, Run, talk, space) error) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if err := t.changing(); err != nil {
			return err
		}
		sp, err := c.enter(ctx, w, run, ref, workspace, policy.WorkLog, "claim")
		if err != nil {
			return err
		}
		if err := w.lockWorkspace(ctx, sp.uid); err != nil {
			return err
		}
		return fn(w, run, t, sp)
	})
}

// ClaimWork claims the items that nobody has, and tells who has the others.
func (c *Control) ClaimWork(ctx context.Context, ref AgentRef, conversation, workspace string, names []string, record func([]WorkItem) model.Message) error {
	return c.changeWork(ctx, ref, conversation, workspace, func(w *write, run Run, t talk, sp space) error {
		keys, clean, err := w.workKeys(ctx, run, names)
		if err != nil {
			return err
		}
		var found map[string]WorkItem
		// A task that ends frees its claims without the workspace's lock, so an
		// item can vanish between the two statements. Then it is free to claim.
		for len(found) < len(keys) {
			if _, err := w.Exec(ctx, `INSERT INTO work_items (workspace_uid, scope, key, run_uid, run, name, state, holder, task_uid, claimed_at)
				SELECT $1, $2, i.key, $3, $4, i.name, 'claimed', $5, $6, now() FROM unnest($7::text[], $8::text[]) AS i (key, name) ORDER BY i.key
				ON CONFLICT DO NOTHING`, sp.uid, sp.scope, sp.owner, run.UID, w.actor.Name, t.task.UID, keys, clean); err != nil {
				return err
			}
			var err error
			if found, err = w.findWork(ctx, sp, t.task.UID, keys); err != nil {
				return err
			}
		}
		if record == nil {
			return nil
		}
		all := make([]WorkItem, len(keys))
		for i, key := range keys {
			all[i] = found[key]
		}
		return w.addTurns(ctx, ref, conversation, record(all))
	})
}

// held refuses unless the task holds every one of the items.
func (w *write) held(ctx context.Context, sp space, task string, keys, names []string) error {
	found, err := w.findWork(ctx, sp, task, keys)
	if err != nil {
		return err
	}
	var problems []string
	for n, key := range keys {
		switch i, ok := found[key]; {
		case !ok:
			problems = append(problems, names[n]+" is not claimed")
		case i.State == "done":
			problems = append(problems, i.Name+" was finished by "+i.Holder)
		case !i.Yours:
			problems = append(problems, i.Name+" is claimed by "+i.Holder)
		}
	}
	if len(problems) > 0 {
		return refuse("NotHeld", "nothing was changed, because this task does not hold every item: %s", strings.Join(problems, "; "))
	}
	return nil
}

// FinishWork marks items that the task holds as done, for good.
func (c *Control) FinishWork(ctx context.Context, ref AgentRef, conversation, workspace string, done []Finished, record ...model.Message) error {
	var names []string
	for _, d := range done {
		if len(d.Result) > maxWorkResult || !utf8.ValidString(d.Result) || strings.Contains(d.Result, "\x00") {
			return refuse("InvalidRequest", "the result of %q must be text of %d bytes at most", d.Name, maxWorkResult)
		}
		names = append(names, d.Name)
	}
	return c.changeWork(ctx, ref, conversation, workspace, func(w *write, run Run, t talk, sp space) error {
		keys, clean, err := w.workKeys(ctx, run, names)
		if err != nil {
			return err
		}
		if len(keys) != len(done) {
			return refuse("InvalidRequest", "name each item once")
		}
		results := make([]string, len(done))
		for i, d := range done {
			results[i] = d.Result
			if err := w.clean(ctx, run.Project, &results[i]); err != nil {
				return err
			}
		}
		if err := w.held(ctx, sp, t.task.UID, keys, clean); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `UPDATE work_items i SET state = 'done', done_at = now(), result = d.result FROM unnest($3::text[], $4::text[]) AS d (key, result)
			WHERE i.workspace_uid = $1 AND i.scope = $2 AND i.key = d.key`, sp.uid, sp.scope, keys, results); err != nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record...)
	})
}

// ReleaseWork gives up claims.
func (c *Control) ReleaseWork(ctx context.Context, ref AgentRef, conversation, workspace string, names []string, record ...model.Message) error {
	return c.changeWork(ctx, ref, conversation, workspace, func(w *write, run Run, t talk, sp space) error {
		keys, clean, err := w.workKeys(ctx, run, names)
		if err != nil {
			return err
		}
		if err := w.held(ctx, sp, t.task.UID, keys, clean); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `DELETE FROM work_items WHERE workspace_uid = $1 AND scope = $2 AND key = ANY($3)`, sp.uid, sp.scope, keys); err != nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record...)
	})
}

// releaseClaims frees what a task that ends has claimed. It does not lock the
// workspace: these rows belong to the task, and its run is locked.
func (w *write) releaseClaims(ctx context.Context, task string) error {
	_, err := w.Exec(ctx, `DELETE FROM work_items WHERE task_uid = $1 AND state = 'claimed'`, task)
	return err
}

// ListWork lists the work log by name, and whether there is more than it shows.
func (c *Control) ListWork(ctx context.Context, ref AgentRef, conversation, workspace, prefix, state string) (all []WorkItem, more bool, err error) {
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		sp, err := c.enter(ctx, w, run, ref, workspace, policy.WorkLog, "read")
		if err == nil {
			all, more, err = listWork(ctx, w, sp, t.task.UID, prefix, state, "")
		}
		return err
	})
	return all, more, err
}

// listWork lists items by name, those that follow one if it is given.
func listWork(ctx context.Context, q queryer, sp space, task, prefix, state, after string) ([]WorkItem, bool, error) {
	if state != "" && state != "claimed" && state != "done" {
		return nil, false, refuse("InvalidRequest", "state must be claimed or done, not %q", state)
	}
	if !utf8.ValidString(prefix+after) || strings.Contains(prefix+after, "\x00") {
		return nil, false, refuse("InvalidRequest", "a name must be text")
	}
	all, err := collectWork(ctx, q, task, selectWork+`AND starts_with(key, $3) AND ($4 = '' OR state = $4) AND key COLLATE "C" > $6 ORDER BY key COLLATE "C" LIMIT $5`,
		sp.uid, sp.scope, strings.ToLower(strings.TrimSpace(prefix)), state, workPage+1, strings.ToLower(after))
	if err != nil {
		return nil, false, err
	}
	more := len(all) > workPage
	some, cut, err := fit(all[:min(len(all), workPage)])
	return some, more || cut, err
}
