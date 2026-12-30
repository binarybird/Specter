package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/server"
)

var ctx = context.Background()

type agent struct {
	control.AgentRef
	conv string
	c    *control.Control
	t    *testing.T
}

// startShared applies the shared team, whose readers may write files, and
// starts r1, in which reader-0, reader-1 and the checker have a task each.
func startShared(t *testing.T) *control.Control {
	t.Helper()
	c := control.New(dbtest.New(t), t.TempDir())
	s := httptest.NewServer(server.New(c, "tok", func() {}, slog.New(slog.DiscardHandler), nil))
	t.Cleanup(s.Close)
	t.Setenv("SPECTER_SERVER", s.URL)
	t.Setenv("SPECTER_TOKEN", "tok")
	b, err := os.ReadFile("../spec/testdata/shared-work.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.NewReplacer("  entrypoint: lead\n", "  plan:\n    - {name: a, assignee: reader, input: A}\n    - {name: b, assignee: reader, input: B}\n    - {name: k, assignee: checker, input: K}\n",
		"[reader], files: read", "[reader], files: write").Replace(string(b))
	path := filepath.Join(t.TempDir(), "team.yaml")
	os.WriteFile(path, []byte(text), 0o600)
	want(t, specter("apply", "-f", path), 0)
	startRun(t, "r1")
	return c
}

func startRun(t *testing.T, name string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "run.yaml")
	os.WriteFile(path, []byte("apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: "+name+"}\nspec: {teamRef: shared, task: {input: {text: Share}}}\n"), 0o600)
	want(t, specter("apply", "-f", path), 0)
}

func agentAt(t *testing.T, c *control.Control, address string) agent {
	t.Helper()
	wanted, err := c.Wanted(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range wanted {
		if w.Address == address {
			a, err := c.StartAgent(ctx, w.AgentUID)
			if err != nil {
				t.Fatal(err)
			}
			ref := control.AgentRef{UID: a.AgentUID, Epoch: a.Epoch}
			work, err := c.Work(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			return agent{ref, work.Conversations[0].UID, c, t}
		}
	}
	t.Fatalf("%s is not running", address)
	return agent{}
}

func (a agent) do(err error) {
	a.t.Helper()
	if err != nil {
		a.t.Fatal(err)
	}
}

func (a agent) save(path, text string) {
	a.t.Helper()
	a.do(a.c.CommitFiles(ctx, a.AgentRef, a.conv, "", []control.FileChange{{Path: path, Text: text}}, "Add "+path, nil))
}

func (a agent) add(claim string) {
	a.t.Helper()
	b, _ := json.Marshal(map[string]string{"claim": claim, "source": "s"})
	a.do(a.c.AppendRecord(ctx, a.AgentRef, a.conv, "", "findings", b, nil))
}

// script has the agents of r1 use every part of the workspace.
func script(t *testing.T, c *control.Control) (a, k agent) {
	t.Helper()
	a, k = agentAt(t, c, "r1/reader-0"), agentAt(t, c, "r1/checker-0")
	a.save("docs/x.md", "one\n")
	a.add("first")
	a.add("second\x1b[31m")
	a.do(c.PutArtifact(ctx, a.AgentRef, a.conv, "", "Quote", "", strings.NewReader("To be"), nil))
	a.do(c.ClaimWork(ctx, a.AgentRef, a.conv, "", []string{"x", "y"}, nil))
	a.do(c.FinishWork(ctx, a.AgentRef, a.conv, "", []control.Finished{{Name: "x", Result: "see r1"}}))
	k.do(c.UpdateRecord(ctx, k.AgentRef, k.conv, "", "r1", 1, map[string]any{"confirmed": true}, nil))
	return a, k
}

var changing = regexp.MustCompile(`\b[0-9a-f]{12}\b|\b[0-9a-f]{7}\b|\b\d+s ago\b`)

func wantExactly(t *testing.T, r result, text string) {
	t.Helper()
	if got := changing.ReplaceAllString(r.out, "?"); r.code != 0 || got != text {
		t.Errorf("returned %d:\n%s%s\nwant:\n%s", r.code, got, r.err, text)
	}
}

func TestWorkspaceCommands(t *testing.T) {
	c := startShared(t)
	script(t, c)
	run := []string{"--run", "r1"}
	do := func(args ...string) result { return specter(append(append([]string{"workspace"}, args...), run...)...) }
	wantExactly(t, do("ls", "notes"), "         4  ?  docs/x.md\n")
	wantExactly(t, do("ls", "notes", "/docs"), "         4  ?  docs/x.md\n")
	wantExactly(t, do("cat", "notes", "/docs/x.md"), "one\n")
	wantExactly(t, do("log", "notes"), "?  ?  r1/reader-0  Add docs/x.md\n")
	wantExactly(t, do("log", "notes", "/docs/x.md"), "?  ?  r1/reader-0  Add docs/x.md\n")
	wantExactly(t, do("diff", "notes"), "diff --git a/docs/x.md b/docs/x.md\nnew file mode 100644\nindex ?..?\n--- /dev/null\n+++ b/docs/x.md\n@@ -0,0 +1 @@\n+one\n")
	wantExactly(t, do("records", "notes", "findings"), `r1  revision 2  by r1/reader-0, changed by r1/checker-0
  {"claim":"first","confirmed":true,"source":"s"}
r2  revision 1  by r1/reader-0
  {"claim":"second\u001b[31m","source":"s"}
`)
	wantExactly(t, do("artifacts", "notes"), "ID  NAME   TYPE        SIZE  AUTHOR\na1  Quote  text/plain  5     r1/reader-0\n")
	wantExactly(t, specter("workspace", "artifact", "notes", "a1"), "To be")
	wantExactly(t, do("work", "notes"), "ITEM  STATE    HOLDER       RESULT\nx     done     r1/reader-0  see r1\ny     claimed  r1/reader-0  \n")
	r := specter("workspace", "show", "notes")
	want(t, r, 0, "files", "of 5Gi", "records", "2 records", "1 artifact", "2 items")
	r = specter("run", "show", "r1")
	want(t, r, 0, "AGENT         WORKSPACE  COMMITS  RECORDS  CHANGED  ARTIFACTS  CLAIMED  DONE",
		"r1/reader-0   notes      1        2        0        1          1        1", "r1/checker-0  notes      0        0        1        0          0        0")

	out := filepath.Join(t.TempDir(), "quote.txt")
	want(t, specter("workspace", "artifact", "notes", "a1", "-o", out), 0, out)
	if b, _ := os.ReadFile(out); string(b) != "To be" {
		t.Errorf("saved %q", b)
	}
	// Without a run, it is what all runs share.
	want(t, specter("workspace", "ls", "notes"), 0, "--run")
	want(t, specter("workspace", "records", "notes", "findings"), 0, "--run")
	for _, bad := range [][]string{{"cat", "notes", "nope"}, {"ls", "nope"}, {"ls", "notes", "--run", "r9"}, {"artifact", "notes", "a9"}, {"records", "notes", "nope"}, {"diff", "notes"}, {"cat", "notes", "../x"}} {
		if r := specter(append([]string{"workspace"}, bad...)...); r.code != 1 || r.err == "" || strings.Contains(r.err, "unknown") {
			t.Errorf("%v: %+v", bad, r)
		}
	}
	want(t, specter("workspace"), 2)
	want(t, specter("workspace", "nope"), 2)
}

func TestManyRecords(t *testing.T) {
	c := startShared(t)
	a := agentAt(t, c, "r1/reader-0")
	var names []string
	for i := range 130 {
		a.add(strings.Repeat("x", i+1))
		names = append(names, strings.Repeat("y", i+1))
	}
	a.do(c.ClaimWork(ctx, a.AgentRef, a.conv, "", names[:100], nil))
	a.do(c.ClaimWork(ctx, a.AgentRef, a.conv, "", names[100:], nil))
	if n := strings.Count(specter("workspace", "records", "notes", "findings", "--run", "r1").out, "revision"); n != 130 {
		t.Errorf("%d records", n)
	}
	if n := strings.Count(specter("workspace", "work", "notes", "--run", "r1").out, "claimed"); n != 130 {
		t.Errorf("%d items", n)
	}
}

func folder(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		path := filepath.Join(dir, name)
		os.MkdirAll(filepath.Dir(path), 0o700)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestPush(t *testing.T) {
	c := startShared(t)
	binary := "\x00\x1b[31m\xff\r\n"
	dir := folder(t, map[string]string{"a.md": "one\n", "deep/b.bin": binary})
	want(t, specter("workspace", "push", "notes", dir, "--message", "Start"), 0, "2 files", "2 added")
	if r := specter("workspace", "cat", "notes", "deep/b.bin"); r.out != binary {
		t.Errorf("got %q", r.out)
	}
	want(t, specter("workspace", "log", "notes"), 0, "admin  Start")
	startRun(t, "r2")
	read := func(address string) error {
		a := agentAt(t, c, address)
		f, err := c.ReadFile(ctx, a.AgentRef, a.conv, "", "a.md", "", 0, 0)
		if err == nil && f.Text != "one\n" {
			t.Errorf("%s reads %q", address, f.Text)
		}
		return err
	}
	if err := read("r2/reader-0"); err != nil {
		t.Error(err)
	}
	if err := read("r1/reader-0"); control.Code(err) != "NotFound" {
		t.Errorf("a run that had started: %v", err)
	}
	other := folder(t, map[string]string{"a.md": "two\n"})
	want(t, specter("workspace", "push", "notes", other), 0, "1 changed")
	want(t, specter("workspace", "ls", "notes"), 0, "deep/b.bin")
	want(t, specter("workspace", "push", "notes", other, "--delete"), 0, "1 deleted")
	if r := specter("workspace", "ls", "notes"); strings.Contains(r.out, "deep") {
		t.Errorf("left: %s", r.out)
	}
	want(t, specter("workspace", "push", "notes", t.TempDir(), "--delete"), 1, "no files")
	want(t, specter("workspace", "push", "notes", filepath.Join(other, "a.md")), 1, "folder")
	want(t, specter("workspace", "push", "notes", folder(t, map[string]string{"x/a\\b": ""})), 1, "a\\\\b")
}

func TestPushSkips(t *testing.T) {
	startShared(t)
	dir := folder(t, map[string]string{"a.md": "one\n", ".git/config": "secret", "sub/.git": "secret", ".specter/token": "secret"})
	os.Symlink("/etc/passwd", filepath.Join(dir, "link"))
	os.Symlink("/etc", filepath.Join(dir, "etc"))
	t.Chdir(dir) // the address of a socket must be short
	l, err := net.Listen("unix", "socket")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	want(t, specter("workspace", "push", "notes", "."), 0, "1 file", "skipped link", "skipped etc", "skipped .git", "skipped sub/.git", "skipped .specter", "skipped socket")
	wantExactly(t, specter("workspace", "ls", "notes"), "         4  ?  a.md\n")
	want(t, specter("workspace", "push", "notes", "."), 0, "nothing changed")
}

func TestCatIsRaw(t *testing.T) {
	var out bytes.Buffer
	w := &terminal{w: &out}
	for _, part := range []string{"a\x1b[3", "1mb\xe2", "\x82", "\xac\n\x07c"} {
		if n, err := io.WriteString(w, part); n != len(part) || err != nil {
			t.Fatal(n, err)
		}
	}
	if out.String() != "a[31mb€\nc" {
		t.Errorf("got %q", out.String())
	}
}

func TestFollowActivity(t *testing.T) {
	c := startShared(t)
	p := progress{}
	step := func(want ...string) {
		t.Helper()
		cl := &cli{out: io.Discard, err: io.Discard, project: "default"}
		o, err := cl.getRun("r1")
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, line := range p.changes(o.Status) {
			if strings.Contains(line, "notes") {
				got = append(got, line)
			}
		}
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	step()
	a, _ := script(t, c)
	step("  checker-0  changed 1 record in notes", "  reader-0  made 1 commit in notes", "  reader-0  added 2 records to notes", "  reader-0  saved 1 artifact in notes",
		"  reader-0  claimed 1 item in notes", "  reader-0  finished 1 item in notes")
	step()
	a.add("third")
	a.do(c.ReleaseWork(ctx, a.AgentRef, a.conv, "", []string{"y"}))
	step("  reader-0  added 1 record to notes")
	a.do(c.ClaimWork(ctx, a.AgentRef, a.conv, "", []string{"z"}, nil))
	step("  reader-0  claimed 1 item in notes")
}

func TestDeleteData(t *testing.T) {
	c := startShared(t)
	script(t, c)
	want(t, specter("workspace", "push", "notes", folder(t, map[string]string{"a.md": "one"})), 0)
	want(t, specter("run", "cancel", "r1"), 0)
	want(t, specter("delete", "teamrun", "r1"), 0) // with its records
	want(t, specter("delete", "team", "shared"), 0)
	want(t, specter("delete", "workspace", "notes"), 1, "holds 1 commit.", "--delete-data")
	want(t, specter("delete", "workspace", "notes", "--delete-data"), 0, "deleted")
	want(t, specter("get", "workspace", "notes"), 1)
}

// Specter's own folder holds the token, whatever it is called and however it is given.
func TestPushNeverSendsTheToken(t *testing.T) {
	startShared(t)
	dir := folder(t, map[string]string{"a.md": "one\n", ".specter/token": "secret", ".specter/deep/x": "secret", ".git/config": "secret",
		"data/database-id": "1", "data/token": "secret", "data/deep/x": "secret"})
	t.Chdir(dir)
	os.Symlink(".specter", "link")
	for _, given := range []string{".specter", ".specter/", ".specter/deep", "link", ".git", "data", "data/deep"} {
		want(t, specter("workspace", "push", "notes", given), 1, "never")
	}
	want(t, specter("workspace", "push", "notes", "."), 0, "1 file", "skipped data")
	t.Chdir(filepath.Join(dir, ".specter"))
	want(t, specter("workspace", "push", "notes", "."), 1, "never")
}
