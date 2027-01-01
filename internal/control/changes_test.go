package control

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/db/dbtest"
)

// since lists what changed after a position, by name, and the next position.
func since(t *testing.T, c *Control, position string) (names []string, next string) {
	t.Helper()
	all, next, err := c.ChangesSince(ctx, position, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range all {
		name := o.Key.Name
		if o.Deleted {
			name += " deleted"
		}
		names = append(names, name)
	}
	slices.Sort(names)
	return names, next
}

func TestChangesOverlap(t *testing.T) {
	c, pool, _, _ := started(t, "")
	apply(t, c, "run2", decode(t, runYAML("r2", "")))
	_, at := since(t, c, "")
	pause := `UPDATE runs SET paused = NOT paused WHERE uid = (SELECT uid FROM objects WHERE name = $1)`
	slow, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Rollback(ctx)
	if _, err := slow.Exec(ctx, pause, "r1"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, pause, "r2"); err != nil {
		t.Fatal(err)
	}
	got, at := since(t, c, at) // with more, if other tests hold the position back
	if !slices.Contains(got, "r2") {
		t.Errorf("while the first is open: %q", got)
	}
	if err := slow.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if got, at = since(t, c, at); !slices.Contains(got, "r1") {
		t.Errorf("the one that began first and ended last is missing: %q", got)
	}
	// Transactions of other tests on the same server hold the position back.
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if got, at = since(t, c, at); len(got) == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("after everything: %q", got)
		}
	}
}

// Every table that a status is made from has to note its changes.
func TestEveryStatusChangeIsNoted(t *testing.T) {
	c, pool, _, ref := started(t, "")
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	apply(t, c, "others", decode(t, "apiVersion: specter/v1alpha1\nkind: Workspace\nmetadata: {name: shared}\nspec: {}\n---\napiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: key}\nspec: {keys: [a]}\n"+
		"---\napiVersion: specter/v1alpha1\nkind: RuleSet\nmetadata: {name: other}\nspec: {text: x}\n"))
	apply(t, c, "run2", decode(t, runYAML("r2", "")))
	const run = `(SELECT uid FROM objects WHERE name = 'r1')`
	const shared = `(SELECT uid FROM objects WHERE name = 'shared')`
	agent := "'" + ref.UID + "'"
	for _, tt := range []struct{ sql, want string }{
		{`UPDATE objects SET labels = '{"a": "b"}' WHERE name = 'other'`, "other"},
		{`UPDATE runs SET reason = 'x' WHERE uid = ` + run, "r1"},
		{`UPDATE agents SET restarts = 3 WHERE uid = ` + agent, "r1"},
		{`UPDATE agents SET mark = mark + 1`, ""},
		{`UPDATE agents SET restarts = restarts`, ""},
		{`UPDATE tasks SET note = 'x' WHERE run_uid = ` + run, "r1"},
		{`UPDATE tasks SET note = note`, ""},
		{`INSERT INTO reviews (uid, task_uid, round, created_at) SELECT gen_random_uuid(), uid, 1, now() FROM tasks WHERE run_uid = ` + run, "r1"},
		{`INSERT INTO ledger (id, project, run_uid, task_uid, conversation_uid, agent_uid, endpoint, model, state, tokens, cached_tokens, turns, active_ms, created_at)
			VALUES (gen_random_uuid(), 'default', ` + run + `, NULL, gen_random_uuid(), ` + agent + `, 'e', 'm', 'actual', 1, 0, 1, 1, now())`, "r1"},
		{`UPDATE ledger SET tokens = 2`, "r1"},
		{`INSERT INTO escalations (run_uid, agent_uid, class, code, failures, created_at) VALUES (` + run + `, ` + agent + `, 'agent', 'x', 1, now())`, "r1"},
		{`UPDATE conversations SET resting = true WHERE run_uid = ` + run, "r1"},
		{`UPDATE conversations SET context_tokens = 5, edits = 5`, ""},
		{`INSERT INTO timers SELECT gen_random_uuid(), uid, now() + interval '1 hour', '' FROM conversations WHERE run_uid = ` + run, "r1"},
		{`INSERT INTO inbox (id, run_uid, number, to_agent, kind, type, body, thread, depth, conversation, state, created_at)
			SELECT gen_random_uuid(), run_uid, 1, agent_uid, 'notice', 'text', '{}', gen_random_uuid(), 1, uid, 'accepted', now() FROM conversations WHERE run_uid = ` + run, "r1"},
		{`UPDATE inbox SET state = 'consumed'`, "r1"},
		{`INSERT INTO commits (workspace_uid, hash, run, author, created_at) VALUES (` + shared + `, 'h', ` + run + `, 'r1/writer-0', now())`, "r1"},
		{`INSERT INTO artifacts (workspace_uid, number, scope, run, hash, name, type, size, author, created_at) VALUES (` + shared + `, 1, ` + shared + `, ` + run + `, 'h', 'n', 't', 1, 'r1/writer-0', now())`, "r1"},
		{`INSERT INTO work_items (scope, workspace_uid, key, run, name, state, holder, task_uid, claimed_at) VALUES (` + shared + `, ` + shared + `, 'k', ` + run + `, 'k', 'claimed', 'r1/writer-0', gen_random_uuid(), now())`, "r1"},
		{`INSERT INTO records (workspace_uid, number, scope, run, collection, revision, data, author, editor, created_at, updated_at)
			VALUES (` + shared + `, 1, ` + shared + `, ` + run + `, 'c', 1, '{}', 'r1/writer-0', 'r1/writer-0', now(), now())`, "r1"},
		{`UPDATE records SET revision = 2, editor = 'r2/writer-0'`, "r1 r2"}, // one run confirms another's
		{`INSERT INTO secret_values (uid, key, master, value_key, value, short, updated_at) SELECT uid, 'a', 'm', '', '', false, now() FROM objects WHERE name = 'key'`, "key"},
	} {
		var got string
		err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, tt.sql); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT coalesce(string_agg(o.name, ' ' ORDER BY o.name), '') FROM changes c JOIN objects o USING (uid) WHERE c.xid = pg_current_xact_id()`).Scan(&got)
		})
		if err != nil || got != tt.want {
			t.Errorf("%s\nnotes %q, not %q: %v", tt.sql, got, tt.want, err)
		}
	}
}

func TestDeletedIsNoted(t *testing.T) {
	c, _, _, _ := started(t, "")
	if err := c.CancelRun(ctx, by("cancel"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	before, _, err := c.ChangesSince(ctx, "", "")
	if err != nil {
		t.Fatal(err)
	}
	_, at := since(t, c, "")
	if err := c.Delete(ctx, by("delete"), runKey("r1"), false); err != nil {
		t.Fatal(err)
	}
	all, _, err := c.ChangesSince(ctx, at, "")
	all = slices.DeleteFunc(all, func(o ChangedObject) bool { return o.Key != runKey("r1") })
	if err != nil || len(all) != 1 || !all[0].Deleted ||
		!slices.ContainsFunc(before, func(o ChangedObject) bool { return o.UID == all[0].UID && !o.Deleted }) {
		t.Errorf("%+v, %v", all, err)
	}
	if all, _, _ := c.ChangesSince(ctx, at, "elsewhere"); len(all) != 0 {
		t.Errorf("another project: %+v", all)
	}
}

func TestChangesExpire(t *testing.T) {
	c, pool := setup(t)
	old := position(t, c)
	if err := c.DeleteOldOperations(ctx, time.Now().Add(61*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ChangesSince(ctx, old, ""); err != nil {
		t.Errorf("nothing was forgotten since: %v", err)
	}
	apply(t, c, "defs", example(t))
	if err := c.DeleteOldOperations(ctx, time.Now().Add(59*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if got, _ := since(t, c, old); len(got) == 0 {
		t.Error("changes were forgotten too early")
	}
	// What transactions of other tests may still need is kept until they end.
	for end := time.Now().Add(10 * time.Second); rows(t, pool, "changes") > 0 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if err := c.DeleteOldOperations(ctx, time.Now().Add(61*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{old, strings.Split(old, "-")[0] + "-999999999", other(t), "x", "-", old + "0000000000000000000000000"} {
		_, _, err := c.ChangesSince(ctx, p, "")
		wantCode(t, err, "RevisionExpired")
	}
	if n := rows(t, pool, "changes"); n != 0 {
		t.Errorf("%d changes are kept", n)
	}
	now := position(t, c)
	apply(t, c, "more", decode(t, "apiVersion: specter/v1alpha1\nkind: RuleSet\nmetadata: {name: more}\nspec: {text: x}\n"))
	if got, _ := since(t, c, now); !slices.Equal(got, []string{"more"}) {
		t.Errorf("after the old ones were forgotten: %q", got)
	}
}

// A position that was just given out is always good, however long some
// transaction stays open.
func TestChangesDuringLongTransaction(t *testing.T) {
	c, pool := setup(t)
	long, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer long.Rollback(ctx)
	if _, err := long.Exec(ctx, `SELECT pg_current_xact_id()`); err != nil {
		t.Fatal(err)
	}
	apply(t, c, "defs", example(t))
	if err := c.DeleteOldOperations(ctx, time.Now().Add(61*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ChangesSince(ctx, position(t, c), ""); err != nil {
		t.Error(err)
	}
}

// A dump that is restored on another server brings transaction numbers that
// mean nothing there.
func TestChangesAfterRestore(t *testing.T) {
	c, pool, _, ref := started(t, "")
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	old := position(t, c)
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := c.ChangesSince(ctx, old, ""); err != nil {
		t.Errorf("a restart loses the position: %v", err)
	}
	for _, sql := range []string{`UPDATE changes_forgotten SET xid = '4000000000'`, `DELETE FROM changes`, `INSERT INTO changes (uid, xid, name) VALUES (gen_random_uuid(), '4000000001', 'theirs')`, `UPDATE turns SET xid = '4000000001'`} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, err := c.ChangesSince(ctx, old, "")
	wantCode(t, err, "RevisionExpired")
	_, _, _, err = c.TurnsSince(ctx, ref.UID, old)
	wantCode(t, err, "RevisionExpired")
	now := position(t, c)
	if got, _ := since(t, c, now); len(got) > 0 {
		t.Errorf("changes of the other server: %q", got)
	}
	if n := rows(t, pool, "turns WHERE xid > pg_current_xact_id()"); n != 0 {
		t.Errorf("%d turns of the future", n)
	}
	// Set back to an earlier time, a server has another timeline.
	if _, err := pool.Exec(ctx, `UPDATE changes_forgotten SET server = split_part(server, '/', 1) || '/0' WHERE server LIKE '%/%'`); err != nil {
		t.Fatal(err)
	}
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	_, _, err = c.ChangesSince(ctx, now, "")
	wantCode(t, err, "RevisionExpired")
}

// A reader that goes by names must be left with the run that exists.
func TestDeletedComesBeforeItsSuccessor(t *testing.T) {
	for i := range 5 { // the order of UIDs is chance
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			c, _, _, _ := started(t, "")
			at := position(t, c)
			if err := c.CancelRun(ctx, by("cancel"), runKey("r1")); err != nil {
				t.Fatal(err)
			}
			if err := c.Delete(ctx, by("delete"), runKey("r1"), false); err != nil {
				t.Fatal(err)
			}
			apply(t, c, "again", decode(t, runYAML("r1", "")))
			all, _, err := c.ChangesSince(ctx, at, "")
			all = slices.DeleteFunc(all, func(o ChangedObject) bool { return o.Key != runKey("r1") })
			if err != nil || len(all) != 2 || !all[0].Deleted || all[1].Deleted {
				t.Errorf("%+v, %v", all, err)
			}
		})
	}
}

func position(t *testing.T, c *Control) string {
	_, at := since(t, c, "")
	return at
}

// other is a position in another database.
func other(t *testing.T) string { return position(t, New(dbtest.New(t), t.TempDir())) }

func rows(t *testing.T, pool *pgxpool.Pool, table string) (n int) {
	t.Helper()
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
