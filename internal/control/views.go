package control

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/spec"
)

// What users may see of a workspace: all of it. Without a run, that is what
// all runs share. A read that returns content is recorded before it happens.

const shownHistory = 200

// Looking is a request to see a part of a workspace.
type Looking struct {
	Workspace        spec.Key
	Run, Path        string
	Commit, From, To string
	Collection       string
	Offset           int    // of records
	After            string // name of a work item
}

// lookAt finds a workspace as a run sees it.
func (c *Control) lookAt(ctx context.Context, l Looking) (space, Run, error) {
	s, err := get(ctx, c.db, l.Workspace)
	if err != nil {
		return space{}, Run{}, err
	}
	if l.Run == "" {
		return spaceOf(s, "none", Run{}), Run{}, nil
	}
	r, err := get(ctx, c.db, spec.Key{Project: l.Workspace.Project, Kind: "TeamRun", Name: l.Run})
	if err != nil {
		return space{}, Run{}, err
	}
	run, err := getRun(ctx, c.db, r.UID, "")
	if err != nil {
		return space{}, run, err
	}
	p, err := loadSnapshot(ctx, c.db, run.Snapshot)
	if err != nil {
		return space{}, run, err
	}
	for _, u := range p.team().Workspaces {
		if u.WorkspaceRef == l.Workspace.Name {
			return spaceOf(s, u.Isolation, run), run, nil
		}
	}
	return space{}, run, refuse("NotFound", "run %s does not use workspace %s", l.Run, l.Workspace.Name)
}

func (c *Control) recordRead(ctx context.Context, by Caller, l Looking, sp space, run Run, part string) error {
	details := map[string]any{"part": part}
	for name, v := range map[string]string{"path": l.Path, "commit": l.Commit, "from": l.From, "to": l.To, "collection": l.Collection} {
		if v != "" {
			details[name] = v
		}
	}
	_, err := c.record(ctx, by, audit.Entry{Stream: l.Workspace.Project, Action: "workspace.read", Outcome: "succeeded",
		Target: audit.Target{Kind: "Workspace", ID: sp.uid, Name: sp.name}, Context: audit.Context{Run: run.UID}, Details: details})
	return err
}

// openFiles finds a commit and the paths to show.
func (c *Control) openFiles(ctx context.Context, l *Looking) (v view, run Run, err error) {
	if v.space, run, err = c.lookAt(ctx, *l); err != nil {
		return v, run, err
	}
	if v.prefixes, err = visible(v.space, l.Path, true, nil); err != nil {
		return v, run, err
	}
	l.Path = ""
	if v.prefixes != nil {
		l.Path = v.prefixes[0]
	}
	if v.commit, err = resolveCommit(ctx, c.db, v.space, l.Commit); err != nil {
		return v, run, err
	}
	v.repo, err = c.repo(ctx, v.uid)
	return v, run, err
}

func (c *Control) ViewFiles(ctx context.Context, l Looking) ([]gitrepo.File, error) {
	v, _, err := c.openFiles(ctx, &l)
	if err != nil {
		return nil, err
	}
	return v.repo.List(ctx, v.commit, v.prefixes)
}

// ViewFile returns the bytes of a file.
func (c *Control) ViewFile(ctx context.Context, by Caller, l Looking) (gitrepo.File, io.ReadCloser, error) {
	v, run, err := c.openFiles(ctx, &l)
	if err != nil {
		return gitrepo.File{}, nil, err
	}
	if l.Path == "" {
		return gitrepo.File{}, nil, refuse("InvalidRequest", "name a file")
	}
	f, err := v.repo.Stat(ctx, v.commit, l.Path)
	if err != nil {
		return f, nil, fileError(err)
	}
	if err := c.recordRead(ctx, by, l, v.space, run, "file"); err != nil {
		return f, nil, err
	}
	r, err := v.repo.Read(ctx, v.commit, l.Path)
	return f, r, err
}

func (c *Control) ViewHistory(ctx context.Context, by Caller, l Looking) ([]gitrepo.Entry, error) {
	v, run, err := c.openFiles(ctx, &l)
	if err != nil {
		return nil, err
	}
	if err := c.recordRead(ctx, by, l, v.space, run, "history"); err != nil {
		return nil, err
	}
	return v.repo.History(ctx, v.commit, v.prefixes, shownHistory)
}

const maxShownDiff = 5 << 20

// ViewDiff shows what changed between two commits. Without the first, it is
// what the run has changed.
func (c *Control) ViewDiff(ctx context.Context, by Caller, l Looking) (text string, more bool, err error) {
	l.Commit = l.To
	v, run, err := c.openFiles(ctx, &l)
	if err != nil {
		return "", false, err
	}
	l.Commit = ""
	var from string
	switch {
	case l.From != "":
		if from, err = resolveCommit(ctx, c.db, v.space, l.From); err != nil {
			return "", false, err
		}
	case v.owner == nil:
		return "", false, refuse("InvalidRequest", "name the commit to compare from, because these files belong to no single run")
	default:
		main, err := branchCommit(ctx, c.db, v.uid, mainBranch)
		if err != nil {
			return "", false, err
		}
		if from, err = v.repo.Fork(ctx, main, v.commit); err != nil {
			return "", false, err
		}
	}
	if err := c.recordRead(ctx, by, l, v.space, run, "diff"); err != nil {
		return "", false, err
	}
	return v.repo.Diff(ctx, from, v.commit, v.prefixes, maxShownDiff)
}

func (c *Control) ViewRecords(ctx context.Context, by Caller, l Looking) ([]StoredRecord, bool, error) {
	sp, run, err := c.lookAt(ctx, l)
	if err != nil {
		return nil, false, err
	}
	if _, err := sp.collection(l.Collection); err != nil {
		return nil, false, err
	}
	if err := c.recordRead(ctx, by, l, sp, run, "records"); err != nil {
		return nil, false, err
	}
	return queryRecords(ctx, c.db, sp, Query{Collection: l.Collection, Offset: l.Offset, Limit: maxRecords})
}

func (c *Control) ViewArtifacts(ctx context.Context, by Caller, l Looking) ([]Artifact, error) {
	sp, run, err := c.lookAt(ctx, l)
	if err != nil {
		return nil, err
	}
	if err := c.recordRead(ctx, by, l, sp, run, "artifacts"); err != nil {
		return nil, err
	}
	rows, err := c.db.Query(ctx, selectArtifact+`ORDER BY number`, sp.uid, sp.scope)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, sp.scanArtifact)
}

// ViewArtifact returns an artifact of any run.
func (c *Control) ViewArtifact(ctx context.Context, by Caller, k spec.Key, id string) (a Artifact, content io.ReadCloser, err error) {
	sp, _, err := c.lookAt(ctx, Looking{Workspace: k})
	if err != nil {
		return a, nil, err
	}
	missing := refuse("NotFound", "there is no artifact %q in workspace %s", id, k.Name)
	n, ok := numberOf("a", id)
	if !ok {
		return a, nil, missing
	}
	var run *string
	err = c.db.QueryRow(ctx, `SELECT scope::text, run::text FROM artifacts WHERE workspace_uid = $1 AND number = $2`, sp.uid, n).Scan(&sp.scope, &run)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, nil, missing
	}
	if err != nil {
		return a, nil, err
	}
	if a, err = getArtifact(ctx, c.db, sp, id); err != nil {
		return a, nil, err
	}
	e := audit.Entry{Stream: k.Project, Action: "artifact.read", Outcome: "succeeded",
		Target: audit.Target{Kind: "Workspace", ID: sp.uid, Name: sp.name}, Details: map[string]any{"artifact": id}}
	if run != nil {
		e.Context.Run = *run
	}
	if _, err := c.record(ctx, by, e); err != nil {
		return a, nil, err
	}
	content, err = c.openArtifact(a)
	return a, content, err
}

func (c *Control) ViewWork(ctx context.Context, by Caller, l Looking) ([]WorkItem, bool, error) {
	sp, run, err := c.lookAt(ctx, l)
	if err != nil {
		return nil, false, err
	}
	if err := c.recordRead(ctx, by, l, sp, run, "work"); err != nil {
		return nil, false, err
	}
	return listWork(ctx, c.db, sp, "", "", "", l.After)
}

// Usage is the size of each part of a workspace, for all runs together.
type Usage struct {
	Files         int64     `json:"files"` // bytes on disk, with all history
	MaxFiles      spec.Size `json:"maxFiles"`
	Commits       int64     `json:"commits"`
	Branches      int64     `json:"branches"`
	Records       int64     `json:"records"`
	RecordBytes   int64     `json:"recordBytes"`
	Artifacts     int64     `json:"artifacts"`
	ArtifactBytes int64     `json:"artifactBytes"`
	Claimed       int64     `json:"claimed"`
	Done          int64     `json:"done"`
}

func (c *Control) WorkspaceUsage(ctx context.Context, k spec.Key) (u Usage, err error) {
	sp, _, err := c.lookAt(ctx, Looking{Workspace: k})
	if err != nil {
		return u, err
	}
	u.MaxFiles = sp.spec.Files.MaxSize
	if err := c.db.QueryRow(ctx, `SELECT (SELECT count(*) FROM commits WHERE workspace_uid = $1), (SELECT count(*) FROM branches WHERE workspace_uid = $1),
		r.n, r.size, a.n, a.size, w.claimed, w.done FROM
		(SELECT count(*) AS n, coalesce(sum(octet_length(data::text)), 0)::bigint AS size FROM records WHERE workspace_uid = $1) r,
		(SELECT count(*) AS n, coalesce(sum(size), 0)::bigint AS size FROM artifacts WHERE workspace_uid = $1) a,
		(SELECT count(*) FILTER (WHERE state = 'claimed') AS claimed, count(*) FILTER (WHERE state = 'done') AS done FROM work_items WHERE workspace_uid = $1) w`,
		sp.uid).Scan(&u.Commits, &u.Branches, &u.Records, &u.RecordBytes, &u.Artifacts, &u.ArtifactBytes, &u.Claimed, &u.Done); err != nil {
		return u, err
	}
	if _, err := os.Stat(c.repoDir(sp.uid)); errors.Is(err, os.ErrNotExist) {
		return u, nil // nothing was ever written
	}
	repo, err := c.repo(ctx, sp.uid)
	if err != nil {
		return u, err
	}
	u.Files, err = repo.Size(ctx)
	return u, err
}

// Activity counts what an agent did in a workspace during a run.
type Activity struct {
	Agent         string `json:"agent"`
	Workspace     string `json:"workspace"`
	Commits       int    `json:"commits"`
	Records       int    `json:"records"`
	Confirmations int    `json:"confirmations"` // records of others that it changed last
	Artifacts     int    `json:"artifacts"`
	Claimed       int    `json:"claimed"` // and not finished
	Done          int    `json:"done"`
}

func getActivity(ctx context.Context, q queryer, run Run) ([]Activity, error) {
	rows, err := q.Query(ctx, `SELECT agent, o.name, sum(commits)::int, sum(records)::int, sum(confirmations)::int, sum(artifacts)::int, sum(claimed)::int, sum(done)::int FROM (
			SELECT author AS agent, workspace_uid, 1 AS commits, 0 AS records, 0 AS confirmations, 0 AS artifacts, 0 AS claimed, 0 AS done FROM commits WHERE run = $1
			UNION ALL SELECT author, workspace_uid, 0, 1, 0, 0, 0, 0 FROM records WHERE run = $1
			UNION ALL SELECT editor, workspace_uid, 0, 0, 1, 0, 0, 0 FROM records WHERE editor <> author AND editor LIKE $2 || '/%' AND (run = $1 OR run_uid IS NULL)
				AND workspace_uid IN (SELECT uid FROM objects WHERE project = $3)
			UNION ALL SELECT author, workspace_uid, 0, 0, 0, 1, 0, 0 FROM artifacts WHERE run = $1
			UNION ALL SELECT holder, workspace_uid, 0, 0, 0, 0, CASE state WHEN 'claimed' THEN 1 ELSE 0 END, CASE state WHEN 'done' THEN 1 ELSE 0 END FROM work_items WHERE run = $1
		) AS did JOIN objects o ON o.uid = did.workspace_uid GROUP BY agent, o.name ORDER BY agent, o.name`, run.UID, run.Name, run.Project)
	if err != nil {
		return nil, fmt.Errorf("count the work of %s: %w", run.Name, err)
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Activity])
}
