package control

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/spec"
)

type ApplyOptions struct {
	DryRun     bool
	IfRevision int64 // zero means any
}

type Change struct {
	Key      spec.Key `json:"key"`
	Action   string   `json:"action"` // created, updated or unchanged
	Revision int64    `json:"revision"`
}

type Stored struct {
	UID       string      `json:"uid"`
	Revision  int64       `json:"revision"`
	CreatedAt time.Time   `json:"createdAt"`
	UpdatedAt time.Time   `json:"updatedAt"`
	Object    spec.Object `json:"object"`
	Status    any         `json:"status,omitempty"` // *RunStatus or *SecretStatus
}

// Apply stores all of the objects, or none.
func (c *Control) Apply(ctx context.Context, by Caller, objs []*spec.Object, o ApplyOptions) ([]Change, error) {
	if o.IfRevision != 0 && len(objs) != 1 {
		return nil, refuse("InvalidRequest", "ifRevision needs exactly one object, not %d", len(objs))
	}
	return change(ctx, c, by, "apply", []any{objs, o}, o.DryRun, func(w *write) ([]Change, error) {
		projects := map[string]bool{}
		for _, obj := range objs {
			projects[obj.Metadata.Project] = true
		}
		for _, p := range slices.Sorted(maps.Keys(projects)) {
			if err := lockProject(ctx, w, p); err != nil {
				return nil, err
			}
		}
		var lookupErr error
		problems := spec.Validate(objs, func(k spec.Key) (*spec.Object, bool) {
			s, err := get(ctx, w, k)
			if err != nil && Code(err) != "NotFound" {
				lookupErr = err
			}
			return &s.Object, err == nil
		})
		if lookupErr != nil {
			return nil, lookupErr
		}
		if len(problems) == 0 {
			var err error
			if problems, err = w.checkSecretUsers(ctx, objs); err != nil {
				return nil, err
			}
			held, err := w.findSecrets(ctx, objs)
			if err != nil {
				return nil, err
			}
			problems = append(problems, held...)
		}
		if len(problems) != 0 {
			e := refuse("ValidationFailed", "%s", problems[0])
			e.Fields = problems
			return nil, e
		}
		if err := w.lockRuns(ctx, objs); err != nil {
			return nil, err
		}
		// Runs go last, because they pin what the same apply defines.
		ordered := slices.Clone(objs)
		slices.SortStableFunc(ordered, func(a, b *spec.Object) int { return isRun(a) - isRun(b) })
		done := map[spec.Key]Change{}
		for _, obj := range ordered {
			ch, err := w.applyOne(ctx, obj, o.IfRevision)
			if err != nil {
				return nil, err
			}
			done[obj.Key()] = ch
		}
		changes := make([]Change, len(objs))
		for i, obj := range objs {
			changes[i] = done[obj.Key()]
		}
		return changes, nil
	})
}

// checkSecretUsers looks for stored objects that changed secrets would leave
// without the key they use.
func (w *write) checkSecretUsers(ctx context.Context, objs []*spec.Object) ([]spec.Problem, error) {
	changed := map[spec.Key]bool{}
	for _, o := range objs {
		changed[o.Key()] = true
	}
	var problems []spec.Problem
	for _, o := range objs {
		if o.Kind != "Secret" {
			continue
		}
		rows, err := w.Query(ctx, selectStored+`WHERE o.project = $1 AND o.kind IN ('ModelEndpoint', 'ToolServer') ORDER BY o.kind, o.name`, o.Metadata.Project)
		if err != nil {
			return nil, err
		}
		stored, err := pgx.CollectRows(rows, scanStored)
		if err != nil {
			return nil, err
		}
		var users []*spec.Object
		for i := range stored {
			if !changed[stored[i].Object.Key()] { // those were checked with the rest
				users = append(users, &stored[i].Object)
			}
		}
		problems = append(problems, spec.CheckUsers(o, users)...)
	}
	return problems, nil
}

// lockRuns locks the runs that an apply may change before anything else, since
// agents lock their run and then its workspace.
func (w *write) lockRuns(ctx context.Context, objs []*spec.Object) error {
	var projects, names []string
	for _, o := range objs {
		if k := o.Key(); k.Kind == "TeamRun" {
			projects, names = append(projects, k.Project), append(names, k.Name)
		}
	}
	if names == nil {
		return nil
	}
	_, err := w.Exec(ctx, `SELECT FROM runs r JOIN objects o USING (uid) WHERE o.kind = 'TeamRun'
		AND (o.project, o.name) IN (SELECT * FROM unnest($1::text[], $2::text[])) ORDER BY r.uid FOR UPDATE OF r`, projects, names)
	return err
}

func isRun(o *spec.Object) int {
	if o.Kind == "TeamRun" {
		return 1
	}
	return 0
}

func (w *write) applyOne(ctx context.Context, o *spec.Object, ifRevision int64) (Change, error) {
	k := o.Key()
	specJSON, err := json.Marshal(o.Spec)
	if err != nil {
		return Change{}, err
	}
	labels := o.Metadata.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	var uid string
	var revision int64
	var same bool
	err = w.QueryRow(ctx, `SELECT o.uid, o.revision, r.spec = $4::jsonb AND o.labels = $5::jsonb
		FROM objects o JOIN object_revisions r USING (uid, revision)
		WHERE o.project = $1 AND o.kind = $2 AND o.name = $3 FOR UPDATE OF o`,
		k.Project, k.Kind, k.Name, specJSON, labels).Scan(&uid, &revision, &same)
	created := errors.Is(err, pgx.ErrNoRows)
	if err != nil && !created {
		return Change{}, err
	}
	if ifRevision != 0 && ifRevision != revision {
		if created {
			return Change{}, refuse("RevisionConflict", "%s does not exist, so it is not at revision %d.", k, ifRevision)
		}
		return Change{}, refuse("RevisionConflict", "%s is at revision %d, not %d.", k, revision, ifRevision)
	}
	if same {
		return Change{k, "unchanged", revision}, nil
	}
	if created {
		uid, revision = uuid.NewString(), 1
		if _, err := w.Exec(ctx, `INSERT INTO objects (uid, project, kind, name, revision, labels, created_at, updated_at)
			VALUES ($1, $2, $3, $4, 1, $5, now(), now())`, uid, k.Project, k.Kind, k.Name, labels); err != nil {
			return Change{}, err
		}
		if err := w.storeRevision(ctx, k, uid, 1, specJSON, "created"); err != nil {
			return Change{}, err
		}
		var err error
		switch s := o.Spec.(type) {
		case *spec.TeamRun:
			err = w.createRun(ctx, k, uid, s)
		case *spec.Workspace:
			err = w.createWorkspace(ctx, uid)
		case *spec.Secret:
			err = w.secretsChanged(ctx, k.Project)
		}
		return Change{k, "created", 1}, err
	}
	switch s := o.Spec.(type) {
	case *spec.TeamRun:
		err = w.updateRun(ctx, k, uid, s)
	case *spec.Workspace:
		err = w.changeWorkspace(ctx, k, uid, s)
	case *spec.Secret:
		err = w.keepKeys(ctx, k, uid, s.Keys)
	}
	if err != nil {
		return Change{}, err
	}
	revision++
	if _, err := w.Exec(ctx, `UPDATE objects SET revision = $2, labels = $3, updated_at = now() WHERE uid = $1`, uid, revision, labels); err != nil {
		return Change{}, err
	}
	return Change{k, "updated", revision}, w.storeRevision(ctx, k, uid, revision, specJSON, "updated")
}

func (w *write) storeRevision(ctx context.Context, k spec.Key, uid string, revision int64, specJSON []byte, what string) error {
	if _, err := w.Exec(ctx, `INSERT INTO object_revisions (uid, revision, spec) VALUES ($1, $2, $3)`, uid, revision, specJSON); err != nil {
		return err
	}
	details := map[string]any{"change": what, "revision": revision, "transaction": w.operation}
	if revision > 1 {
		details["previousRevision"] = revision - 1
	}
	return w.audit(ctx, audit.Entry{Stream: k.Project, Action: "object.applied", Outcome: "succeeded",
		Target: audit.Target{Kind: k.Kind, ID: uid, Name: k.Name}, Details: details})
}

type queryer interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

const selectStored = `SELECT o.uid, o.revision, o.created_at, o.updated_at, o.project, o.kind, o.name, o.labels, r.spec
	FROM objects o JOIN object_revisions r USING (uid, revision) `

func scanStored(row pgx.CollectableRow) (Stored, error) {
	var s Stored
	var b []byte
	m := &s.Object.Metadata
	s.Object.APIVersion = spec.APIVersion
	err := row.Scan(&s.UID, &s.Revision, &s.CreatedAt, &s.UpdatedAt, &m.Project, &s.Object.Kind, &m.Name, &m.Labels, &b)
	if err == nil {
		s.Object.Spec, err = spec.DecodeSpec(s.Object.Kind, b)
	}
	return s, err
}

func get(ctx context.Context, q queryer, k spec.Key) (Stored, error) {
	rows, err := q.Query(ctx, selectStored+`WHERE o.project = $1 AND o.kind = $2 AND o.name = $3`, k.Project, k.Kind, k.Name)
	if err != nil {
		return Stored{}, err
	}
	s, err := pgx.CollectExactlyOneRow(rows, scanStored)
	if errors.Is(err, pgx.ErrNoRows) {
		return Stored{}, refuse("NotFound", "there is no %s in project %s", k, k.Project)
	}
	return s, err
}

func (c *Control) Get(ctx context.Context, k spec.Key) (Stored, error) {
	s, err := get(ctx, c.db, k)
	if err == nil {
		err = c.addStatus(ctx, &s)
	}
	return s, err
}

func (c *Control) addStatus(ctx context.Context, s *Stored) error {
	switch s.Object.Kind {
	case "TeamRun":
		status, err := c.runStatus(ctx, s.UID)
		if err == nil {
			s.Status = status
		}
		return err
	case "Secret":
		status, err := c.secretStatus(ctx, *s)
		if err == nil {
			s.Status = status
		}
		return err
	}
	return nil
}

// List returns a project's objects of one kind, by name.
func (c *Control) List(ctx context.Context, project, kind string) ([]Stored, error) {
	rows, err := c.db.Query(ctx, selectStored+`WHERE o.project = $1 AND o.kind = $2 ORDER BY o.name`, project, kind)
	if err != nil {
		return nil, err
	}
	all, err := pgx.CollectRows(rows, scanStored)
	for i := range all {
		if err != nil {
			break
		}
		err = c.addStatus(ctx, &all[i])
	}
	return all, err
}

func (c *Control) Delete(ctx context.Context, by Caller, k spec.Key, data bool) error {
	var branches []branchOf // of a run
	var folder string       // of a workspace
	_, err := change(ctx, c, by, "delete", []any{k, data}, false, func(w *write) (struct{}, error) {
		var none struct{}
		if err := lockProject(ctx, w, k.Project); err != nil {
			return none, err
		}
		s, err := get(ctx, w, k)
		if err != nil {
			return none, err
		}
		rows, err := w.Query(ctx, selectStored+`WHERE o.project = $1 ORDER BY o.kind, o.name`, k.Project)
		if err != nil {
			return none, err
		}
		all, err := pgx.CollectRows(rows, scanStored)
		if err != nil {
			return none, err
		}
		var users []string
		for _, o := range all {
			if slices.Contains(o.Object.Refs(), k) {
				users = append(users, o.Object.Key().String())
			}
		}
		if k.Kind == "Secret" {
			runs, err := w.runsUsing(ctx, k)
			if err != nil {
				return none, err
			}
			users = append(users, runs...)
		}
		if len(users) != 0 {
			return none, refuse("StillReferenced", "%s is still used by %s", k, strings.Join(users, ", "))
		}
		switch k.Kind {
		case "TeamRun":
			if err := w.checkRunEnded(ctx, k, s.UID); err != nil {
				return none, err
			}
			if branches, err = w.lockRunData(ctx, s.UID); err != nil {
				return none, err
			}
		case "Workspace":
			if err := w.emptied(ctx, k, s.UID, data); err != nil {
				return none, err
			}
			folder = c.repoDir(s.UID)
		case "Secret":
			if err := w.keepKeys(ctx, k, s.UID, nil); err != nil {
				return none, err
			}
		}
		if _, err := w.Exec(ctx, `DELETE FROM objects WHERE uid = $1`, s.UID); err != nil {
			return none, err
		}
		return none, w.audit(ctx, audit.Entry{Stream: k.Project, Action: "object.deleted", Outcome: "succeeded",
			Target: audit.Target{Kind: k.Kind, ID: s.UID, Name: k.Name}, Details: map[string]any{"revision": s.Revision}})
	})
	if err != nil {
		return err
	}
	c.removeBranches(ctx, branches)
	if folder != "" {
		if err := os.RemoveAll(folder); err != nil {
			c.Log.Error("cannot remove the files of a deleted workspace; will do so at the next start", "folder", folder, "error", err)
		}
	}
	return nil
}
