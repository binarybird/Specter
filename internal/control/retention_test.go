package control

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

const day = 24 * time.Hour

var notes = spec.Key{Project: "default", Kind: "Workspace", Name: "notes"}

func retain(t *testing.T, c *Control, now time.Time) {
	t.Helper()
	if err := c.Retain(ctx, now); err != nil {
		t.Fatal(err)
	}
}

func cancelRun(t *testing.T, c *Control, name string) {
	t.Helper()
	if err := c.CancelRun(ctx, by("cancel "+name), runKey(name)); err != nil {
		t.Fatal(err)
	}
}

func endedAt(t *testing.T, pool *pgxpool.Pool) (at time.Time) {
	t.Helper()
	if err := pool.QueryRow(ctx, `SELECT max(ended_at) FROM runs`).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// fill has a run write one of each: a file, an artifact, a record and a finished item.
func fill(t *testing.T, c *Control, run string) Artifact {
	t.Helper()
	a := workerOf(t, c, run, "a")
	mustSave(t, c, a, "/x.md", run, "")
	kept := mustKeep(t, c, a, "x", "by "+run)
	mustAdd(t, c, a, finding(run, ""))
	mustClaim(t, c, a, "x")
	if err := finishWork(c, a, "x", ""); err != nil {
		t.Fatal(err)
	}
	return kept
}

// holds counts what the workspace has: branches, commits, records, items and artifacts.
func holds(t *testing.T, pool *pgxpool.Pool) (n [5]int) {
	t.Helper()
	for i, table := range []string{"branches", "commits", "records", "work_items", "artifacts"} {
		n[i] = number(t, pool, `SELECT count(*) FROM `+table)
	}
	return n
}

func gitBranches(t *testing.T, c *Control) []string {
	t.Helper()
	repo, err := gitrepo.Open(ctx, c.repoDir(workspaceUID(t, c)))
	if err != nil {
		t.Fatal(err)
	}
	all, err := repo.Branches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for name := range all {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func TestRunDataExpires(t *testing.T) {
	c, pool := sharing(t, writers...)
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	fill(t, c, "r1")
	fill(t, c, "r2")
	cancelRun(t, c, "r1")
	due := endedAt(t, pool).Add(30 * day)
	retain(t, c, due.Add(-time.Second))
	if got := holds(t, pool); got != [5]int{3, 2, 2, 2, 2} {
		t.Errorf("a second before: %v", got)
	}
	retain(t, c, due.Add(time.Second))
	if got := holds(t, pool); got != [5]int{2, 1, 1, 1, 2} {
		t.Errorf("a second after: %v", got)
	}
	if got := gitBranches(t, c); !slices.Equal(got, []string{"run/r2"}) {
		t.Errorf("branches in Git: %v", got)
	}
	if f := load(t, c, workerOf(t, c, "r2", "a"), "/x.md"); f.Text != "r2" {
		t.Errorf("r2 reads %q", f.Text)
	}
	all := entries(t, pool)
	e := all[len(all)-1]
	b, _ := json.Marshal(e.Details)
	if e.Action != "workspace.expired" || e.Actor.Kind != "system" || e.Target.Name != "notes" || string(b) != `{"artifacts":0,"commits":1,"records":1,"runs":1,"workItems":1}` {
		t.Errorf("entry %+v %s", e, b)
	}
}

func TestSharedDataStays(t *testing.T) {
	c, pool := sharing(t, append(writers, "workspaceRef: notes\n", "workspaceRef: notes\n      isolation: none\n")...)
	fill(t, c, "r1")
	cancelRun(t, c, "r1")
	retain(t, c, endedAt(t, pool).Add(31*day))
	if got := holds(t, pool); got != [5]int{1, 1, 1, 1, 1} {
		t.Errorf("left: %v", got)
	}
}

func TestArtifactsExpire(t *testing.T) {
	c, pool := sharing(t, append(writers, "workspaceRef: notes\n", "workspaceRef: notes\n      isolation: none\n")...)
	a := workerOf(t, c, "r1", "a")
	for _, name := range []string{"record", "markdown", "plain", "prose", "nothing", "longer"} { // a1 to a6
		mustKeep(t, c, a, name, name)
	}
	mustAdd(t, c, a, finding("x", `, "evidence": "a1"`))
	mustAdd(t, c, a, finding("artifact:a5", ""))
	mustSave(t, c, a, "/docs/report.MD", strings.Repeat("long ", 400)+"[proof](artifact:a2), and a4 and artifact:a66", "")
	mustSave(t, c, a, "/plain.txt", "artifact:a3", "")
	cancelRun(t, c, "r1")
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	mustKeep(t, c, workerOf(t, c, "r2", "a"), "active", "active")
	at := time.Now()
	retain(t, c, at.Add(89*day))
	if n := number(t, pool, `SELECT count(*) FROM artifacts`); n != 7 {
		t.Errorf("%d are left a day before", n)
	}
	retain(t, c, at.Add(91*day))
	rows, err := pool.Query(ctx, `SELECT name FROM artifacts ORDER BY number`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var left []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		left = append(left, name)
	}
	if !slices.Equal(left, []string{"record", "markdown", "active"}) {
		t.Errorf("left: %v", left)
	}
}

func TestRetainTwice(t *testing.T) {
	c, pool := sharing(t, writers...)
	fill(t, c, "r1")
	cancelRun(t, c, "r1")
	at := time.Now().Add(100 * day)
	retain(t, c, at)
	n, before := len(entries(t, pool)), holds(t, pool)
	retain(t, c, at)
	if got := holds(t, pool); got != before || got != [5]int{1, 0, 0, 0, 0} {
		t.Errorf("%v, then %v", before, got)
	}
	if m := len(entries(t, pool)); m != n {
		t.Errorf("%d new entries", m-n)
	}
}

func TestSharedBlobStays(t *testing.T) {
	c, pool := sharing(t)
	mustKeep(t, c, workerOf(t, c, "r1", "a"), "x", "same")
	cancelRun(t, c, "r1")
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	b := workerOf(t, c, "r2", "a")
	second := mustKeep(t, c, b, "y", "same")
	retain(t, c, time.Now().Add(100*day))
	if n := number(t, pool, `SELECT count(*) FROM artifacts`); n != 1 {
		t.Fatalf("%d artifacts", n)
	}
	_, r, err := c.GetArtifact(ctx, b.AgentRef, b.conv, "notes", second.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if text, _ := io.ReadAll(r); string(text) != "same" {
		t.Errorf("got %q", text)
	}
	cancelRun(t, c, "r2")
	retain(t, c, time.Now().Add(100*day))
	if n := blobs(t, c); n != 0 {
		t.Errorf("%d blobs nobody uses", n)
	}
}

func TestDeleteWorkspace(t *testing.T) {
	c, pool := sharing(t, writers...)
	fill(t, c, "r1")
	folder := c.repoDir(workspaceUID(t, c))
	wantCode(t, c.Delete(ctx, by("1"), notes, true), "StillReferenced")
	// Without the team, the unfinished run still uses it.
	if err := c.Delete(ctx, by("2"), spec.Key{Project: "default", Kind: "TeamRun", Name: "r1"}, false); Code(err) != "InvalidRequest" {
		t.Fatal(err)
	}
	apply(t, c, "team", decode(t, strings.Split(sharedYAML(t), "---\napiVersion: specter/v1alpha1\nkind: Workspace")[0]+
		"---\napiVersion: specter/v1alpha1\nkind: Team\nmetadata: {name: shared}\nspec: {entrypoint: lead, members: [{name: lead, roleRef: worker}]}\n"))
	if e := wantCode(t, c.Delete(ctx, by("3"), notes, true), "StillReferenced"); !strings.Contains(e.Message, "r1") {
		t.Errorf("got %s", e.Message)
	}
	cancelRun(t, c, "r1")
	if e := wantCode(t, c.Delete(ctx, by("4"), notes, false), "HasData"); !strings.Contains(e.Message, "1 record") || !strings.Contains(e.Message, "1 artifact") {
		t.Errorf("got %s", e.Message)
	}
	if _, err := os.Stat(folder); err != nil {
		t.Fatal(err)
	}
	n := len(entries(t, pool))
	if err := c.Delete(ctx, by("5"), notes, true); err != nil {
		t.Fatal(err)
	}
	if got := holds(t, pool); got != [5]int{} {
		t.Errorf("left: %v", got)
	}
	if _, err := os.Stat(folder); !os.IsNotExist(err) {
		t.Errorf("the folder: %v", err)
	}
	if m := len(entries(t, pool)); m != n+1 {
		t.Errorf("%d entries, and %d before", m, n)
	}
	retain(t, c, time.Now().Add(8*day))
	if n := blobs(t, c); n != 0 {
		t.Errorf("%d blobs are left", n)
	}
}

func TestDeleteEmptyWorkspace(t *testing.T) {
	c, _ := setup(t)
	apply(t, c, "1", decode(t, "apiVersion: specter/v1alpha1\nkind: Workspace\nmetadata: {name: notes}\nspec: {}\n"))
	if err := c.Delete(ctx, by("2"), notes, false); err != nil {
		t.Error(err)
	}
}

func TestDeleteRun(t *testing.T) {
	c, pool := sharing(t, writers...)
	fill(t, c, "r1")
	cancelRun(t, c, "r1")
	if err := c.Delete(ctx, by("del"), runKey("r1"), false); err != nil {
		t.Fatal(err)
	}
	if got := holds(t, pool); got != [5]int{1, 0, 0, 0, 0} {
		t.Errorf("left: %v", got)
	}
	if got := gitBranches(t, c); len(got) != 0 {
		t.Errorf("branches in Git: %v", got)
	}
}

func TestLeftovers(t *testing.T) {
	c, pool := sharing(t, writers...)
	fill(t, c, "r1")
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	parent := filepath.Join(c.data, "repositories")
	orphan, half := filepath.Join(parent, "00000000-0000-4000-8000-000000000000.git"), filepath.Join(parent, "new-123")
	other := filepath.Join(parent, "mine")
	for _, dir := range []string{orphan, half, other} {
		if err := os.MkdirAll(filepath.Join(dir, "x"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := New(pool, c.data).Open(ctx); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{orphan, half} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s is still there", dir)
		}
	}
	for _, dir := range []string{other, c.repoDir(workspaceUID(t, c))} {
		if _, err := os.Stat(dir); err != nil {
			t.Error(err)
		}
	}
}

// What a kill leaves inside a repository does not take room or block a branch.
func TestLeftoversInRepository(t *testing.T) {
	c, pool := sharing(t, writers...)
	a := workerOf(t, c, "r1", "a")
	rev := mustSave(t, c, a, "x", "one", "")
	dir := c.repoDir(workspaceUID(t, c))
	left := filepath.Join(dir, "tmp-123")
	lock := filepath.Join(dir, "refs", "heads", "run", "r1.lock")
	if err := errors.Join(os.Mkdir(left, 0o700), os.WriteFile(filepath.Join(left, "0"), []byte("x"), 0o600), os.WriteFile(lock, nil, 0o600)); err != nil {
		t.Fatal(err)
	}
	mustSave(t, c, a, "x", "two", rev) // Git's own branch cannot follow
	c = New(pool, c.data)
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{left, lock} {
		if _, err := os.Stat(name); !os.IsNotExist(err) {
			t.Errorf("%s is still there", name)
		}
	}
	repo, err := c.repo(ctx, workspaceUID(t, c))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := repo.Branches(ctx); err != nil || got["run/r1"] != load(t, c, a, "x").Commit {
		t.Errorf("branches %v, %v", got, err)
	}
}

// Shared files are packed too, although no branch ever goes.
func TestSharedRepositoryIsPacked(t *testing.T) {
	c, _ := sharing(t, append(writers, "workspaceRef: notes\n", "workspaceRef: notes\n      isolation: none\n")...)
	a := workerOf(t, c, "r1", "a")
	for i := range 3 {
		var many []FileChange
		for j := range 200 {
			many = append(many, FileChange{Path: fmt.Sprintf("d%d/f%d", i, j), Text: fmt.Sprint(i, j)})
		}
		if err := c.CommitFiles(ctx, a.AgentRef, a.conv, "notes", many, "many", func(string, []gitrepo.File) model.Message {
			return model.Message{Role: "tool", Text: "saved"}
		}); err != nil {
			t.Fatal(err)
		}
	}
	loose := func() int {
		all, err := filepath.Glob(filepath.Join(c.repoDir(workspaceUID(t, c)), "objects", "??", "*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(all)
	}
	if n := loose(); n < 600 {
		t.Fatalf("only %d loose objects", n)
	}
	retain(t, c, time.Now())
	if n := loose(); n != 0 {
		t.Errorf("%d loose objects are left", n)
	}
	if got := load(t, c, a, "d2/f7").Text; got != "2 7" {
		t.Errorf("got %q", got)
	}
}

func TestWrongDatabase(t *testing.T) {
	c, _ := sharing(t, writers...)
	fill(t, c, "r1")
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if err := New(dbtest.New(t), c.data).Open(ctx); err == nil || !strings.Contains(err.Error(), "another database") {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(c.repoDir(workspaceUID(t, c))); err != nil {
		t.Error(err)
	}
}
