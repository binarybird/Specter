package control

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"specter/internal/spec"
)

const changesKept = time.Hour

// ChangedObject is an object that changed, or, for a run, something in it.
type ChangedObject struct {
	UID      string
	Key      spec.Key
	Revision int64
	Deleted  bool
	Change   string // tells one change from the next; empty in a list of everything
}

// view runs fn with one view of the database, and returns the position that
// belongs to it: the oldest transaction that was still open. What later
// transactions write is not in the view, and neither is what that one writes,
// so a reader who goes on from there misses nothing. It may see some twice.
func (c *Control) view(ctx context.Context, fn func(tx pgx.Tx, database string) error) (position string, err error) {
	err = pgx.BeginTxFunc(ctx, c.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var database, xid string
		if err := tx.QueryRow(ctx, `SELECT left(history::text, 8), pg_snapshot_xmin(pg_current_snapshot())::text FROM changes_forgotten`).Scan(&database, &xid); err != nil {
			return err
		}
		position = database + "-" + xid
		return fn(tx, database)
	})
	return position, err
}

// transaction takes a position apart. One that cannot be gone on from is refused.
func transaction(ctx context.Context, tx pgx.Tx, database, position string) (string, error) {
	expired := refuse("RevisionExpired", "what changed since this position is no longer known. Start again without one")
	from, xid, _ := strings.Cut(position, "-")
	if n, err := strconv.ParseInt(xid, 10, 64); err != nil || n < 0 || from != database {
		return "", expired
	}
	var possible bool
	err := tx.QueryRow(ctx, `SELECT $1::text::xid8 <= pg_snapshot_xmax(pg_current_snapshot())`, xid).Scan(&possible)
	if err == nil && !possible {
		err = expired
	}
	return xid, err
}

// ChangesSince lists the objects that changed since a position, of one project
// or of all, and the position to go on from. Without a position it lists
// everything there is. It may list something again that the caller knows.
func (c *Control) ChangesSince(ctx context.Context, position, project string) (all []ChangedObject, next string, err error) {
	next, err = c.view(ctx, func(tx pgx.Tx, database string) error {
		sql, args := `SELECT uid, project, kind, name, revision, false, '' FROM objects WHERE $1 IN ('', project) ORDER BY project, kind, name`, []any{project}
		if position != "" {
			xid, err := transaction(ctx, tx, database, position)
			if err != nil {
				return err
			}
			var forgotten bool
			if err := tx.QueryRow(ctx, `SELECT $1::text::xid8 <= xid FROM changes_forgotten`, xid).Scan(&forgotten); err != nil {
				return err
			}
			if forgotten {
				return refuse("RevisionExpired", "changes are kept for an hour, and this position is older. Start again without one")
			}
			// Only the object's own deletion leaves a change with a name and no object.
			sql = `SELECT * FROM (SELECT c.uid, coalesce(o.project, c.project) AS project, coalesce(o.kind, c.kind) AS kind, coalesce(o.name, c.name) AS name,
					coalesce(o.revision, 0), o.uid IS NULL AS deleted, c.change
				FROM (SELECT uid, max(project) AS project, max(kind) AS kind, max(name) AS name, max(xid)::text AS change FROM changes WHERE xid >= $2::text::xid8 GROUP BY uid) c
				LEFT JOIN objects o ON o.uid = c.uid) s WHERE name IS NOT NULL AND $1 IN ('', project) ORDER BY project, kind, name, deleted DESC`
			args = append(args, xid)
		}
		rows, err := tx.Query(ctx, sql, args...)
		if err != nil {
			return err
		}
		all, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (o ChangedObject, err error) {
			err = row.Scan(&o.UID, &o.Key.Project, &o.Key.Kind, &o.Key.Name, &o.Revision, &o.Deleted, &o.Change)
			return o, err
		})
		return err
	})
	return all, next, err
}

// forgetChanges deletes old changes, except those that a position given out now
// may still need: an open transaction can hold that back.
func (c *Control) forgetChanges(ctx context.Context, before time.Time) error {
	if _, err := c.db.Exec(ctx, `WITH old AS (DELETE FROM changes WHERE at < $1 AND xid < pg_snapshot_xmin(pg_current_snapshot()) RETURNING xid)
		UPDATE changes_forgotten f SET xid = greatest(f.xid, o.xid) FROM (SELECT max(xid) AS xid FROM old) o WHERE o.xid IS NOT NULL`, before); err != nil {
		return err
	}
	var held bool
	err := c.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM changes WHERE at < $1)`, before.Add(-changesKept)).Scan(&held)
	if held {
		c.Log.Warn("old changes cannot be forgotten: a transaction on the PostgreSQL server has been open for hours. Watches get slower until it ends")
	}
	return err
}

// settleChanges starts a new history of changes if the database is now on
// another server, or was set back to an earlier time. The numbers of its
// transactions mean nothing there, and no position from before may be used.
func (c *Control) settleChanges(ctx context.Context) error {
	return pgx.BeginFunc(ctx, c.db, func(tx pgx.Tx) error {
		// A provider may not let everyone ask which server this is.
		var may bool
		if err := tx.QueryRow(ctx, `SELECT has_function_privilege('pg_control_system()', 'execute') AND has_function_privilege('pg_control_checkpoint()', 'execute')`).Scan(&may); err != nil {
			return err
		}
		server := "unknown"
		if may {
			if err := tx.QueryRow(ctx, `SELECT s.system_identifier || '/' || p.timeline_id FROM pg_control_system() s, pg_control_checkpoint() p`).Scan(&server); err != nil {
				return err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE changes_forgotten SET xid = '0', history = gen_random_uuid(), server = $1
			WHERE server <> $1 OR greatest(xid, (SELECT max(xid) FROM changes)) >= pg_snapshot_xmax(pg_current_snapshot())`, server)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		for _, sql := range []string{`DELETE FROM changes`, `UPDATE turns SET xid = '0' WHERE xid >= pg_snapshot_xmax(pg_current_snapshot())`} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return err
			}
		}
		return nil
	})
}
