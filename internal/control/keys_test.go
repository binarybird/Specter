package control

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/db/dbtest"
	"specter/internal/spec"
)

var keyK = spec.Key{Project: "default", Kind: "Secret", Name: "k"}

// keyless applies the one-agent team with an endpoint that needs the key d,
// which is built from b, and a run.
func keyless(t *testing.T, runExtra string) (*Control, *pgxpool.Pool) {
	t.Helper()
	c, pool := opened(t)
	objs := example(t)
	for i, o := range objs {
		if o.Kind == "ModelEndpoint" {
			objs[i] = decode(t, keyed)[1]
		}
	}
	apply(t, c, "defs", append(objs, decode(t, keyed)[0]))
	apply(t, c, "run", decode(t, runYAML("r1", runExtra)))
	return c, pool
}

func setKey(t *testing.T, c *Control, key, value string) {
	t.Helper()
	if err := c.SetSecret(ctx, by(fmt.Sprint("key", key, sent.Add(1))), keyK, key, []byte(value), false); err != nil {
		t.Fatal(err)
	}
}

// begun starts the run's only agent.
func begun(t *testing.T, c *Control) AgentRef {
	t.Helper()
	a, err := c.StartAgent(ctx, only(t, c).AgentUID)
	if err != nil {
		t.Fatal(err)
	}
	return AgentRef{a.AgentUID, a.Epoch}
}

func TestRunWaitsForKey(t *testing.T) {
	c, _ := keyless(t, "")
	s := status(t, c, "r1")
	if s.Phase != "Pending" || s.Reason != "SecretNotSet: k.b" || root(s).Phase != "Queued" || len(assignments(t, c)) != 0 {
		t.Errorf("%+v", s)
	}
	changed := c.Changed()
	setKey(t, c, "a", "another value") // not the one it needs
	select {
	case <-changed:
	default:
		t.Error("nobody is told of the value")
	}
	tick(t, c)
	if s := status(t, c, "r1"); s.Phase != "Pending" {
		t.Errorf("%+v", s.RunState)
	}
	apply(t, c, "template", decode(t, strings.Replace(strings.Split(keyed, "---")[0], "x{{b}}", "{{b}}{{c}}", 1)))
	tick(t, c)
	if s := status(t, c, "r1"); s.Phase != "Pending" || s.Reason != "SecretNotSet: k.b, k.c" {
		t.Errorf("%+v", s.RunState)
	}
	setKey(t, c, "c", "one of two values")
	tick(t, c)
	if s := status(t, c, "r1"); s.Phase != "Pending" || s.Reason != "SecretNotSet: k.b" {
		t.Errorf("%+v", s.RunState)
	}
	setKey(t, c, "b", "the right value")
	tick(t, c)
	if s := status(t, c, "r1"); s.Phase != "Running" || s.Reason != "" || root(s).Phase != "Running" {
		t.Errorf("%+v", s)
	}
	only(t, c)
}

func TestWaitingRun(t *testing.T) {
	c, _ := keyless(t, ", deadline: 1h")
	r1 := runKey("r1")
	if err := c.PauseRun(ctx, by("pause"), r1); err != nil {
		t.Fatal(err)
	}
	if err := c.ResumeRun(ctx, by("resume"), r1); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Pending" || s.Paused {
		t.Errorf("%+v", s.RunState)
	}
	if err := c.CancelRun(ctx, by("cancel"), r1); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Cancelled" || s.Reason != "" {
		t.Errorf("%+v", s.RunState)
	}
	apply(t, c, "second", decode(t, runYAML("r2", ", deadline: 1h")))
	runs, err := c.ActiveRuns(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("%v %v", runs, err)
	}
	if err := c.Reconcile(ctx, runs[0], time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r2"); s.Phase != "Failed" || s.Reason != "DeadlineExceeded" {
		t.Errorf("%+v", s.RunState)
	}
}

func TestFetchKey(t *testing.T) {
	c, pool := keyless(t, "")
	setKey(t, c, "b", "first value")
	tick(t, c)
	ref := begun(t, c)
	v := work(t, c, ref).Conversations[0].UID
	fetch := func(want string) int64 {
		t.Helper()
		k, version, err := c.FetchKey(ctx, ref)
		if err != nil || k.Value() != want {
			t.Fatalf("%q %v", k.Value(), err)
		}
		r, err := c.Reserve(ctx, ref, v, spec.Budget{Turns: 1})
		if err != nil || r.KeyVersion != version {
			t.Errorf("version %d, and %d at the call: %v", version, r.KeyVersion, err)
		}
		return version
	}
	one := fetch("xfirst value")
	setKey(t, c, "b", "second value")
	two := fetch("xsecond value")
	apply(t, c, "template", decode(t, strings.Replace(strings.Split(keyed, "---")[0], "x{{b}}", "y{{b}}", 1)))
	if three := fetch("ysecond value"); one >= two || two >= three {
		t.Error(one, two, three)
	}
	n, last := countOf(t, pool, "secret.fetched")
	if n != 3 || last.Outcome != "succeeded" || last.Details["key"] != "d" || last.Details["purpose"] != "model" || last.Actor.Kind != "host" || last.Target.Name != "k" || last.Context.Run != "r1" {
		t.Errorf("%d entries, %+v", n, last)
	}

	// An old start of the agent gets nothing.
	if k, _, err := c.FetchKey(ctx, AgentRef{ref.UID, ref.Epoch - 1}); Code(err) != "StaleEpoch" || k.Value() != "" {
		t.Errorf("%v %v", k.Value(), err)
	}
	if n, _ := countOf(t, pool, "secret.fetched"); n != 3 {
		t.Error("a stale start is recorded as a fetch")
	}
	repair := dbtest.BreakAudit(t, pool)
	if k, _, err := c.FetchKey(ctx, ref); Code(err) != "AuditUnavailable" || k.Value() != "" {
		t.Errorf("%v %v", k.Value(), err)
	}
	repair()
}

func TestFetchRefused(t *testing.T) {
	c, pool := keyless(t, "")
	setKey(t, c, "b", "a value here")
	tick(t, c)
	ref := begun(t, c)
	secret := func(n, text string) {
		t.Helper()
		if _, err := c.Apply(ctx, by(n), decode(t, "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: k}\nspec: "+text), ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(code, says string) {
		t.Helper()
		k, _, err := c.FetchKey(ctx, ref)
		if Code(err) != code || k.Value() != "" || !strings.Contains(err.Error(), says) || strings.Contains(err.Error(), "a value here") {
			t.Errorf("%q %v", k.Value(), err)
		}
		if _, last := countOf(t, pool, "secret.fetched"); last.Outcome != "denied" || last.Reason == nil || last.Reason.Code != code {
			t.Errorf("%+v", last)
		}
	}
	// The run is pinned to an endpoint that has since given up the secret.
	apply(t, c, "endpoint", decode(t, strings.Replace(strings.Split(keyed, "---\n")[1], "  auth: {secretRef: {name: k, key: d}}\n", "", 1)))
	if err := c.Delete(ctx, by("delete"), keyK, false); Code(err) != "StillReferenced" || !strings.Contains(err.Error(), "r1") {
		t.Errorf("deleted what a run uses: %v", err)
	}
	secret("1", "{keys: [a, b, c], derived: {d: 'x{{b}}'}, usableBy: [{kind: ModelEndpoint, name: other}]}")
	refused("SecretNotAllowed", "usableBy")
	secret("2", "{keys: [a, b, c], derived: {d: 'x{{a}}'}}")
	refused("SecretNotSet", "k.a")
	secret("3", "{keys: [a, b, c]}")
	refused("SecretNotSet", "k.d")
	secret("4", `{keys: [a, b, c], derived: {d: "x\n{{b}}"}}`)
	refused("SecretInvalid", "k.d")
	if err := c.CancelRun(ctx, by("cancel"), runKey("r1")); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, by("delete again"), keyK, false); err != nil {
		t.Error(err)
	}
}

func TestNoKeyNeeded(t *testing.T) {
	c, pool, _, ref := started(t, "")
	if k, version, err := c.FetchKey(ctx, ref); err != nil || k.Value() != "" || version != 0 {
		t.Errorf("%v %d %v", k.Value(), version, err)
	}
	if n, _ := countOf(t, pool, "secret.fetched"); n != 0 {
		t.Error(n)
	}
}
