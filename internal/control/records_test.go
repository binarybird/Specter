package control

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"specter.dev/specter/internal/model"
)

func add(c *Control, w worker, data string) (StoredRecord, error) {
	var got StoredRecord
	err := c.AppendRecord(ctx, w.AgentRef, w.conv, "notes", "findings", json.RawMessage(data), func(r StoredRecord) model.Message {
		got = r
		return model.Message{Role: "tool", Text: "added"}
	})
	return got, err
}

func mustAdd(t *testing.T, c *Control, w worker, data string) StoredRecord {
	t.Helper()
	r, err := add(c, w, data)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func query(t *testing.T, c *Control, w worker, q Query) ([]StoredRecord, bool) {
	t.Helper()
	q.Collection = "findings"
	all, more, err := c.QueryRecords(ctx, w.AgentRef, w.conv, "notes", q)
	if err != nil {
		t.Fatal(err)
	}
	return all, more
}

func ids(all []StoredRecord) string {
	var s []string
	for _, r := range all {
		s = append(s, r.ID)
	}
	return strings.Join(s, " ")
}

func finding(claim string, extra string) string {
	return fmt.Sprintf(`{"claim": %q, "source": "s"%s}`, claim, extra)
}

func TestAppendAndQuery(t *testing.T) {
	c, _ := sharing(t)
	a, k := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "k")
	first := mustAdd(t, c, a, finding("b", `, "weight": 10`))
	mustAdd(t, c, a, finding("a", `, "weight": 9`))
	mustAdd(t, c, k, finding("c", ""))
	mustAdd(t, c, a, finding("a", `, "weight": 12345678901234567890`))
	if first.ID != "r1" || first.Revision != 1 || first.Author != a.address || first.Editor != a.address || first.Task == "" || first.CreatedAt.IsZero() {
		t.Errorf("got %+v", first)
	}
	for _, tt := range []struct {
		q    Query
		want string
		more bool
	}{
		{Query{}, "r1 r2 r3 r4", false},
		{Query{Where: map[string]any{"claim": "a"}}, "r2 r4", false},
		{Query{Where: map[string]any{"claim": "a", "weight": 9}}, "r2", false},
		{Query{Where: map[string]any{"weight": "9"}}, "", false},
		{Query{Where: map[string]any{"weight": nil}}, "r3", false},
		{Query{Where: map[string]any{"nope": 1}}, "", false},
		{Query{Sort: "weight"}, "r2 r1 r4 r3", false},
		{Query{Sort: "weight", Descending: true}, "r4 r1 r2 r3", false},
		{Query{Sort: "claim"}, "r2 r4 r1 r3", false},
		{Query{Sort: "claim", Descending: true}, "r3 r1 r2 r4", false},
		{Query{Descending: true}, "r4 r3 r2 r1", false},
		{Query{Limit: 2}, "r1 r2", true},
		{Query{Limit: 2, Offset: 2}, "r3 r4", false},
		{Query{Limit: 1000}, "r1 r2 r3 r4", false},
	} {
		if got, more := query(t, c, k, tt.q); ids(got) != tt.want || more != tt.more {
			t.Errorf("%+v: %s, more %v", tt.q, ids(got), more)
		}
	}
	got, _ := query(t, c, a, Query{Where: map[string]any{"claim": "a", "source": "s"}, Offset: 1})
	if len(got) != 1 || !strings.Contains(string(got[0].Data), "12345678901234567890") {
		t.Errorf("a large number changed: %s", got[0].Data)
	}
}

func TestGuarded(t *testing.T) {
	c, pool := sharing(t)
	a, k := workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "k")
	for _, v := range []string{"true", "false", "null"} {
		_, err := add(c, a, finding("x", `, "confirmed": `+v))
		if e := wantCode(t, err, "FieldGuarded"); !strings.Contains(e.Message, "confirmed") {
			t.Errorf("got %s", e.Message)
		}
	}
	if number(t, pool, `SELECT count(*) FROM records`) != 0 {
		t.Error("something was stored")
	}
	mustAdd(t, c, k, finding("own", `, "confirmed": true`))
	r := mustAdd(t, c, a, finding("x", ""))
	wantCode(t, c.UpdateRecord(ctx, a.AgentRef, a.conv, "notes", r.ID, 1, map[string]any{"confirmed": true}, nil), "Denied")
	var got StoredRecord
	if err := c.UpdateRecord(ctx, k.AgentRef, k.conv, "notes", r.ID, 1, map[string]any{"confirmed": true}, func(r StoredRecord) model.Message {
		got = r
		return model.Message{Role: "tool"}
	}); err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || got.Author != a.address || got.Editor != k.address || !strings.Contains(string(got.Data), `"confirmed": true`) && !strings.Contains(string(got.Data), `"confirmed":true`) {
		t.Errorf("got %+v %s", got, got.Data)
	}
}

func TestInvalidRecord(t *testing.T) {
	c, _ := sharing(t)
	a := workerOf(t, c, "r1", "a")
	for _, data := range []string{`{"claim": "x"}`, finding("x", `, "weight": "heavy"`), finding("x", `, "nope": 1`), `"text"`, `null`, `[]`,
		`{"claim": "a\u0000b", "source": "s"}`, finding(strings.Repeat("x", maxRecord), "")} {
		_, err := add(c, a, data)
		if e := wantCode(t, err, "InvalidRecord"); !strings.Contains(e.Message, `"claim"`) {
			t.Errorf("the schema is not in %s", e.Message)
		}
	}
	err := c.AppendRecord(ctx, a.AgentRef, a.conv, "notes", "nope", json.RawMessage(finding("x", "")), nil)
	if e := wantCode(t, err, "NotFound"); !strings.Contains(e.Message, "findings") {
		t.Errorf("got %s", e.Message)
	}
	if r := mustAdd(t, c, a, `{"claim": "\ud800", "source": "s"}`); !strings.Contains(string(r.Data), "\uFFFD") {
		t.Errorf("got %s", r.Data)
	}
}

func TestArtifactField(t *testing.T) {
	c, _ := sharing(t)
	a := workerOf(t, c, "r1", "a")
	mustKeep(t, c, a, "x", "x")
	mustAdd(t, c, a, finding("x", `, "evidence": "a1"`))
	apply(t, c, "run-r2", decode(t, sharedRun("r2")))
	other := mustKeep(t, c, workerOf(t, c, "r2", "a"), "y", "y")
	for _, id := range []string{"a9", other.ID, "x"} {
		_, err := add(c, a, finding("x", `, "evidence": "`+id+`"`))
		if e := wantCode(t, err, "InvalidRecord"); !strings.Contains(e.Message, "evidence") || !strings.Contains(e.Message, id) {
			t.Errorf("got %s", e.Message)
		}
	}
	k := workerOf(t, c, "r1", "k")
	wantCode(t, c.UpdateRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 1, map[string]any{"evidence": "a9"}, nil), "InvalidRecord")
}

func TestRecordConflict(t *testing.T) {
	c, _ := sharing(t)
	k := workerOf(t, c, "r1", "k")
	mustAdd(t, c, k, finding("x", ""))
	set := func(revision int, claim string) error {
		return c.UpdateRecord(ctx, k.AgentRef, k.conv, "notes", "r1", revision, map[string]any{"claim": claim}, nil)
	}
	if err := set(1, "first"); err != nil {
		t.Fatal(err)
	}
	if e := wantCode(t, set(1, "second"), "RecordConflict"); !strings.Contains(e.Message, "first") || !strings.Contains(e.Message, `"revision":2`) {
		t.Errorf("got %s", e.Message)
	}
	wantCode(t, c.DeleteRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 1), "RecordConflict")
	if err := c.DeleteRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 2, model.Message{Role: "tool"}); err != nil {
		t.Fatal(err)
	}
	wantCode(t, c.DeleteRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 2), "NotFound")
	if r := mustAdd(t, c, k, finding("y", "")); r.ID != "r2" {
		t.Errorf("the number of a deleted record was used again: %s", r.ID)
	}
}

func TestUpdateIsChecked(t *testing.T) {
	c, _ := sharing(t)
	k := workerOf(t, c, "r1", "k")
	mustAdd(t, c, k, finding("x", `, "weight": 1`))
	for _, set := range []map[string]any{{"weight": "x"}, {"claim": nil}, {"nope": 1}, {"claim": strings.Repeat("x", maxRecord)}, {"claim": "a\x00"}} {
		wantCode(t, c.UpdateRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 1, set, nil), "InvalidRecord")
	}
	wantCode(t, c.UpdateRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 1, nil, nil), "InvalidRequest")
	if err := c.UpdateRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 1, map[string]any{"weight": nil}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := query(t, c, k, Query{}); got[0].Revision != 2 || strings.Contains(string(got[0].Data), "weight") {
		t.Errorf("got %+v %s", got, got[0].Data)
	}
}

func TestRecordScope(t *testing.T) {
	for _, tt := range []struct {
		isolation string
		sees      int
	}{{"run", 0}, {"none", 1}} {
		t.Run(tt.isolation, func(t *testing.T) {
			c, _ := sharing(t, "workspaceRef: notes\n", "workspaceRef: notes\n      isolation: "+tt.isolation+"\n")
			mustAdd(t, c, workerOf(t, c, "r1", "a"), finding("x", ""))
			apply(t, c, "run-r2", decode(t, sharedRun("r2")))
			k := workerOf(t, c, "r2", "k")
			if got, _ := query(t, c, k, Query{}); len(got) != tt.sees {
				t.Errorf("r2 sees %+v", got)
			}
			err := c.UpdateRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 1, map[string]any{"claim": "y"}, nil)
			if tt.sees == 0 {
				wantCode(t, err, "NotFound")
			} else if err != nil {
				t.Error(err)
			}
		})
	}
}

func TestSchemaChange(t *testing.T) {
	c, _ := sharing(t)
	a := workerOf(t, c, "r1", "a")
	mustAdd(t, c, a, finding("x", ""))
	change := func(key, old, new string) error {
		_, err := c.Apply(ctx, by(key), decode(t, sharedYAML(t, old, new)), ApplyOptions{})
		return err
	}
	if e := wantCode(t, change("required", "required: [claim, source]", "required: [claim, source, weight]"), "ValidationFailed"); !strings.Contains(e.Message, "r1") || len(e.Fields) != 1 ||
		e.Fields[0].Field != "spec.collections[0].schema" {
		t.Errorf("got %+v", e)
	}
	wantCode(t, change("removed", "name: findings", "name: others"), "ValidationFailed")
	_, err := add(c, a, finding("x", `, "extra": 1`))
	wantCode(t, err, "InvalidRecord")
	if err := change("optional", "weight: {type: number}", "weight: {type: number}\n          extra: {type: number}"); err != nil {
		t.Fatal(err)
	}
	mustAdd(t, c, a, finding("x", `, "extra": 1`))
	if k := workerOf(t, c, "r1", "k"); c.DeleteRecord(ctx, k.AgentRef, k.conv, "notes", "r1", 1) != nil || c.DeleteRecord(ctx, k.AgentRef, k.conv, "notes", "r2", 1) != nil {
		t.Fatal("cannot delete")
	}
	if err := change("removed when empty", "name: findings", "name: others"); err != nil {
		t.Error(err)
	}
}

func TestAppendsAtOnce(t *testing.T) {
	c, _ := sharing(t)
	ws := []worker{workerOf(t, c, "r1", "a"), workerOf(t, c, "r1", "b"), workerOf(t, c, "r1", "c")}
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			if _, err := add(c, ws[i%3], finding(fmt.Sprint(i), "")); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	all, _ := query(t, c, ws[0], Query{Limit: 100})
	seen := map[string]bool{}
	for _, r := range all {
		seen[r.ID] = true
	}
	if len(all) != 50 || len(seen) != 50 {
		t.Errorf("%d records, %d numbers", len(all), len(seen))
	}
}

func TestLargePage(t *testing.T) {
	c, _ := sharing(t)
	a := workerOf(t, c, "r1", "a")
	mustAdd(t, c, a, finding(strings.Repeat("x", maxRecord-100), "")) // more than a result may hold
	for range 3 {
		mustAdd(t, c, a, finding(strings.Repeat("y", 100<<10), ""))
	}
	var seen []string
	for more := true; more; {
		var all []StoredRecord
		all, more = query(t, c, a, Query{Offset: len(seen)})
		if len(all) == 0 {
			t.Fatal("an empty page")
		}
		for _, r := range all {
			seen = append(seen, r.ID)
		}
	}
	if !slices.Equal(seen, []string{"r1", "r2", "r3", "r4"}) {
		t.Errorf("saw %v", seen)
	}
}
