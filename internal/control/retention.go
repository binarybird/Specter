package control

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter/internal/audit"
	"specter/internal/gitrepo"
	"specter/internal/spec"
)

const unusedKept = 7 * 24 * time.Hour // content that nothing refers to

// Open prepares the data folder at start. It refuses one that belongs to
// another database, whose content would look unused here.
func (c *Control) Open(ctx context.Context) error {
	var id string
	if err := c.db.QueryRow(ctx, `SELECT id::text FROM installation`).Scan(&id); err != nil {
		return err
	}
	name := filepath.Join(c.data, "database-id")
	b, err := os.ReadFile(name)
	switch had := strings.TrimSpace(string(b)); {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	case had == "":
		if err := os.WriteFile(name+".new", []byte(id+"\n"), 0o600); err != nil {
			return err
		}
		if err := os.Rename(name+".new", name); err != nil {
			return err
		}
	case had != id:
		return fmt.Errorf("the data folder %s belongs to another database: use that database, or another folder", c.data)
	}
	if err := c.settleChanges(ctx); err != nil {
		return err
	}
	if err := c.openMaster(ctx); err != nil {
		return err
	}
	if err := errors.Join(c.removeLeftovers(ctx), c.RestoreBranches(ctx)); err != nil {
		c.Log.Error("some branches in Git may be behind; what agents and users see is right all the same", "error", err)
	}
	return c.SettleTools(ctx)
}

// removeLeftovers removes repositories that were half made, those of workspaces
// that are gone, and what a kill left in the others. Nothing else may be running.
func (c *Control) removeLeftovers(ctx context.Context) error {
	parent := filepath.Dir(c.repoDir("x"))
	dirs, err := os.ReadDir(parent)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var problems []error
	for _, d := range dirs {
		uid, isRepo := strings.CutSuffix(d.Name(), ".git")
		gone := strings.HasPrefix(d.Name(), "new-")
		if isRepo {
			if err := c.db.QueryRow(ctx, `SELECT NOT EXISTS (SELECT FROM workspaces WHERE uid::text = $1)`, uid).Scan(&gone); err != nil {
				return err
			}
		}
		if gone {
			problems = append(problems, os.RemoveAll(filepath.Join(parent, d.Name())))
		} else if isRepo {
			problems = append(problems, gitrepo.Recover(filepath.Join(parent, d.Name())))
		}
	}
	return errors.Join(problems...)
}

// Retain deletes what workspaces no longer have to keep. It may be repeated at
// any time. Trouble with one workspace does not hold up the others.
func (c *Control) Retain(ctx context.Context, now time.Time) error {
	rows, err := c.db.Query(ctx, selectStored+`WHERE o.kind = 'Workspace' ORDER BY o.uid`)
	if err != nil {
		return err
	}
	all, err := pgx.CollectRows(rows, scanStored)
	if err != nil {
		return err
	}
	var problems []error
	for _, s := range all {
		if err := c.retainWorkspace(ctx, s, now); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", s.Object.Key(), err))
		}
	}
	return errors.Join(append(problems, c.sweep(ctx, now))...)
}

func (c *Control) retainWorkspace(ctx context.Context, s Stored, now time.Time) error {
	if err := c.expire(ctx, s, now); err != nil {
		return err
	}
	// Git may only drop what no branch has once its branches are right.
	gone, err := c.restoreBranches(ctx, s.UID)
	if err != nil {
		return err
	}
	if _, err := os.Stat(c.repoDir(s.UID)); errors.Is(err, os.ErrNotExist) {
		return nil // nothing was ever written
	}
	repo, err := c.repo(ctx, s.UID)
	if err != nil {
		return err
	}
	if _, deleted := c.shrunk.LoadAndDelete(s.UID); !gone && !deleted {
		if untidy, err := repo.Untidy(); err != nil || !untidy {
			return err
		}
	}
	return repo.Collect(ctx)
}

// links are the artifacts that Markdown files on main link to, at a commit.
type links struct {
	commit string
	ids    map[string]bool
}

// expire deletes rows. Files must be read before the workspace is locked, so it
// starts again if they are needed and have changed.
func (c *Control) expire(ctx context.Context, s Stored, now time.Time) error {
	var linked *links
	for range attempts {
		w := &write{actor: systemActor, operation: uuid.NewString()}
		err := c.transact(ctx, w, func() error { return w.expireWorkspace(ctx, s, now, linked) })
		if !errors.Is(err, errMoved) {
			if Code(err) == "NotFound" { // deleted meanwhile
				return nil
			}
			return err
		}
		if linked, err = c.findLinks(ctx, s.UID); err != nil {
			return err
		}
	}
	return errors.New("its files change too often to see which artifacts they use")
}

func (w *write) expireWorkspace(ctx context.Context, s Stored, now time.Time, linked *links) error {
	if err := w.lockWorkspace(ctx, s.UID); err != nil {
		return err
	}
	s, err := get(ctx, w, s.Object.Key()) // as it is now
	if err != nil {
		return err
	}
	ws := s.Object.Spec.(*spec.Workspace)
	counts := map[string]any{}
	var total int64
	for _, part := range [][2]string{{"runs", "branches"}, {"commits", "commits"}, {"records", "records"}, {"workItems", "work_items"}} {
		tag, err := w.Exec(ctx, `DELETE FROM `+part[1]+` WHERE workspace_uid = $1 AND run_uid IN (SELECT uid FROM runs WHERE ended_at < $2)`,
			s.UID, now.Add(-time.Duration(ws.Retention.Runs)))
		if err != nil {
			return err
		}
		counts[part[0]] = tag.RowsAffected()
		total += tag.RowsAffected()
	}
	unused, err := w.unusedArtifacts(ctx, s.UID, ws, now, linked)
	if err != nil {
		return err
	}
	if total += int64(len(unused)); total == 0 {
		return nil
	}
	counts["artifacts"] = len(unused)
	if _, err := w.Exec(ctx, `DELETE FROM artifacts WHERE workspace_uid = $1 AND number = ANY($2)`, s.UID, unused); err != nil {
		return err
	}
	k := s.Object.Key()
	return w.audit(ctx, audit.Entry{Stream: k.Project, Action: "workspace.expired", Outcome: "succeeded",
		Target: audit.Target{Kind: k.Kind, ID: s.UID, Name: k.Name}, Details: counts})
}

// unusedArtifacts finds the artifacts that are old enough to go, and that no
// unfinished run, record or link needs.
func (w *write) unusedArtifacts(ctx context.Context, uid string, ws *spec.Workspace, now time.Time, linked *links) ([]int64, error) {
	rows, err := w.Query(ctx, `SELECT a.number FROM artifacts a LEFT JOIN runs r ON r.uid = a.run
		WHERE a.workspace_uid = $1 AND a.created_at < $2 AND (r.uid IS NULL OR r.ended_at IS NOT NULL) ORDER BY a.number`,
		uid, now.Add(-time.Duration(ws.Retention.Artifacts)))
	if err != nil {
		return nil, err
	}
	old, err := pgx.CollectRows(rows, pgx.RowTo[int64])
	if err != nil || len(old) == 0 {
		return nil, err
	}
	head, err := branchCommit(ctx, w, uid, mainBranch)
	if err != nil {
		return nil, err
	}
	if linked == nil || linked.commit != head {
		return nil, errMoved
	}
	used, err := w.recordedArtifacts(ctx, uid, ws)
	if err != nil {
		return nil, err
	}
	var unused []int64
	for _, n := range old {
		if id := idOf("a", n); !used[id] && !linked.ids[id] {
			unused = append(unused, n)
		}
	}
	return unused, nil
}

// recordedArtifacts are those that records refer to.
func (w *write) recordedArtifacts(ctx context.Context, uid string, ws *spec.Workspace) (map[string]bool, error) {
	rows, err := w.Query(ctx, `SELECT collection, data FROM records WHERE workspace_uid = $1`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	used := map[string]bool{}
	for rows.Next() {
		var name string
		var data json.RawMessage
		if err := rows.Scan(&name, &data); err != nil {
			return nil, err
		}
		fields, err := decodeFields(data)
		if err != nil {
			return nil, err
		}
		col, _ := ws.Collection(name)
		for _, ref := range spec.ArtifactRefs(col.Schema, fields) {
			used[ref.ID] = true
		}
	}
	return used, rows.Err()
}

var artifactLink = regexp.MustCompile(`\bartifact:(a[1-9][0-9]*)\b`)

func (c *Control) findLinks(ctx context.Context, uid string) (*links, error) {
	head, err := branchCommit(ctx, c.db, uid, mainBranch)
	found := &links{head, map[string]bool{}}
	if err != nil || head == "" {
		return found, err
	}
	repo, err := c.repo(ctx, uid)
	if err != nil {
		return nil, err
	}
	files, err := repo.List(ctx, head, nil)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if ext := strings.ToLower(path.Ext(f.Path)); ext != ".md" && ext != ".markdown" {
			continue
		}
		text, err := wholeFile(ctx, repo, head, f.Path)
		if err != nil {
			return nil, err
		}
		for _, m := range artifactLink.FindAllSubmatch(text, -1) {
			found.ids[string(m[1])] = true
		}
	}
	return found, nil
}

func wholeFile(ctx context.Context, repo *gitrepo.Repo, commit, name string) ([]byte, error) {
	r, err := repo.Read(ctx, commit, name)
	if err != nil {
		return nil, err
	}
	text, err := io.ReadAll(r)
	return text, errors.Join(err, r.Close())
}

// sweep deletes artifact content that nothing refers to any more.
func (c *Control) sweep(ctx context.Context, now time.Time) error {
	store, err := c.blobs()
	if err != nil {
		return err
	}
	_, err = store.Sweep(func(hash string) (used bool, err error) {
		err = c.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM artifacts WHERE hash = $1)`, hash).Scan(&used)
		return used, err
	}, now.Add(-unusedKept))
	return err
}

// emptied checks that a workspace may be deleted, and locks it.
func (w *write) emptied(ctx context.Context, k spec.Key, uid string, data bool) error {
	if err := w.lockWorkspace(ctx, uid); err != nil {
		return err
	}
	rows, err := w.Query(ctx, `SELECT o.name FROM runs r JOIN objects o USING (uid) JOIN snapshots s ON s.hash = r.snapshot
		WHERE r.ended_at IS NULL AND strpos(s.body, $1) > 0 ORDER BY o.name`, uid)
	if err != nil {
		return err
	}
	runs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	if len(runs) > 0 {
		return refuse("StillReferenced", "%s is still used by unfinished runs: %s", k, strings.Join(runs, ", "))
	}
	if data {
		return nil
	}
	var holds []string
	for _, part := range [][2]string{{"commit", "commits"}, {"record", "records"}, {"work item", "work_items"}, {"artifact", "artifacts"}} {
		var n int
		if err := w.QueryRow(ctx, `SELECT count(*) FROM `+part[1]+` WHERE workspace_uid = $1`, uid).Scan(&n); err != nil {
			return err
		}
		if n == 1 {
			holds = append(holds, "1 "+part[0])
		} else if n > 1 {
			holds = append(holds, fmt.Sprintf("%d %ss", n, part[0]))
		}
	}
	if len(holds) > 0 {
		return refuse("HasData", "%s holds %s. To delete them too, use --delete-data", k, strings.Join(holds, ", "))
	}
	return nil
}

type branchOf struct{ Workspace, Name string }

// lockRunData locks the workspaces with a run's data, and returns its branches.
func (w *write) lockRunData(ctx context.Context, run string) ([]branchOf, error) {
	if _, err := w.Exec(ctx, `SELECT FROM workspaces WHERE uid IN (SELECT workspace_uid FROM branches WHERE run_uid = $1
		UNION SELECT workspace_uid FROM artifacts WHERE run_uid = $1) ORDER BY uid FOR UPDATE`, run); err != nil {
		return nil, err
	}
	rows, err := w.Query(ctx, `SELECT workspace_uid::text, name FROM branches WHERE run_uid = $1`, run)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[branchOf])
}

// removeBranches removes a deleted run's branches from Git. If it fails, Retain
// makes up for it.
func (c *Control) removeBranches(ctx context.Context, all []branchOf) {
	for _, b := range all {
		if _, err := os.Stat(c.repoDir(b.Workspace)); err != nil {
			continue // nothing was ever written
		}
		repo, err := c.repo(ctx, b.Workspace)
		if err != nil {
			c.Log.Error("cannot open a repository", "workspace", b.Workspace, "error", err)
			continue
		}
		leave, err := c.turns.enter(ctx, b.Workspace, b.Name)
		if err != nil {
			return
		}
		c.publishBranch(ctx, repo, b.Workspace, b.Name)
		c.shrunk.Store(b.Workspace, true)
		leave()
	}
}
