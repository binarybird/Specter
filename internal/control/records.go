package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

const (
	maxRecord   = 256 << 10
	recordsPage = 50
	maxRecords  = 100 // in one page
)

// StoredRecord is a record of a collection, with who made and changed it.
type StoredRecord struct {
	ID        string          `json:"id"` // such as r12, within its workspace
	Revision  int             `json:"revision"`
	Author    string          `json:"author"`
	Editor    string          `json:"editor"` // who changed it last
	Task      string          `json:"task,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
	Data      json.RawMessage `json:"data"`
}

// Query selects records. In Where, a value must be equal to the field's, and
// nil stands for a field that is not set.
type Query struct {
	Collection string
	Where      map[string]any
	Sort       string // a field; otherwise the order in which records were added
	Descending bool
	Limit      int // 50, and at most 100
	Offset     int
}

// decodeFields reads JSON without changing its numbers.
func decodeFields(b []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v map[string]any
	if err := d.Decode(&v); err != nil {
		return nil, err
	}
	if v == nil {
		return nil, errors.New("a record must be an object")
	}
	return v, nil
}

// collection finds a collection as it is now.
func (sp space) collection(name string) (spec.Collection, error) {
	c, ok := sp.spec.Collection(name)
	if !ok {
		var names []string
		for _, c := range sp.spec.Collections {
			names = append(names, c.Name)
		}
		return c, refuse("NotFound", "workspace %s has no collection %q. It has: %s", sp.name, name, strings.Join(names, ", "))
	}
	return c, nil
}

// fits checks a record against its collection's schema, and writes it as it is stored.
func fits(c spec.Collection, fields map[string]any) ([]byte, error) {
	b, err := json.Marshal(fields) // which also mends broken characters
	if err != nil {
		return nil, err
	}
	if len(b) > maxRecord {
		return nil, fmt.Errorf("it has %d bytes, and a record may have %d at most", len(b), maxRecord)
	}
	var plain any
	if err := json.Unmarshal(b, &plain); err != nil {
		return nil, err
	}
	if hasNUL(plain) {
		return nil, errors.New("it must not contain the NUL character")
	}
	s, err := spec.ResolveSchema(c.Schema)
	if err != nil {
		return nil, err
	}
	return b, s.Validate(plain)
}

func hasNUL(v any) bool {
	switch v := v.(type) {
	case string:
		return strings.Contains(v, "\x00")
	case []any:
		return slices.ContainsFunc(v, hasNUL)
	case map[string]any:
		for name, item := range v {
			if strings.Contains(name, "\x00") || hasNUL(item) {
				return true
			}
		}
	}
	return false
}

func invalidRecord(c spec.Collection, problem error) error {
	return refuse("InvalidRecord", "the record does not fit collection %s: %v\nIts JSON Schema: %s", c.Name, problem, c.Schema)
}

// checkRecord checks everything about a record's content.
func (w *write) checkRecord(ctx context.Context, sp space, c spec.Collection, fields map[string]any) ([]byte, error) {
	b, err := fits(c, fields)
	if err != nil {
		return nil, invalidRecord(c, err)
	}
	for _, ref := range spec.ArtifactRefs(c.Schema, fields) {
		ok, err := w.artifactExists(ctx, sp, ref.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, invalidRecord(c, fmt.Errorf("%s: there is no artifact %q", ref.Field, ref.ID))
		}
	}
	return b, nil
}

// changeRecords makes a change to a space's records while nobody else can, not
// even to their schemas.
func (c *Control) changeRecords(ctx context.Context, ref AgentRef, conversation, workspace, level string, fn func(*write, Run, talk, space) error) error {
	return c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		if err := t.changing(); err != nil {
			return err
		}
		sp, err := c.enter(ctx, w, run, ref, workspace, policy.Collections, level)
		if err != nil {
			return err
		}
		if err := w.lockWorkspace(ctx, sp.uid); err != nil {
			return err
		}
		if sp, err = c.enter(ctx, w, run, ref, sp.name, policy.Collections, level); err != nil {
			return err // the schema may have changed while this waited
		}
		return fn(w, run, t, sp)
	})
}

const recordColumns = ` number, revision, author, editor, coalesce(task_uid::text, ''), created_at, updated_at, data `

func scanRecord(row pgx.CollectableRow) (r StoredRecord, err error) {
	var n int64
	err = row.Scan(&n, &r.Revision, &r.Author, &r.Editor, &r.Task, &r.CreatedAt, &r.UpdatedAt, &r.Data)
	r.ID = idOf("r", n)
	return r, err
}

func oneRecord(ctx context.Context, q queryer, sql string, args ...any) (StoredRecord, error) {
	rows, err := q.Query(ctx, sql, args...)
	if err != nil {
		return StoredRecord{}, err
	}
	return pgx.CollectExactlyOneRow(rows, scanRecord)
}

// AppendRecord adds a record.
func (c *Control) AppendRecord(ctx context.Context, ref AgentRef, conversation, workspace, collection string, data json.RawMessage, record func(StoredRecord) model.Message) error {
	return c.changeRecords(ctx, ref, conversation, workspace, "append", func(w *write, run Run, t talk, sp space) error {
		col, err := sp.collection(collection)
		if err != nil {
			return err
		}
		if err := w.cleanJSON(ctx, run.Project, &data); err != nil {
			return err
		}
		fields, err := decodeFields(data)
		if err != nil {
			return invalidRecord(col, err)
		}
		if !policy.Workspace(sp.team, sp.member, sp.name, policy.Collections, "write") {
			for _, name := range col.Guarded {
				if _, set := fields[name]; set {
					return refuse("FieldGuarded", "you may not set %s in %s. Leave it out: only members who may change records can set it", name, col.Name)
				}
			}
		}
		b, err := w.checkRecord(ctx, sp, col, fields)
		if err != nil {
			return err
		}
		r, err := oneRecord(ctx, w, `WITH next AS (UPDATE workspaces SET next_record = next_record + 1 WHERE uid = $1 RETURNING next_record - 1 AS number)
			INSERT INTO records (workspace_uid, number, scope, run_uid, run, collection, revision, data, author, editor, task_uid, created_at, updated_at)
			SELECT $1, number, $2, $3, $4, $5, 1, $6, $7, $7, $8, now(), now() FROM next RETURNING`+recordColumns,
			sp.uid, sp.scope, sp.owner, run.UID, col.Name, b, w.actor.Name, t.task.UID)
		if err != nil || record == nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record(r))
	})
}

// findRecord finds a record that is still as the caller last saw it.
func (w *write) findRecord(ctx context.Context, sp space, id string, revision int) (r StoredRecord, col spec.Collection, err error) {
	missing := refuse("NotFound", "there is no record %q in workspace %s", id, sp.name)
	n, ok := numberOf("r", id)
	if !ok {
		return r, col, missing
	}
	r, err = oneRecord(ctx, w, `SELECT`+recordColumns+`FROM records WHERE workspace_uid = $1 AND scope = $2 AND number = $3`, sp.uid, sp.scope, n)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, col, missing
	}
	if err != nil {
		return r, col, err
	}
	if r.Revision != revision {
		b, err := toJSON(r)
		if err != nil {
			return r, col, err
		}
		return r, col, refuse("RecordConflict", "%s has changed: it is at revision %d, not %d. It is now:\n%s", id, r.Revision, revision, b)
	}
	var name string
	if err := w.QueryRow(ctx, `SELECT collection FROM records WHERE workspace_uid = $1 AND number = $2`, sp.uid, n).Scan(&name); err != nil {
		return r, col, err
	}
	col, err = sp.collection(name)
	return r, col, err
}

// UpdateRecord sets the fields that it names, and removes those that are nil.
func (c *Control) UpdateRecord(ctx context.Context, ref AgentRef, conversation, workspace, id string, revision int, set map[string]any, record func(StoredRecord) model.Message) error {
	if len(set) == 0 {
		return refuse("InvalidRequest", "name at least one field to set")
	}
	return c.changeRecords(ctx, ref, conversation, workspace, "write", func(w *write, run Run, _ talk, sp space) error {
		b, err := json.Marshal(set)
		if err != nil {
			return refuse("InvalidRequest", "the fields are not JSON: %v", err)
		}
		if err := w.cleanJSON(ctx, run.Project, (*json.RawMessage)(&b)); err != nil {
			return err
		}
		set, err := decodeFields(b)
		if err != nil {
			return err
		}
		r, col, err := w.findRecord(ctx, sp, id, revision)
		if err != nil {
			return err
		}
		fields, err := decodeFields(r.Data)
		if err != nil {
			return err
		}
		for name, v := range set {
			if v == nil {
				delete(fields, name)
			} else {
				fields[name] = v
			}
		}
		b, err = w.checkRecord(ctx, sp, col, fields)
		if err != nil {
			return err
		}
		n, _ := numberOf("r", id)
		r, err = oneRecord(ctx, w, `UPDATE records SET data = $3, revision = revision + 1, editor = $4, updated_at = now()
			WHERE workspace_uid = $1 AND number = $2 RETURNING`+recordColumns, sp.uid, n, b, w.actor.Name)
		if err != nil || record == nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record(r))
	})
}

func (c *Control) DeleteRecord(ctx context.Context, ref AgentRef, conversation, workspace, id string, revision int, record ...model.Message) error {
	return c.changeRecords(ctx, ref, conversation, workspace, "write", func(w *write, _ Run, _ talk, sp space) error {
		if _, _, err := w.findRecord(ctx, sp, id, revision); err != nil {
			return err
		}
		n, _ := numberOf("r", id)
		if _, err := w.Exec(ctx, `DELETE FROM records WHERE workspace_uid = $1 AND number = $2`, sp.uid, n); err != nil {
			return err
		}
		return w.addTurns(ctx, ref, conversation, record...)
	})
}

// QueryRecords returns a page of records, and whether there are more after it.
func (c *Control) QueryRecords(ctx context.Context, ref AgentRef, conversation, workspace string, q Query) (all []StoredRecord, more bool, err error) {
	err = c.inConversation(ctx, ref, conversation, func(w *write, run Run, _ talk) error {
		sp, err := c.enter(ctx, w, run, ref, workspace, policy.Collections, "read")
		if err == nil {
			all, more, err = queryRecords(ctx, w, sp, q)
		}
		return err
	})
	return all, more, err
}

func queryRecords(ctx context.Context, db queryer, sp space, q Query) ([]StoredRecord, bool, error) {
	if _, err := sp.collection(q.Collection); err != nil {
		return nil, false, err
	}
	if q.Limit <= 0 {
		q.Limit = recordsPage
	}
	q.Limit, q.Offset = min(q.Limit, maxRecords), max(q.Offset, 0)
	equal, unset := map[string]any{}, []string{}
	for name, v := range q.Where {
		if v == nil {
			unset = append(unset, name)
		} else {
			equal[name] = v
		}
	}
	if hasNUL(q.Where) || strings.Contains(q.Sort, "\x00") {
		return nil, false, refuse("InvalidRequest", "a query must not contain the NUL character")
	}
	where, err := json.Marshal(equal)
	if err != nil {
		return nil, false, err
	}
	order, direction := `data->$5 `, `ASC`
	if q.Descending {
		direction = `DESC`
	}
	if order += direction + ` NULLS LAST, number`; q.Sort == "" {
		order = `$5::text, number ` + direction // the parameter must have a use
	}
	// The first condition can use the index, and the second makes it exact for
	// lists and objects, which may contain others.
	rows, err := db.Query(ctx, `SELECT`+recordColumns+`FROM records WHERE workspace_uid = $1 AND scope = $2 AND collection = $3 AND data @> $4::jsonb
			AND NOT EXISTS (SELECT FROM jsonb_each($4::jsonb) e WHERE data->e.key IS DISTINCT FROM e.value)
			AND NOT EXISTS (SELECT FROM unnest($6::text[]) k WHERE coalesce(data->k, 'null') <> 'null')
		ORDER BY `+order+` LIMIT $7 OFFSET $8`, sp.uid, sp.scope, q.Collection, where, q.Sort, unset, q.Limit+1, q.Offset)
	if err != nil {
		return nil, false, err
	}
	all, err := pgx.CollectRows(rows, scanRecord)
	if err != nil {
		return nil, false, err
	}
	more := len(all) > q.Limit
	if more {
		all = all[:q.Limit]
	}
	some, cut, err := fit(all)
	if len(some) == 0 && len(all) > 0 { // a page is never empty, or nobody could get past a large record
		some, cut = all[:1], len(all) > 1
	}
	return some, more || cut, err
}

// changeWorkspace checks a new spec against what a workspace holds. The lock
// keeps records from being added until the new spec is stored.
func (w *write) changeWorkspace(ctx context.Context, k spec.Key, uid string, next *spec.Workspace) error {
	if err := w.lockWorkspace(ctx, uid); err != nil {
		return err
	}
	rows, err := w.Query(ctx, `SELECT r.number, r.collection, r.data, coalesce(o.name, '') FROM records r LEFT JOIN objects o ON o.uid = r.run_uid
		WHERE r.workspace_uid = $1 ORDER BY r.number`, uid)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var collection, run string
		var data json.RawMessage
		if err := rows.Scan(&n, &collection, &data, &run); err != nil {
			return err
		}
		which := idOf("r", n)
		if run != "" {
			which += " of run " + run
		}
		i := slices.IndexFunc(next.Collections, func(c spec.Collection) bool { return c.Name == collection })
		if i < 0 {
			return unfit(k, "spec.collections", fmt.Sprintf("collection %s cannot be removed while it has records, such as %s", collection, which))
		}
		fields, err := decodeFields(data)
		if err != nil {
			return err
		}
		if _, err := fits(next.Collections[i], fields); err != nil {
			return unfit(k, fmt.Sprintf("spec.collections[%d].schema", i), fmt.Sprintf("record %s in %s would no longer fit: %v", which, collection, err))
		}
	}
	return rows.Err()
}

func unfit(k spec.Key, field, message string) error {
	e := refuse("ValidationFailed", "%s: %s", field, message)
	e.Fields = []spec.Problem{{Object: k, Field: field, Code: "RecordsExist", Message: message}}
	return e
}
