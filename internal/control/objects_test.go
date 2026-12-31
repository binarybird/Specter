package control

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/spec"
)

func TestMain(m *testing.M) { os.Exit(dbtest.Main(m)) }

var ctx = context.Background()

func setup(t *testing.T) (*Control, *pgxpool.Pool) {
	t.Parallel() // each test has its own database
	pool := dbtest.New(t)
	return New(pool, t.TempDir()), pool
}

func by(key string) Caller {
	return Caller{Actor: audit.Actor{Kind: "user", ID: "u1", Name: "admin"}, OperationKey: key, RequestID: "req-" + key}
}

// example decodes the one-agent team, with text replaced.
func example(t *testing.T, replace ...string) []*spec.Object {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/one-agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return decode(t, strings.NewReplacer(replace...).Replace(string(b)))
}

func decode(t *testing.T, text string) []*spec.Object {
	t.Helper()
	objs, problems := spec.Decode("x.yaml", strings.NewReader(text))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	// Most tests resume what is blocked, as only interactive teams can.
	for _, o := range objs {
		if team, ok := o.Spec.(*spec.Team); ok && !strings.Contains(text, alone) {
			team.Interactive = true
		}
	}
	return objs
}

func apply(t *testing.T, c *Control, key string, objs []*spec.Object) []Change {
	t.Helper()
	changes, err := c.Apply(ctx, by(key), objs, ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return changes
}

func wantCode(t *testing.T, err error, code string) *Error {
	t.Helper()
	var e *Error
	if !errors.As(err, &e) || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
	return e
}

func actions(t *testing.T, pool *pgxpool.Pool) []string {
	t.Helper()
	var names []string
	for _, e := range entries(t, pool) {
		names = append(names, e.Action)
	}
	return names
}

func entries(t *testing.T, pool *pgxpool.Pool) []audit.Entry {
	t.Helper()
	es, err := audit.List(ctx, pool, audit.Filter{Stream: "default"})
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func count(changes []Change, action string) (n int) {
	for _, c := range changes {
		if c.Action == action {
			n++
		}
	}
	return n
}

var writer = spec.Key{Project: "default", Kind: "Role", Name: "writer"}

func TestApplyAll(t *testing.T) {
	c, pool := setup(t)
	if ch := apply(t, c, "1", example(t)); count(ch, "created") != 4 {
		t.Errorf("changes %+v", ch)
	}
	es := entries(t, pool)
	if len(es) != 4 {
		t.Fatalf("%d entries", len(es))
	}
	for _, e := range es {
		if e.Action != "object.applied" || e.Details["transaction"] != es[0].Details["transaction"] || e.Actor.Name != "admin" || e.Context.Request != "req-1" {
			t.Errorf("entry %+v", e)
		}
	}
	s, err := c.Get(ctx, writer)
	if err != nil || s.Revision != 1 || s.UID == "" || s.Object.Spec.(*spec.Role).Budget.Turns != 10 {
		t.Errorf("stored %+v, %v", s, err)
	}
	if l, err := c.List(ctx, "default", "Role"); err != nil || len(l) != 1 {
		t.Errorf("list %v, %v", l, err)
	}
}

func TestApplyOneBadChangesNothing(t *testing.T) {
	c, pool := setup(t)
	objs := example(t, "roleRef: writer", "roleRef: nobody")
	_, err := c.Apply(ctx, by("1"), objs, ApplyOptions{})
	if e := wantCode(t, err, "ValidationFailed"); len(e.Fields) != 1 || e.Fields[0].Field != "spec.members[0].roleRef" {
		t.Errorf("fields %+v", e.Fields)
	}
	if _, err := c.Get(ctx, writer); err == nil {
		t.Error("an object was stored")
	}
	if a := actions(t, pool); len(a) != 0 {
		t.Errorf("entries %v", a)
	}
}

func TestApplyUnchangedThenUpdated(t *testing.T) {
	c, pool := setup(t)
	apply(t, c, "1", example(t))
	if ch := apply(t, c, "2", example(t)); count(ch, "unchanged") != 4 || ch[0].Revision != 1 {
		t.Errorf("changes %+v", ch)
	}
	if n := len(entries(t, pool)); n != 4 {
		t.Errorf("%d entries", n)
	}
	ch := apply(t, c, "3", example(t, "turns: 10", "turns: 11"))
	if count(ch, "updated") != 1 || count(ch, "unchanged") != 3 {
		t.Errorf("changes %+v", ch)
	}
	if s, _ := c.Get(ctx, writer); s.Revision != 2 || s.Object.Spec.(*spec.Role).Budget.Turns != 11 {
		t.Errorf("stored %+v", s)
	}
}

func TestOperationKey(t *testing.T) {
	c, pool := setup(t)
	first := apply(t, c, "1", example(t))
	if again := apply(t, c, "1", example(t)); !slices.Equal(first, again) {
		t.Errorf("first %+v, again %+v", first, again)
	}
	if n := len(entries(t, pool)); n != 4 {
		t.Errorf("%d entries", n)
	}
	_, err := c.Apply(ctx, by("1"), example(t, "turns: 10", "turns: 11"), ApplyOptions{})
	wantCode(t, err, "IdempotencyConflict")
	_, err = c.Apply(ctx, by(""), example(t), ApplyOptions{})
	wantCode(t, err, "InvalidRequest")
}

func TestSameKeyAtOnce(t *testing.T) {
	c, pool := setup(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if ch, err := c.Apply(ctx, by("1"), example(t), ApplyOptions{}); err != nil || count(ch, "created") != 4 {
				t.Errorf("%v, %v", ch, err)
			}
		})
	}
	wg.Wait()
	if n := len(entries(t, pool)); n != 4 {
		t.Errorf("%d entries", n)
	}
}

func TestIfRevision(t *testing.T) {
	c, _ := setup(t)
	apply(t, c, "1", example(t))
	role := func(turns string) []*spec.Object { return example(t, "turns: 10", "turns: "+turns)[2:3] }
	if _, err := c.Apply(ctx, by("2"), role("11"), ApplyOptions{IfRevision: 1}); err != nil {
		t.Fatal(err)
	}
	_, err := c.Apply(ctx, by("3"), role("12"), ApplyOptions{IfRevision: 1})
	wantCode(t, err, "RevisionConflict")
	_, err = c.Apply(ctx, by("4"), example(t), ApplyOptions{IfRevision: 1})
	wantCode(t, err, "InvalidRequest")
}

func TestDelete(t *testing.T) {
	c, pool := setup(t)
	apply(t, c, "1", example(t))
	if e := wantCode(t, c.Delete(ctx, by("2"), writer, false), "StillReferenced"); !strings.Contains(e.Message, "Team solo") {
		t.Errorf("message %q", e.Message)
	}
	solo := spec.Key{Project: "default", Kind: "Team", Name: "solo"}
	for i, k := range []spec.Key{solo, writer} {
		if err := c.Delete(ctx, by(string(rune('a'+i))), k, false); err != nil {
			t.Fatal(err)
		}
	}
	_, err := c.Get(ctx, writer)
	wantCode(t, err, "NotFound")
	wantCode(t, c.Delete(ctx, by("9"), writer, false), "NotFound")
	if a := actions(t, pool); a[len(a)-1] != "object.deleted" || len(a) != 6 {
		t.Errorf("entries %v", a)
	}
}

func TestDryRun(t *testing.T) {
	c, pool := setup(t)
	ch, err := c.Apply(ctx, by("1"), example(t), ApplyOptions{DryRun: true})
	if err != nil || count(ch, "created") != 4 {
		t.Fatalf("%v, %v", ch, err)
	}
	if _, err := c.Get(ctx, writer); err == nil || len(entries(t, pool)) != 0 {
		t.Error("a dry run stored something")
	}
	apply(t, c, "1", example(t)) // the key was not used up
}

func TestAuditOutage(t *testing.T) {
	c, pool := setup(t)
	apply(t, c, "1", example(t))
	repair := dbtest.BreakAudit(t, pool)
	changed := example(t, "turns: 10", "turns: 11")
	_, err := c.Apply(ctx, by("2"), changed, ApplyOptions{})
	wantCode(t, err, "AuditUnavailable")
	if s, err := c.Get(ctx, writer); err != nil || s.Revision != 1 {
		t.Errorf("stored %+v, %v", s, err)
	}
	repair()
	apply(t, c, "2", changed)
}

// Agents lock their run and then a workspace. An apply that changes both must
// do the same, or the two could wait for each other.
func TestApplyLocksRunsFirst(t *testing.T) {
	c, pool := sharing(t)
	changed := sharedYAML(t, "metadata: {name: notes}", "metadata: {name: notes, labels: {a: b}}") + "\n---\n" +
		strings.Replace(sharedRun("r1"), "spec: {", "spec: {paused: true, ", 1)
	objs := decode(t, changed)
	agent, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Rollback(ctx)
	if _, err := agent.Exec(ctx, `SELECT FROM runs FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	applied := make(chan error, 1)
	go func() {
		_, err := c.Apply(ctx, by("both"), objs, ApplyOptions{})
		applied <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); number(t, pool, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the apply does not wait for the run")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := agent.Exec(ctx, `SELECT FROM workspaces FOR UPDATE NOWAIT`); err != nil {
		t.Errorf("the apply has the workspace while it waits for the run: %v", err)
	}
	agent.Rollback(ctx)
	if err := <-applied; err != nil {
		t.Error(err)
	}
}

const keyed = `apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: k}
spec: {keys: [a, b, c], derived: {d: "x{{b}}"}}
---
apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: scripted}
spec:
  provider: anthropic
  auth: {secretRef: {name: k, key: d}}
  models: [{name: test-model, contextWindow: 100000}]
`

func TestKeyStillUsed(t *testing.T) {
	c, _ := opened(t)
	ctx := t.Context()
	if _, err := c.Apply(ctx, by("1"), decode(t, keyed), ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	secret := func(spec string) []*spec.Object {
		return decode(t, "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: k}\nspec: "+spec)
	}
	for i, tt := range []struct{ spec, code string }{
		{"{keys: [a, c], derived: {d: 'x'}}", ""}, // the endpoint's key no longer needs b
		{"{keys: [a, b, c]}", "StillReferenced"},
		{"{keys: [a, b, c], derived: {d: 'x{{b}}'}, usableBy: [{kind: ModelEndpoint, name: other}]}", "NotAllowed"},
		{"{keys: [b], derived: {d: 'x{{b}}'}, usableBy: [{kind: ModelEndpoint, name: scripted}]}", ""},
	} {
		_, err := c.Apply(ctx, by(fmt.Sprint("s", i)), secret(tt.spec), ApplyOptions{})
		var e *Error
		if errors.As(err, &e) != (tt.code != "") || e != nil && (len(e.Fields) == 0 || e.Fields[0].Code != tt.code) {
			t.Errorf("%s: %v", tt.spec, err)
		}
	}
	if err := c.Delete(ctx, by("d"), spec.Key{Project: "default", Kind: "Secret", Name: "k"}, false); Code(err) != "StillReferenced" {
		t.Error(err)
	}
}

func TestSecretNotPinned(t *testing.T) {
	c, pool := opened(t)
	objs := example(t)
	for i, o := range objs {
		if o.Kind == "ModelEndpoint" {
			objs[i] = decode(t, keyed)[1]
		}
	}
	if _, err := c.Apply(t.Context(), by("1"), append(objs, decode(t, keyed)[0]), ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	run := decode(t, "apiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r}\nspec: {teamRef: solo, task: {input: {text: hi}}}")
	if _, err := c.Apply(t.Context(), by("2"), run, ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	var body string
	if err := pool.QueryRow(t.Context(), `SELECT body FROM snapshots`).Scan(&body); err != nil || !strings.Contains(body, "ModelEndpoint") || strings.Contains(body, "Secret") {
		t.Errorf("%s %v", body, err)
	}
}
