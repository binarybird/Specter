package control

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"specter.dev/specter/internal/model"
)

func keep(c *Control, w worker, name, text string) (Artifact, error) {
	var got Artifact
	err := c.PutArtifact(ctx, w.AgentRef, w.conv, "notes", name, "", strings.NewReader(text), func(a Artifact) model.Message {
		got = a
		return model.Message{Role: "tool", Text: "kept"}
	})
	return got, err
}

func mustKeep(t *testing.T, c *Control, w worker, name, text string) Artifact {
	t.Helper()
	a, err := keep(c, w, name, text)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func blobs(t *testing.T, c *Control) int {
	t.Helper()
	all, err := filepath.Glob(filepath.Join(c.data, "blobs", "??", "*"))
	if err != nil {
		t.Fatal(err)
	}
	return len(all)
}

func TestPutAndGet(t *testing.T) {
	c, _ := sharing(t)
	a, b := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b")
	one, two := mustKeep(t, c, a, "quote", "To be"), mustKeep(t, c, a, "other", "x")
	if one.ID != "a1" || two.ID != "a2" || one.Type != "text/plain" || one.Size != 5 || one.Author != a.address || one.Workspace != "notes" {
		t.Errorf("got %+v, %+v", one, two)
	}
	got, r, err := c.GetArtifact(ctx, b.AgentRef, b.conv, "", "a1")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if text, _ := io.ReadAll(r); string(text) != "To be" || got.Author != a.address || got.Name != "quote" || got.CreatedAt.IsZero() {
		t.Errorf("%q %+v", text, got)
	}
	read, err := c.ReadArtifact(ctx, b.AgentRef, b.conv, "", "a1", 0, 0)
	if err != nil || read.Text != "To be" || read.Lines != 1 {
		t.Errorf("%+v, %v", read, err)
	}
	for _, id := range []string{"a3", "a0", "a", "1", "r1", "a01", "a-1", "a99999999999999999999"} {
		_, _, err := c.GetArtifact(ctx, b.AgentRef, b.conv, "", id)
		wantCode(t, err, "NotFound")
	}
	for _, name := range []string{"", " ", "a\nb", strings.Repeat("x", 201)} {
		_, err := keep(c, a, name, "x")
		wantCode(t, err, "InvalidRequest")
	}
}

func TestSameContentTwice(t *testing.T) {
	c, _ := sharing(t)
	a, b := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b")
	one, two := mustKeep(t, c, a, "x", "same"), mustKeep(t, c, b, "y", "same")
	if one.ID == two.ID || one.Hash != two.Hash || blobs(t, c) != 1 {
		t.Errorf("%+v %+v, %d blobs", one, two, blobs(t, c))
	}
}

func TestArtifactScope(t *testing.T) {
	c, _ := sharing(t)
	mustKeep(t, c, workerOf(t, c, "r1", "a"), "x", "of r1")
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	b := workerOf(t, c, "r2", "a")
	_, _, err := c.GetArtifact(ctx, b.AgentRef, b.conv, "notes", "a1")
	other := wantCode(t, err, "NotFound")
	_, _, err = c.GetArtifact(ctx, b.AgentRef, b.conv, "notes", "a7")
	if never := wantCode(t, err, "NotFound"); strings.Replace(never.Message, "a7", "a1", 1) != other.Message {
		t.Errorf("%q tells more than %q", other.Message, never.Message)
	}
}

func TestArtifactAccess(t *testing.T) {
	c, _ := sharing(t)
	mustKeep(t, c, workerOf(t, c, "r1", "a"), "x", "x")
	k, o := workerOf(t, c, "r1", "k"), workerOf(t, c, "r1", "o")
	_, err := keep(c, k, "y", "y")
	wantCode(t, err, "Denied")
	_, _, err = c.GetArtifact(ctx, o.AgentRef, o.conv, "notes", "a1")
	wantCode(t, err, "Denied")
	if blobs(t, c) != 1 {
		t.Error("a refused artifact was stored")
	}
}

func TestArtifactCrash(t *testing.T) {
	c, pool := sharing(t)
	a := workerOf(t, c, "r1", "a")
	cut, stop := context.WithCancel(ctx)
	if err := c.PutArtifact(cut, a.AgentRef, a.conv, "notes", "x", "", strings.NewReader("x"), func(Artifact) model.Message {
		stop() // the content is written, and the transaction is open
		return model.Message{Role: "tool"}
	}); err == nil {
		t.Fatal("it was stored")
	}
	if blobs(t, c) != 1 || number(t, pool, `SELECT count(*) FROM artifacts`) != 0 {
		t.Error("an artifact exists")
	}
	if got := mustKeep(t, c, a, "x", "x"); got.ID != "a1" || blobs(t, c) != 1 || number(t, pool, `SELECT count(*) FROM artifacts`) != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestBinaryArtifact(t *testing.T) {
	c, _ := sharing(t)
	a := workerOf(t, c, "r1", "a")
	if err := c.PutArtifact(ctx, a.AgentRef, a.conv, "notes", "picture", "image/png", strings.NewReader("\x89PNG\x00"), nil); err != nil {
		t.Fatal(err)
	}
	got, err := c.ReadArtifact(ctx, a.AgentRef, a.conv, "notes", "a1", 0, 0)
	if err != nil || got.Text != "" || got.Note == "" || got.Type != "image/png" || got.Size != 5 {
		t.Errorf("%+v, %v", got, err)
	}
}

func TestArtifactLimits(t *testing.T) {
	c, _ := sharing(t, "spec:\n  collections:", "spec:\n  files: {maxSize: 8Ki, maxFileSize: 4Ki}\n  collections:")
	a := workerOf(t, c, "r1", "a")
	_, err := keep(c, a, "x", strings.Repeat("x", 4097))
	wantCode(t, err, "FileTooLarge")
	mustKeep(t, c, a, "x", strings.Repeat("x", 4096))
	mustKeep(t, c, a, "y", strings.Repeat("y", 4096))
	_, err = keep(c, a, "z", "z")
	wantCode(t, err, "WorkspaceFull")
	if left, _ := os.ReadDir(filepath.Join(c.data, "blobs", "tmp")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}
