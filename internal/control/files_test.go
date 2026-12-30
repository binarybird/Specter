package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// allHands gives each agent of the shared team a task of its own.
const allHands = `  plan:
    - {name: l, assignee: lead, input: L}
    - {name: a, assignee: reader, input: A}
    - {name: b, assignee: reader, input: B}
    - {name: c, assignee: reader, input: C}
    - {name: k, assignee: checker, input: K}
    - {name: o, assignee: outsider, input: O}
`

func sharedYAML(t *testing.T, replace ...string) string {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/shared-work.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer(append(replace, "  entrypoint: lead\n", allHands)...).Replace(string(b))
}

func sharedRun(name string) string {
	return "apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: " + name + "}\nspec: {teamRef: shared, task: {input: {text: Share}}}\n"
}

// sharing applies the shared team, with text replaced, and the run r1.
func sharing(t *testing.T, replace ...string) (*Control, *pgxpool.Pool) {
	t.Helper()
	c, pool := setup(t)
	apply(t, c, "defs", decode(t, sharedYAML(t, replace...)))
	apply(t, c, "run-r1", decode(t, sharedRun("r1")))
	return c, pool
}

// writers lets readers change files.
var writers = []string{"[reader], files: read", "[reader], files: write"}

// worker is an agent and the conversation of its task.
type worker struct {
	AgentRef
	conv, address string
}

func workerOf(t *testing.T, c *Control, run, task string) worker {
	t.Helper()
	for _, k := range status(t, c, run).Tasks {
		if k.Name != task {
			continue
		}
		for _, a := range status(t, c, run).Agents {
			if a.Address != k.Agent {
				continue
			}
			ref := AgentRef{a.UID, a.Epoch}
			if a.Epoch == 0 {
				b, err := c.StartAgent(ctx, a.UID)
				if err != nil {
					t.Fatal(err)
				}
				ref.Epoch = b.Epoch
			}
			for _, v := range work(t, c, ref).Conversations {
				if v.Kind == "task" && v.Task.Name == task {
					return worker{ref, v.UID, a.Address}
				}
			}
		}
	}
	t.Fatalf("nobody works on %s", task)
	return worker{}
}

// save commits one file and returns its new revision.
func save(c *Control, w worker, path, text, revision string) (string, error) {
	var got string
	err := c.CommitFiles(ctx, w.AgentRef, w.conv, "notes", []FileChange{{Path: path, Text: text, Revision: revision}}, "save "+path,
		func(_ string, files []gitrepo.File) model.Message {
			got = files[0].Revision
			return model.Message{Role: "tool", Text: "saved"}
		})
	return got, err
}

func mustSave(t *testing.T, c *Control, w worker, path, text, revision string) string {
	t.Helper()
	r, err := save(c, w, path, text, revision)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func load(t *testing.T, c *Control, w worker, path string) FileText {
	t.Helper()
	f, err := c.ReadFile(ctx, w.AgentRef, w.conv, "notes", path, "", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func number(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) (n int) {
	t.Helper()
	if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func workspaceUID(t *testing.T, c *Control) string {
	t.Helper()
	s, err := c.Get(ctx, spec.Key{Project: "default", Kind: "Workspace", Name: "notes"})
	if err != nil {
		t.Fatal(err)
	}
	return s.UID
}

func TestWriteAndRead(t *testing.T) {
	c, _ := sharing(t, writers...)
	a, b := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b")
	rev := mustSave(t, c, a, "/docs/x.md", "one\ntwo\nthree\n", "")
	f := load(t, c, b, "docs/x.md")
	if f.Text != "one\ntwo\nthree\n" || f.Author != a.address || f.Revision != rev || f.Path != "docs/x.md" || f.Lines != 3 || f.More || f.Line != 1 || f.Commit == "" {
		t.Errorf("got %+v", f)
	}
	f, err := c.ReadFile(ctx, b.AgentRef, b.conv, "", "docs/x.md", "", 2, 1)
	if err != nil || f.Text != "two\n" || !f.More || f.Line != 2 {
		t.Errorf("one line: %+v, %v", f, err)
	}
	if v := work(t, c, a.AgentRef); len(v.Conversations) == 0 {
		t.Error("the task ended")
	}
	turns, err := c.Turns(ctx, a.conv)
	if err != nil || len(turns) != 1 || turns[0].Text != "saved" {
		t.Errorf("the result was not stored: %+v, %v", turns, err)
	}
	_, err = c.ReadFile(ctx, b.AgentRef, b.conv, "notes", "docs", "", 0, 0)
	wantCode(t, err, "NotFound")
	_, err = c.ReadFile(ctx, b.AgentRef, b.conv, "notes", "../x", "", 0, 0)
	wantCode(t, err, "InvalidPath")
	_, err = c.ReadFile(ctx, b.AgentRef, b.conv, "other", "x", "", 0, 0)
	wantCode(t, err, "NotFound")
	_, err = save(c, a, "docs", "x", "")
	wantCode(t, err, "InvalidPath")
	_, err = save(c, a, "DOCS/y", "x", "")
	wantCode(t, err, "InvalidPath")
	if got := mustSave(t, c, a, "docs/x.md", f1(t, c, b), rev); got != rev {
		t.Error("the same text got a new revision")
	}
}

func f1(t *testing.T, c *Control, w worker) string { return load(t, c, w, "docs/x.md").Text }

func TestStaleRevision(t *testing.T) {
	c, _ := sharing(t, writers...)
	a, b := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b")
	first := mustSave(t, c, a, "x.md", "first", "")
	second := mustSave(t, c, a, "x.md", "second", first)
	_, err := save(c, b, "x.md", "mine", first)
	e := wantCode(t, err, "MergeConflict")
	for _, want := range []string{"second", second, a.address, "x.md"} {
		if !strings.Contains(e.Message, want) {
			t.Errorf("the conflict does not say %q: %s", want, e.Message)
		}
	}
	if f := load(t, c, b, "x.md"); f.Text != "second" {
		t.Errorf("got %+v", f)
	}
	mustSave(t, c, b, "x.md", "second and mine", second)

	err = c.CommitFiles(ctx, a.AgentRef, a.conv, "notes", []FileChange{{Path: "x.md", Delete: true, Revision: second}}, "delete", nil)
	wantCode(t, err, "MergeConflict")
	if err := c.CommitFiles(ctx, a.AgentRef, a.conv, "notes", []FileChange{{Path: "x.md", Delete: true, Revision: load(t, c, a, "x.md").Revision}}, "delete", nil); err != nil {
		t.Fatal(err)
	}
	_, err = save(c, b, "x.md", "again", second) // it is gone
	wantCode(t, err, "MergeConflict")
	err = c.CommitFiles(ctx, a.AgentRef, a.conv, "notes", []FileChange{{Path: "x.md", Delete: true}}, "delete", nil)
	wantCode(t, err, "NotFound")
}

func TestCreateOverExisting(t *testing.T) {
	c, _ := sharing(t, writers...)
	a, b := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b")
	mustSave(t, c, a, "x.md", "first", "")
	_, err := save(c, b, "x.md", "mine", "")
	if e := wantCode(t, err, "MergeConflict"); !strings.Contains(e.Message, "first") {
		t.Errorf("got %s", e.Message)
	}
}

func TestDifferentFilesAtOnce(t *testing.T) {
	plan := "  plan:\n"
	for i := range 20 {
		plan += fmt.Sprintf("    - {name: t%d, assignee: reader, input: X}\n", i)
	}
	c, pool := sharing(t, append([]string{"  entrypoint: lead\n", plan, "count: 3", "count: 20"}, writers...)...)
	var ws []worker
	for i := range 20 {
		ws = append(ws, workerOf(t, c, "r1", fmt.Sprintf("t%d", i)))
	}
	var wg sync.WaitGroup
	for i, w := range ws {
		wg.Go(func() {
			if _, err := save(c, w, fmt.Sprintf("f%d.md", i), "x", ""); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	files, more, err := c.ListFiles(ctx, ws[0].AgentRef, ws[0].conv, "", "", "")
	if err != nil || len(files) != 20 || more {
		t.Errorf("%d files, %v, %v", len(files), more, err)
	}
	if n := number(t, pool, `SELECT count(*) FROM commits`); n != 20 {
		t.Errorf("%d commits", n)
	}
	h, err := c.FileHistory(ctx, ws[0].AgentRef, ws[0].conv, "", "")
	if err != nil || len(h) != 20 {
		t.Errorf("%d in the history, %v", len(h), err)
	}
}

func TestCommitIsAllOrNothing(t *testing.T) {
	c, pool := sharing(t, writers...)
	a := workerOf(t, c, "r1", "a")
	rev := mustSave(t, c, a, "x", "x", "")
	mustSave(t, c, a, "x", "x2", rev)
	err := c.CommitFiles(ctx, a.AgentRef, a.conv, "notes", []FileChange{{Path: "new1", Text: "1"}, {Path: "x", Text: "x3", Revision: rev}, {Path: "new2", Text: "2"}}, "m", nil)
	wantCode(t, err, "MergeConflict")
	files, _, err := c.ListFiles(ctx, a.AgentRef, a.conv, "notes", "", "")
	if err != nil || len(files) != 1 || load(t, c, a, "x").Text != "x2" || number(t, pool, `SELECT count(*) FROM commits`) != 2 {
		t.Errorf("%+v, %v", files, err)
	}
}

func TestRunsAreApart(t *testing.T) {
	c, pool := sharing(t, writers...)
	a := workerOf(t, c, "r1", "a")
	mustSave(t, c, a, "one.md", "of r1", "")
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	b := workerOf(t, c, "r2", "a")
	files, _, err := c.ListFiles(ctx, b.AgentRef, b.conv, "notes", "", "")
	if err != nil || len(files) != 0 {
		t.Errorf("r2 starts with %+v, %v", files, err)
	}
	mustSave(t, c, b, "one.md", "of r2", "")
	if load(t, c, a, "one.md").Text != "of r1" {
		t.Error("r2 changed a file of r1")
	}
	_, err = c.ReadFile(ctx, b.AgentRef, b.conv, "notes", "one.md", load(t, c, a, "one.md").Commit, 0, 0)
	wantCode(t, err, "NotFound")
	for _, commit := range []string{"HEAD", "main", "run/r1", "--help", strings.Repeat("0", 40)} {
		_, err = c.ReadFile(ctx, b.AgentRef, b.conv, "notes", "one.md", commit, 0, 0)
		wantCode(t, err, "NotFound")
	}

	// A run starts from what main is when it is created.
	repo, err := c.repo(ctx, workspaceUID(t, c))
	if err != nil {
		t.Fatal(err)
	}
	onMain, err := repo.Commit(ctx, "", []gitrepo.Change{{Path: "base.md", Content: strings.NewReader("base")}}, gitrepo.Author{Name: "admin"}, "m")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO commits (workspace_uid, hash, author, created_at) SELECT uid, $1, 'admin', now() FROM workspaces`, onMain); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE branches SET commit = $1 WHERE name = 'main'`, onMain); err != nil {
		t.Fatal(err)
	}
	apply(t, c, "run-r3", decode(t, sharedRun("r3")))
	d := workerOf(t, c, "r3", "a")
	if f := load(t, c, d, "base.md"); f.Text != "base" || f.Author != "admin" {
		t.Errorf("got %+v", f)
	}
	mustSave(t, c, d, "more.md", "x", "")
	_, err = c.ReadFile(ctx, a.AgentRef, a.conv, "notes", "base.md", "", 0, 0)
	wantCode(t, err, "NotFound") // r1 was there before
	if f, err := c.ReadFile(ctx, a.AgentRef, a.conv, "notes", "base.md", onMain[:12], 0, 0); err != nil || f.Text != "base" {
		t.Errorf("from main: %+v, %v", f, err)
	}
}

func TestSharedMain(t *testing.T) {
	c, _ := sharing(t, append([]string{"workspaceRef: notes\n", "workspaceRef: notes\n      isolation: none\n"}, writers...)...)
	mustSave(t, c, workerOf(t, c, "r1", "a"), "x.md", "from r1", "")
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	if f := load(t, c, workerOf(t, c, "r2", "a"), "x.md"); f.Text != "from r1" || f.Author != "r1/reader-0" {
		t.Errorf("got %+v", f)
	}
}

func TestPathsHold(t *testing.T) {
	c, _ := sharing(t, "[reader], files: read", "[checker], files: write}\n        - {members: [reader], files: write, paths: [/docs]")
	a, k := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "k")
	mustSave(t, c, k, "secret/x.md", "needle one\n", "")
	from := load(t, c, k, "secret/x.md").Commit
	if err := c.CommitFiles(ctx, k.AgentRef, k.conv, "notes", []FileChange{{Path: "docs/a.md", Text: "needle two\n"}, {Path: "docs2/b.md", Text: "needle three\n"}}, "both", nil); err != nil {
		t.Fatal(err)
	}
	files, _, err := c.ListFiles(ctx, a.AgentRef, a.conv, "notes", "", "")
	if err != nil || len(files) != 1 || files[0].Path != "docs/a.md" {
		t.Errorf("list: %+v, %v", files, err)
	}
	found, _, err := c.SearchFiles(ctx, a.AgentRef, a.conv, "notes", "needle", false, "")
	if err != nil || len(found) != 1 || found[0].Path != "docs/a.md" {
		t.Errorf("search: %+v, %v", found, err)
	}
	h, err := c.FileHistory(ctx, a.AgentRef, a.conv, "notes", "")
	if err != nil || len(h) != 1 || h[0].Message != "both" || h[0].Author != k.address {
		t.Errorf("history: %+v, %v", h, err)
	}
	d, _, err := c.FileDiff(ctx, a.AgentRef, a.conv, "notes", from, "", "")
	if err != nil || !strings.Contains(d, "needle two") || strings.Contains(d, "three") || strings.Contains(d, "docs2") {
		t.Errorf("diff: %v\n%s", err, d)
	}
	for _, path := range []string{"secret/x.md", "docs2/b.md", "nowhere"} {
		_, err := c.ReadFile(ctx, a.AgentRef, a.conv, "notes", path, "", 0, 0)
		wantCode(t, err, "Denied")
		_, err = save(c, a, path, "x", "")
		wantCode(t, err, "Denied")
		_, _, err = c.ListFiles(ctx, a.AgentRef, a.conv, "notes", path, "")
		wantCode(t, err, "Denied")
		_, _, err = c.SearchFiles(ctx, a.AgentRef, a.conv, "notes", "needle", false, path)
		wantCode(t, err, "Denied")
	}
	if files, _, err := c.ListFiles(ctx, a.AgentRef, a.conv, "notes", "/docs/a.md", ""); err != nil || len(files) != 1 {
		t.Errorf("one file: %+v, %v", files, err)
	}
	mustSave(t, c, a, "docs/new.md", "x", "")
}

func TestWriteRefused(t *testing.T) {
	c, pool := sharing(t)
	a, o := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "o")
	_, err := save(c, a, "x", "x", "")
	wantCode(t, err, "Denied")
	_, err = save(c, o, "x", "x", "")
	wantCode(t, err, "Denied")
	_, _, err = c.ListFiles(ctx, o.AgentRef, o.conv, "", "", "")
	wantCode(t, err, "Denied")
	if number(t, pool, `SELECT count(*) FROM commits`) != 0 {
		t.Error("something was stored")
	}
}

func TestLimits(t *testing.T) {
	c, _ := sharing(t, append([]string{"spec:\n  collections:", "spec:\n  files: {maxSize: 8Ki, maxFileSize: 4Ki}\n  collections:"}, writers...)...)
	a := workerOf(t, c, "r1", "a")
	_, err := save(c, a, "big", strings.Repeat("x", 4097), "")
	wantCode(t, err, "FileTooLarge")
	for i := range 20 {
		if _, err = save(c, a, fmt.Sprint(i), strings.Repeat(fmt.Sprint(i), 1000), ""); err != nil {
			break
		}
	}
	wantCode(t, err, "WorkspaceFull")
	load(t, c, a, "0")
	many := make([]FileChange, maxChanges+1)
	for i := range many {
		many[i].Path = fmt.Sprint("m", i)
	}
	wantCode(t, c.CommitFiles(ctx, a.AgentRef, a.conv, "notes", many, "m", nil), "InvalidRequest")
}

func TestBinaryFile(t *testing.T) {
	c, _ := sharing(t, writers...)
	a := workerOf(t, c, "r1", "a")
	mustSave(t, c, a, "bin", "a\x00b", "")
	mustSave(t, c, a, "latin", strings.Repeat("a", 9000)+"\xe9", "")
	for path, size := range map[string]string{"bin": "3 bytes", "latin": "9001 bytes"} {
		_, err := c.ReadFile(ctx, a.AgentRef, a.conv, "notes", path, "", 0, 0)
		if e := wantCode(t, err, "NotText"); !strings.Contains(e.Message, size) {
			t.Errorf("got %s", e.Message)
		}
	}
	rev := mustSave(t, c, a, "long", strings.Repeat("é", 200<<10)+"\nend\n", "")
	f := load(t, c, a, "long")
	if len(f.Text) > maxResult || !f.More || f.Revision != rev || strings.Contains(f.Text, "\uFFFD") {
		t.Errorf("%d bytes, more %v", len(f.Text), f.More)
	}
	f, err := c.ReadFile(ctx, a.AgentRef, a.conv, "notes", "long", "", 2, 0)
	if err != nil || f.Text != "end\n" || f.More {
		t.Errorf("%+v, %v", f, err)
	}
}

// What a crash between the transaction and Git leaves is that Git's branch is behind.
func TestBranchRestored(t *testing.T) {
	c, pool := sharing(t, writers...)
	a := workerOf(t, c, "r1", "a")
	rev := mustSave(t, c, a, "x", "one", "")
	before := load(t, c, a, "x").Commit
	mustSave(t, c, a, "x", "two", rev)
	repo, err := c.repo(ctx, workspaceUID(t, c))
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(repo.SetBranch(ctx, "run/r1", before), repo.SetBranch(ctx, "run/gone", before)); err != nil {
		t.Fatal(err)
	}
	if load(t, c, a, "x").Text != "two" {
		t.Error("the change is not visible")
	}
	if err := New(pool, c.data).RestoreBranches(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Branches(ctx)
	if want := load(t, c, a, "x").Commit; err != nil || len(got) != 1 || got["run/r1"] != want {
		t.Errorf("%v, want %s, %v", got, want, err)
	}
}

func TestCrashBeforeCommit(t *testing.T) {
	c, pool := sharing(t, writers...)
	a := workerOf(t, c, "r1", "a")
	cut, stop := context.WithCancel(ctx)
	err := c.CommitFiles(cut, a.AgentRef, a.conv, "notes", []FileChange{{Path: "x", Text: "x"}}, "m", func(string, []gitrepo.File) model.Message {
		stop() // the Git objects are written, and the transaction is open
		return model.Message{Role: "tool"}
	})
	if err == nil {
		t.Fatal("the change was made")
	}
	files, _, err := c.ListFiles(ctx, a.AgentRef, a.conv, "notes", "", "")
	if err != nil || files != nil || number(t, pool, `SELECT count(*) FROM turns`) != 0 {
		t.Errorf("%+v, %v", files, err)
	}
	mustSave(t, c, a, "x", "x", "")
	if number(t, pool, `SELECT count(*) FROM commits`) != 1 || number(t, pool, `SELECT count(*) FROM turns`) != 1 {
		t.Error("not exactly once")
	}
	if left, _ := filepath.Glob(filepath.Join(c.data, "repositories", "*", "tmp-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestEndedConversation(t *testing.T) {
	c, _ := sharing(t, writers...)
	a := workerOf(t, c, "r1", "a")
	if err := c.FinishTask(ctx, a.AgentRef, a.conv, Result{Text: "ok"}); err != nil {
		t.Fatal(err)
	}
	_, err := save(c, a, "x", "x", "")
	wantCode(t, err, "ConversationEnded")
	_, err = c.ReadFile(ctx, a.AgentRef, a.conv, "notes", "x", "", 0, 0)
	wantCode(t, err, "ConversationEnded")
	b := workerOf(t, c, "r1", "b")
	stale := b
	stale.Epoch--
	_, err = save(c, stale, "x", "x", "")
	wantCode(t, err, "StaleEpoch")
}

func TestWorkspaceName(t *testing.T) {
	second := "---\napiVersion: specter/v1alpha1\nkind: Workspace\nmetadata: {name: more}\nspec: {}\n---\napiVersion: specter/v1alpha1\nkind: Team\n"
	c, _ := sharing(t, append([]string{"---\napiVersion: specter/v1alpha1\nkind: Team\n", second,
		"  workspaces:\n", "  workspaces:\n    - {workspaceRef: more, access: [{members: [reader], files: read}]}\n"}, writers...)...)
	a := workerOf(t, c, "r1", "a")
	_, _, err := c.ListFiles(ctx, a.AgentRef, a.conv, "", "", "")
	if e := wantCode(t, err, "InvalidRequest"); !strings.Contains(e.Message, "more, notes") {
		t.Errorf("got %s", e.Message)
	}
	l := workerOf(t, c, "r1", "l") // which has only one
	if _, _, err := c.ListFiles(ctx, l.AgentRef, l.conv, "", "", ""); err != nil {
		t.Error(err)
	}
}
