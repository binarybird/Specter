package control

import (
	"context"
	"errors"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

// PostgreSQL decides what a workspace holds. File and artifact content is
// written first, and exists only once a transaction refers to it. Within a
// transaction, the run's row is locked before the workspace's, and that before
// anything in it. No Git or file work happens while a lock is held.

const mainBranch = "main"

func runBranch(run string) string { return "run/" + run }

// space is one part of a workspace: what a run sees, or with isolation: none,
// what everybody sees.
type space struct {
	uid, name string
	scope     string
	branch    string  // where its files are
	owner     *string // the run it goes with, or nil if it is shared
	spec      spec.Workspace

	team   *spec.Team
	member string
}

func spaceOf(s Stored, isolation string, run Run) space {
	sp := space{uid: s.UID, name: s.Object.Metadata.Name, scope: s.UID, branch: mainBranch, spec: *s.Object.Spec.(*spec.Workspace)}
	if isolation == "run" {
		sp.scope, sp.branch, sp.owner = run.UID, runBranch(run.Name), &run.UID
	}
	return sp
}

// usable is the only way into a workspace for an agent. Without a name, it
// finds the only workspace in which the member has that part. Access is as the
// run started, while the schemas and limits are the current ones.
func (c *Control) usable(ctx context.Context, q queryer, run Run, member, name string, part policy.Part, level string) (space, error) {
	p, err := loadSnapshot(ctx, q, run.Snapshot)
	if err != nil {
		return space{}, err
	}
	team := p.team()
	if name == "" {
		var names []string
		for _, u := range team.Workspaces {
			if policy.Workspace(&team, member, u.WorkspaceRef, part, "read") {
				names = append(names, u.WorkspaceRef)
			}
		}
		switch len(names) {
		case 0:
			return space{}, refuse("Denied", "you have no access to %s in any workspace", partText(part))
		case 1:
			name = names[0]
		default:
			return space{}, refuse("InvalidRequest", "you use several workspaces, so name one: %s", strings.Join(names, ", "))
		}
	}
	for _, u := range team.Workspaces {
		if u.WorkspaceRef != name {
			continue
		}
		if !policy.Workspace(&team, member, name, part, level) {
			return space{}, refuse("Denied", "you do not have %s access to %s in workspace %s", level, partText(part), name)
		}
		s, err := get(ctx, q, spec.Key{Project: run.Project, Kind: "Workspace", Name: name})
		if err != nil {
			return space{}, err
		}
		sp := spaceOf(s, u.Isolation, run)
		sp.team, sp.member = &team, member
		return sp, nil
	}
	return space{}, refuse("NotFound", "your team has no workspace named %q", name)
}

func partText(p policy.Part) string {
	switch p {
	case policy.Collections:
		return "records"
	case policy.WorkLog:
		return "the work log"
	}
	return string(p)
}

// enter finds which member a conversation's agent is, and its space.
func (c *Control) enter(ctx context.Context, w *write, run Run, ref AgentRef, name string, part policy.Part, level string) (space, error) {
	var member string
	if err := w.QueryRow(ctx, `SELECT member FROM agents WHERE uid = $1`, ref.UID).Scan(&member); err != nil {
		return space{}, err
	}
	return c.usable(ctx, w, run, member, name, part, level)
}

// changing refuses changes to a workspace that belong to no task.
func (t talk) changing() error {
	if t.kind != "task" {
		return refuse("InvalidRequest", "a workspace can be changed only while working on a task")
	}
	return t.handedIn()
}

// lockWorkspace makes changes to a workspace happen in turn.
func (w *write) lockWorkspace(ctx context.Context, uid string) error {
	var one int
	err := w.QueryRow(ctx, `SELECT 1 FROM workspaces WHERE uid = $1 FOR UPDATE`, uid).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("NotFound", "the workspace no longer exists")
	}
	return err
}

func (w *write) createWorkspace(ctx context.Context, uid string) error {
	if _, err := w.Exec(ctx, `INSERT INTO workspaces (uid) VALUES ($1)`, uid); err != nil {
		return err
	}
	_, err := w.Exec(ctx, `INSERT INTO branches (workspace_uid, name) VALUES ($1, $2)`, uid, mainBranch)
	return err
}

// startBranches gives a run its own branch of each workspace it does not share,
// starting from what main is now.
func (w *write) startBranches(ctx context.Context, run Run, team spec.Team) error {
	for _, u := range team.Workspaces {
		if u.Isolation != "run" {
			continue
		}
		s, err := get(ctx, w, spec.Key{Project: run.Project, Kind: "Workspace", Name: u.WorkspaceRef})
		if err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `INSERT INTO branches (workspace_uid, name, run_uid, commit) SELECT workspace_uid, $2, $3, commit
			FROM branches WHERE workspace_uid = $1 AND name = $4`, s.UID, runBranch(run.Name), run.UID, mainBranch); err != nil {
			return err
		}
	}
	return nil
}

func (c *Control) repoDir(uid string) string {
	return filepath.Join(c.data, "repositories", uid+".git")
}

func (c *Control) repo(ctx context.Context, uid string) (*gitrepo.Repo, error) {
	return gitrepo.Open(ctx, c.repoDir(uid))
}

func branchCommit(ctx context.Context, q queryer, uid, branch string) (commit string, err error) {
	err = q.QueryRow(ctx, `SELECT commit FROM branches WHERE workspace_uid = $1 AND name = $2`, uid, branch).Scan(&commit)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", refuse("NotFound", "the files of this run no longer exist")
	}
	return commit, err
}

// turnstile lets changes to one branch happen in turn. That is for speed: what
// makes them safe is the check of the branch's commit in PostgreSQL.
type turnstile [64]chan struct{}

func newTurnstile() (t turnstile) {
	for i := range t {
		t[i] = make(chan struct{}, 1)
	}
	return t
}

func (t *turnstile) enter(ctx context.Context, uid, branch string) (leave func(), err error) {
	h := fnv.New32a()
	h.Write([]byte(uid + "/" + branch))
	gate := t[h.Sum32()%uint32(len(t))]
	select {
	case gate <- struct{}{}:
		return func() { <-gate }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// followBranch sets a branch in Git to what PostgreSQL says. The caller has
// the branch's turn.
func (c *Control) followBranch(ctx context.Context, repo *gitrepo.Repo, uid, branch string) error {
	commit, err := branchCommit(ctx, c.db, uid, branch)
	if err != nil && Code(err) != "NotFound" {
		return err
	}
	return repo.SetBranch(ctx, branch, commit)
}

// RestoreBranches sets every branch in Git to what PostgreSQL says, in case
// Specter stopped between the two.
func (c *Control) RestoreBranches(ctx context.Context) error {
	rows, err := c.db.Query(ctx, `SELECT uid FROM workspaces ORDER BY uid`)
	if err != nil {
		return err
	}
	uids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var problems []error
	for _, uid := range uids {
		_, err := c.restoreBranches(ctx, uid)
		problems = append(problems, err)
	}
	return errors.Join(problems...)
}

// restoreBranches also says whether branches went.
func (c *Control) restoreBranches(ctx context.Context, uid string) (gone bool, err error) {
	if _, err := os.Stat(c.repoDir(uid)); errors.Is(err, os.ErrNotExist) {
		return false, nil // nothing was ever written
	}
	repo, err := c.repo(ctx, uid)
	if err != nil {
		return false, err
	}
	have, err := repo.Branches(ctx)
	if err != nil {
		return false, err
	}
	rows, err := c.db.Query(ctx, `SELECT name, commit FROM branches WHERE workspace_uid = $1`, uid)
	if err != nil {
		return false, err
	}
	type branch struct{ Name, Commit string }
	want, err := pgx.CollectRows(rows, pgx.RowToStructByPos[branch])
	if err != nil {
		return false, err
	}
	wrong := map[string]bool{}
	for name := range have {
		wrong[name] = true
	}
	left := len(have)
	for _, b := range want {
		wrong[b.Name] = have[b.Name] != b.Commit
		if _, ok := have[b.Name]; ok {
			left--
		}
	}
	for name, wrong := range wrong {
		if !wrong {
			continue
		}
		leave, err := c.turns.enter(ctx, uid, name)
		if err != nil {
			return false, err
		}
		err = c.followBranch(ctx, repo, uid, name)
		leave()
		if err != nil {
			return false, err
		}
	}
	return left > 0, nil
}
