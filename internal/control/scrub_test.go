package control

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/audit"
	"specter/internal/db/dbtest"
	"specter/internal/gitrepo"
	"specter/internal/model"
	"specter/internal/spec"
)

const (
	hard   = `p@s:s/w"rd-1`
	hidden = "[secret:orders-db]"
)

func quoted(s string) string { b, _ := json.Marshal(s); return string(b) }

// withSecret prepares a project whose secret orders-db has the value hard.
func withSecret(t *testing.T, c *Control) {
	t.Helper()
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	setSecret(t, c, "password", hard)
}

// nowhere checks that no column and no file holds the value in any form.
func nowhere(t *testing.T, c *Control, pool *pgxpool.Pool, value string) {
	t.Helper()
	for _, f := range append(forms(value), quoted(value), strings.Trim(quoted(value), `"`)) {
		if found := dbtest.Holding(t, pool, f); found != nil {
			t.Errorf("%s is in %v", f, found)
		}
	}
	files := 0
	err := filepath.WalkDir(c.data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		files++
		b, err := os.ReadFile(path)
		if bytes.Contains(b, []byte(value)) || strings.Contains(path, value) {
			t.Errorf("%s holds the value", path)
		}
		return err
	})
	if err != nil || files == 0 {
		t.Errorf("looked at %d files: %v", files, err)
	}
}

func TestScrubbedTurn(t *testing.T) {
	c, pool, a, ref := started(t, "")
	withSecret(t, c)
	raw := json.RawMessage(`{"signed":"form"}`)
	say := func(m model.Message, added ...model.Message) Committed {
		t.Helper()
		out, err := c.CommitReply(ctx, ref, reserve(t, c, ref, a.Conv, 10), added, nil, m, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	clean := model.Message{Role: "assistant", Text: "Fine.", Raw: raw, Reasoning: "I think."}
	if got := say(clean); got.Edits != 0 || string(got.Reply.Raw) != string(raw) {
		t.Errorf("%+v", got)
	}
	got := say(model.Message{Role: "assistant", Text: "It is " + hard, Reasoning: hard + "!", Raw: raw, ToolCalls: []model.ToolCall{
		{ID: "1", Name: "send", Args: `{"text": ` + quoted(hard) + `, "n": 1}`}, {ID: "2", Name: "send", Args: `{"text": "x"}`}, {ID: "3", Name: hard, Args: `{"broken ` + hard},
	}}, model.Message{Role: "user", Text: "Is it " + hard + "?"})
	want := model.Message{Role: "assistant", Text: "It is " + hidden, Reasoning: hidden + "!", ToolCalls: []model.ToolCall{
		{ID: "1", Name: "send", Args: `{"text": "` + hidden + `", "n": 1}`, Redacted: true}, {ID: "2", Name: "send", Args: `{"text": "x"}`}, {ID: "3", Name: hidden, Args: `{"broken ` + hidden, Redacted: true},
	}}
	if fmt.Sprintf("%+v", got.Reply) != fmt.Sprintf("%+v", want) || got.Edits != 2 || got.Added[0].Text != "Is it "+hidden+"?" {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	// A value only in the provider's own form.
	if got := say(model.Message{Role: "assistant", Text: "Fine.", Raw: json.RawMessage(`{"thinking": ` + quoted(hard) + `}`)}); got.Reply.Raw != nil || got.Reply.Text != "Fine." || got.Edits != 3 {
		t.Errorf("%+v", got)
	}
	// A result that is JSON stays JSON.
	if err := c.CommitResult(ctx, ref, a.Conv, model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "1", Text: `{"found": ` + quoted(hard) + `}`}}}); err != nil {
		t.Fatal(err)
	}
	r, err := c.Reserve(ctx, ref, a.Conv, spec.Budget{Turns: 1})
	if err != nil || r.Edits != 4 {
		t.Errorf("%+v %v", r, err)
	}
	turns, err := c.Turns(ctx, a.Conv)
	if err != nil || len(turns) != 5 {
		t.Fatalf("%d turns, %v", len(turns), err)
	}
	if string(turns[0].Raw) != string(raw) || turns[2].Raw != nil || turns[4].ToolResults[0].Text != `{"found": "`+hidden+`"}` {
		t.Errorf("%+v", turns)
	}
	nowhere(t, c, pool, hard)
}

func TestScrubFollowsRotation(t *testing.T) {
	c, _, a, ref := started(t, "")
	withSecret(t, c)
	text := func(said string) string {
		t.Helper()
		if err := c.CommitResult(ctx, ref, a.Conv, model.Message{Role: "user", Text: said}); err != nil {
			t.Fatal(err)
		}
		turns, _ := c.Turns(ctx, a.Conv)
		return turns[len(turns)-1].Text
	}
	for i := range 5 {
		next := fmt.Sprintf("rotated value %d", i)
		if got := text(next); got != next {
			t.Errorf("before: %s", got)
		}
		setSecret(t, c, "password", next)
		if got := text(next); got != hidden {
			t.Errorf("after: %s", got)
		}
	}
	// A new derived key counts at once, and a deleted secret no longer does.
	apply(t, c, "derived", decode(t, "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: orders-db}\nspec: {keys: [password], derived: {twice: '{{password}}/{{password}}'}}"))
	if got := text("rotated value 4/rotated value 4"); got != hidden {
		t.Error(got)
	}
	if err := c.Delete(ctx, by("delete"), orders, false); err != nil {
		t.Fatal(err)
	}
	if got := text("rotated value 4"); got != "rotated value 4" {
		t.Error(got)
	}
	// What a failed change would have stored is not remembered.
	setSecret(t, c, "password", "value number one")
	if err := c.SetSecret(ctx, by("bad"), orders, "nope", []byte("value number two"), false); err == nil {
		t.Error("set an undeclared key")
	}
	if got := text("value number two"); got != "value number two" {
		t.Error(got)
	}
}

func TestApplyWithSecret(t *testing.T) {
	c, pool := opened(t)
	setSecret(t, c, "password", hard)
	_, err := c.Apply(ctx, by("role"), example(t, "You write what you are asked to write.", `'The password is p@s:s/w"rd-1.'`), ApplyOptions{})
	e := wantCode(t, err, "ValidationFailed")
	if len(e.Fields) != 1 || e.Fields[0].Code != "SecretDetected" || e.Fields[0].Field != "spec.prompt.text" || strings.Contains(fmt.Sprintf("%v %+v", err, e), hard) || !strings.Contains(e.Message, "orders-db") {
		t.Errorf("%+v", e)
	}
	_, err = c.Apply(ctx, by("values"), decode(t, "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: other, labels: {a: 'long enough'}}\nspec: {keys: [k], values: {p: 'p@s:s/w\"rd-1'}}"), ApplyOptions{})
	if e := wantCode(t, err, "ValidationFailed"); e.Fields[0].Field != "spec.values.p" {
		t.Errorf("%+v", e)
	}
	nowhere(t, c, pool, hard)
}

// archive makes a tar stream of files.
func archive(files map[string]string) io.Reader {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for name, text := range files {
		w.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(text))})
		w.Write([]byte(text))
	}
	w.Close()
	return &b
}

func TestPushWithSecret(t *testing.T) {
	c, pool := opened(t)
	k := spec.Key{Project: "default", Kind: "Workspace", Name: "notes"}
	apply(t, c, "ws", decode(t, "apiVersion: specter/v1alpha1\nkind: Workspace\nmetadata: {name: notes}\nspec: {}"))
	setSecret(t, c, "password", hard)
	for name, files := range map[string]map[string]string{
		"in a file":                 {"a.txt": "fine", "b.env": strings.Repeat("x", 100_000) + "PASSWORD=" + hard},
		"in the name of a file":     {"p@s:s/w\"rd-1.txt": "fine"},
		"at the end of a long file": {"a.txt": strings.Repeat("y", 1<<20) + hard},
	} {
		_, err := c.PushFiles(ctx, by(name), k, archive(files), "Push", false)
		if e := wantCode(t, err, "SecretDetected"); strings.Contains(e.Message, hard) || !strings.Contains(e.Message, "orders-db") {
			t.Errorf("%s: %+v", name, e)
		}
	}
	if _, err := c.PushFiles(ctx, by("message"), k, archive(map[string]string{"a.txt": "fine"}), "Uses "+hard, false); err != nil {
		t.Fatal(err)
	}
	h, _, err := c.ViewHistory(ctx, by("history"), Looking{Workspace: k})
	if err != nil || len(h) != 1 || h[0].Message != "Uses "+hidden {
		t.Errorf("%+v %v", h, err)
	}
	nowhere(t, c, pool, hard)

	if _, err := c.PushFiles(ctx, by("second"), k, archive(map[string]string{"b.txt": "fine"}), "Second", false); err != nil {
		t.Fatal(err)
	}
	was := shownHistory
	shownHistory = 1
	h, more, err := c.ViewHistory(ctx, by("short"), Looking{Workspace: k})
	shownHistory = was
	if err != nil || !more || len(h) != 1 || h[0].Message != "Second" {
		t.Errorf("%+v %v %v", h, more, err)
	}
	es, more, err := c.QueryAudit(ctx, by("audit"), audit.Filter{Stream: "default", Limit: 1})
	if err != nil || !more || len(es) != 1 {
		t.Fatalf("%+v %v %v", es, more, err)
	}
	if es, more, err = c.QueryAudit(ctx, by("audit"), audit.Filter{Stream: "default", After: es[0].Sequence}); err != nil || more || len(es) < 3 {
		t.Errorf("%d %v %v", len(es), more, err)
	}
}

// What agents write, with a value that became known after their host sent it.
func TestEffectsAreScrubbed(t *testing.T) {
	c, pool := sharing(t)
	lead, reader, checker, outsider := workerOf(t, c, "r1", "l"), workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "k"), workerOf(t, c, "r1", "o")
	withSecret(t, c)
	_, err := save(c, lead, "reports/a.md", "It is "+hard, "")
	if e := wantCode(t, err, "SecretDetected"); strings.Contains(e.Message, hard) || !strings.Contains(e.Message, "reports/a.md") || !strings.Contains(e.Message, "orders-db") {
		t.Error(e)
	}
	if _, err := save(c, lead, "reports/"+hard, "x", ""); Code(err) != "SecretDetected" || strings.Contains(err.Error(), hard) {
		t.Error(err)
	}
	commit := func(string, []gitrepo.File) model.Message { return model.Message{Role: "tool"} }
	if err := c.CommitFiles(ctx, lead.AgentRef, lead.conv, "notes", []FileChange{{Path: "reports/a.md", Text: "x"}}, "About "+hard, commit); err != nil {
		t.Fatal(err)
	}
	if _, err := keep(c, reader, "evidence", hard); Code(err) != "SecretDetected" || strings.Contains(err.Error(), hard) {
		t.Error(err)
	}
	if a := mustKeep(t, c, reader, "evidence of "+hard, "fine"); a.Name != "evidence of "+hidden {
		t.Error(a.Name)
	}
	rec := mustAdd(t, c, reader, finding("x "+hidden, "")) // a marker is ordinary text
	rec, err = add(c, reader, `{"claim": `+quoted("x "+hard)+`, "source": "s"}`)
	if err != nil || !strings.Contains(string(rec.Data), "x "+hidden) {
		t.Errorf("%s %v", rec.Data, err)
	}
	set := map[string]any{"source": hard, "weight": json.Number("1.50")}
	err = c.UpdateRecord(ctx, checker.AgentRef, checker.conv, "notes", rec.ID, 1, set, func(r StoredRecord) model.Message { rec = r; return model.Message{Role: "tool"} })
	if err != nil || !strings.Contains(string(rec.Data), `"source": "`+hidden) || !strings.Contains(string(rec.Data), "1.50") {
		t.Errorf("%s %v", rec.Data, err)
	}
	if all := mustClaim(t, c, reader, "check "+hard); all[0].Name != "check "+hidden {
		t.Errorf("%+v", all)
	}
	if err := finishWork(c, reader, "check "+hard, "is "+hard); err != nil {
		t.Error(err)
	}
	if err := c.SetTimer(ctx, lead.AgentRef, lead.conv, time.Hour, "try "+hard); err != nil {
		t.Error(err)
	}
	sub := NewTask{Name: "sub", Assignee: "reader", Text: "use " + hard, Data: json.RawMessage(`[` + quoted(hard) + `]`), ResultSchema: json.RawMessage(`{"const": ` + quoted(hard) + `}`)}
	if err := c.CreateTask(ctx, lead.AgentRef, lead.conv, sub); err != nil {
		t.Error(err)
	}
	if err := c.DenyTool(ctx, lead.AgentRef, lead.conv, model.ToolCall{ID: "9", Name: hard, Args: strings.Repeat("a", 4<<10-5) + hard}, "ToolDenied", 0); err != nil {
		t.Error(err)
	}
	if err := c.BlockTask(ctx, checker.AgentRef, checker.conv, "I need "+hard, nil); err != nil {
		t.Error(err)
	}
	if err := c.FinishTask(ctx, outsider.AgentRef, outsider.conv, Result{Text: hard, Data: json.RawMessage(quoted(hard))}); err != nil {
		t.Error(err)
	}
	nowhere(t, c, pool, hard)
	found := dbtest.Holding(t, pool, hidden)
	for _, column := range []string{"records.data", "tasks.note", "tasks.input", "tasks.result", "tasks.result_schema", "timers.note", "audit_entries.entry", "work_items.name", "work_items.result", "artifacts.name"} {
		if !slices.Contains(found, column) {
			t.Errorf("%s does not hold the marker, only %v", column, found)
		}
	}
}

func TestMessagesAreScrubbed(t *testing.T) {
	c, pool := planned(t, everyone, "")
	withSecret(t, c)
	lead, w0 := workerOf(t, c, "r1", "l"), workerOf(t, c, "r1", "w0")
	to := w0.address[strings.Index(w0.address, "/")+1:]
	if _, err := send(t, c, lead.AgentRef, lead.conv, Outgoing{To: to, Kind: "tell", Text: "It is " + hard}); err != nil {
		t.Fatal(err)
	}
	a := mustSend(t, c, lead.AgentRef, lead.conv, Outgoing{To: to, Kind: "ask", Type: "question", Data: json.RawMessage(`{"topic": ` + quoted(hard) + `}`)})
	if err := c.Reply(ctx, w0.AgentRef, w0.conv, a.Number, Outgoing{ID: MessageID(w0.conv, "x"), Type: "text", Text: "So " + hard}, false, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := send(t, c, lead.AgentRef, lead.conv, Outgoing{To: hard, Kind: "tell", Type: hard, Text: "x"}); err == nil {
		t.Error("sent a message to nobody")
	}
	nowhere(t, c, pool, hard)
	if n := number(t, pool, `SELECT count(*) FROM inbox WHERE strpos(body::text, $1) > 0`, hidden); n != 3 {
		t.Errorf("%d messages hold the marker", n)
	}
}

type nested struct{ Value string }

func (n nested) LogValue() slog.Value { return slog.GroupValue(slog.String("inner", n.Value)) }

func TestLogIsScrubbed(t *testing.T) {
	c, _ := opened(t)
	var out bytes.Buffer
	log := slog.New(c.LogHandler(slog.NewTextHandler(&out, nil)))
	setSecret(t, c, "password", hard)
	other := spec.Key{Project: "elsewhere", Kind: "Secret", Name: "far"}
	if err := c.SetSecret(ctx, by("far"), other, "k", []byte("another project"), false); err != nil {
		t.Fatal(err)
	}
	log.With("with", hard).WithGroup("g").Error("said "+hard, "error", errors.New("bad "+hard), "n", 5, slog.Group("h", "x", hard), "v", nested{hard}, "list", []string{hard}, "far", "another project")
	if got := out.String(); strings.Contains(got, "p@s") || strings.Contains(got, "another") || strings.Count(got, hidden) != 6 || !strings.Contains(got, "g.n=5") || !strings.Contains(got, "[secret:far]") {
		t.Error(got)
	}
	// They are known again from the start.
	again := New(c.db, c.data)
	if err := again.Open(ctx); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	slog.New(again.LogHandler(slog.NewTextHandler(&out, nil))).Info(hard)
	if !strings.Contains(out.String(), hidden) {
		t.Error(out.String())
	}
}

// What an operator tells a task is a message too.
func TestResumeIsScrubbed(t *testing.T) {
	c, pool := planned(t, reviewed, "")
	withSecret(t, c)
	ref, v := at(t, c, "a")
	if err := c.BlockTask(ctx, ref, v.UID, "No password", nil); err != nil {
		t.Fatal(err)
	}
	text := "Use " + hard
	if err := c.ResumeTask(ctx, by("r"), runKey("r1"), "a", text); err != nil {
		t.Fatal(err)
	}
	if got := notices(t, c, "a"); !strings.Contains(got, "The operator says:\nUse "+hidden) {
		t.Error(got)
	}
	nowhere(t, c, pool, hard)
	// Nor a plain hash, from which a value could be guessed.
	b, _ := json.Marshal([]any{"resumeTask", []any{runKey("r1"), []string{"a", text}}})
	if n := number(t, pool, `SELECT count(*) FROM operations WHERE request_hash = $1`, fmt.Sprintf("%x", sha256.Sum256(b))); n != 0 {
		t.Error("the request's plain hash is stored")
	}
}
