package control

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"specter/api"
	"specter/internal/spec"
)

// fleet has two projects: r1 works on a blocked task and r2 is paused in the
// first, and r3 has failed in the second.
func fleet(t *testing.T) (*Control, *pgxpool.Pool) {
	t.Helper()
	c, pool, j, ref := started(t, "")
	r, err := c.Reserve(ctx, ref, j.Conv, spec.Budget{Tokens: 70, Turns: 1})
	if err != nil || r.Over != nil {
		t.Fatalf("%+v, %v", r, err)
	}
	apply(t, c, "2", decode(t, runYAML("r2", "")))
	if err := c.PauseRun(ctx, by("pause"), runKey("r2")); err != nil {
		t.Fatal(err)
	}
	elsewhere := append(example(t), decode(t, runYAML("r3", ""))...)
	for _, o := range elsewhere {
		o.Metadata.Project = "second"
	}
	apply(t, c, "3", elsewhere)
	for _, sql := range []string{
		`UPDATE tasks SET phase = 'Blocked' WHERE run_uid = (SELECT uid FROM objects WHERE name = 'r1')`,
		`UPDATE tasks SET phase = 'Failed' WHERE run_uid = (SELECT uid FROM objects WHERE name = 'r3')`,
		`UPDATE agents SET state = 'Failed' WHERE run_uid = (SELECT uid FROM objects WHERE name = 'r3')`,
		`UPDATE runs SET phase = 'Failed', reason = 'x', ended_at = now() WHERE uid = (SELECT uid FROM objects WHERE name = 'r3')`,
	} {
		if _, err := pool.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	return c, pool
}

func runNames(t *testing.T, c *Control, f FleetFilter) (string, string) {
	t.Helper()
	all, next, err := c.Runs(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range all {
		names = append(names, r.Name)
	}
	return strings.Join(names, " "), next
}

func agentNames(t *testing.T, c *Control, f FleetFilter) (string, string) {
	t.Helper()
	all, next, err := c.Agents(ctx, f)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, a := range all {
		names = append(names, a.Address)
	}
	return strings.Join(names, " "), next
}

func TestFleet(t *testing.T) {
	c, _ := fleet(t)
	all, next, err := c.Runs(ctx, FleetFilter{})
	if err != nil || len(all) != 3 || next != "" {
		t.Fatalf("%+v, %q, %v", all, next, err)
	}
	r3, r2, r1 := all[0], all[1], all[2]
	if r1.Name != "r1" || r1.Team != "solo" || r1.Project != "default" || r1.Phase != "Running" || r1.EndedAt != nil ||
		r1.Tasks != (api.TaskCounts{Total: 1, Blocked: 1}) || r1.Agents.Total != 1 {
		t.Errorf("r1 %+v", r1)
	}
	if s := status(t, c, "r1"); r1.Used != s.Used || r1.Used.Tokens != 70 || r1.Budget != s.Budget {
		t.Errorf("used %+v, not %+v", r1.Used, s.Used)
	}
	if !r2.Paused || r2.Agents != (api.AgentCounts{Total: 1, Paused: 1}) || r2.Tasks != (api.TaskCounts{Total: 1}) {
		t.Errorf("r2 %+v", r2)
	}
	if r3.Project != "second" || r3.EndedAt == nil || r3.Reason != "x" || r3.Agents != (api.AgentCounts{Total: 1, Failed: 1}) || r3.Tasks != (api.TaskCounts{Total: 1, Ended: 1, Failed: 1}) {
		t.Errorf("r3 %+v", r3)
	}

	projects, err := c.Projects(ctx)
	if err != nil || len(projects) != 2 || projects[0].Name != "default" || projects[0].Runs["Running"] != 2 || projects[0].Used.Tokens != 70 ||
		projects[1].Name != "second" || projects[1].Runs["Failed"] != 1 || projects[1].ActiveAgents != 0 {
		t.Errorf("%+v, %v", projects, err)
	}

	agents, _, err := c.Agents(ctx, FleetFilter{Run: "r1"})
	if want := status(t, c, "r1").Agents[0]; err != nil || len(agents) != 1 || agents[0].Address != want.Address || agents[0].State != want.State || agents[0].Waiting != want.Waiting || agents[0].Task != "root" {
		t.Errorf("%+v, %v, want %+v", agents, err, want)
	}
}

func TestFleetPages(t *testing.T) {
	c, _ := fleet(t)
	var runs, agents []string
	for after, n := "", 0; ; n++ {
		name, next := runNames(t, c, FleetFilter{Limit: 1, After: after})
		runs = append(runs, name)
		if n == 0 {
			apply(t, c, "new", decode(t, runYAML("newer", "")))
		}
		if after = next; next == "" {
			break
		}
	}
	if !slices.Equal(runs, []string{"r3", "r2", "r1"}) {
		t.Errorf("runs %q", runs)
	}
	for after := ""; ; {
		name, next := agentNames(t, c, FleetFilter{Limit: 1, After: after})
		agents = append(agents, name)
		if after = next; next == "" {
			break
		}
	}
	if !slices.Equal(agents, []string{"newer/writer-0", "r1/writer-0", "r2/writer-0", "r3/writer-0"}) {
		t.Errorf("agents %q", agents)
	}
}

func TestFleetFilters(t *testing.T) {
	c, _ := fleet(t)
	r1 := status(t, c, "r1").UID
	for want, f := range map[string]FleetFilter{
		"r2 r1": {Project: "default"}, "r3": {Phase: "Failed"}, "r2": {Word: "R2"}, "r3 r2 r1": {Word: "sol"},
		"": {Phase: "Nonsense"}, "r1": {UIDs: []string{r1}},
	} {
		if got, _ := runNames(t, c, f); got != want {
			t.Errorf("runs %+v: %q, not %q", f, got, want)
		}
	}
	if got, _ := runNames(t, c, FleetFilter{UIDs: []string{}}); got != "" {
		t.Errorf("none wanted: %q", got)
	}
	if got, _ := runNames(t, c, FleetFilter{Word: "%"}); got != "" {
		t.Errorf("a percent sign is taken for a pattern: %q", got)
	}
	for want, f := range map[string]FleetFilter{
		"r3/writer-0": {Project: "second"}, "r2/writer-0": {State: "Paused"}, "r1/writer-0": {Run: "r1"}, "": {State: "Nonsense"},
	} {
		if got, _ := agentNames(t, c, f); got != want {
			t.Errorf("agents %+v: %q, not %q", f, got, want)
		}
	}
	for _, after := range []string{"?", "x", cursor(7)} {
		_, _, err := c.Runs(ctx, FleetFilter{After: after})
		wantCode(t, err, "InvalidRequest")
		_, _, err = c.Agents(ctx, FleetFilter{After: after})
		wantCode(t, err, "InvalidRequest")
	}
}

type counter struct{ n atomic.Int32 }

func (c *counter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	c.n.Add(1)
	return ctx
}
func (*counter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestFleetIsOneQuery(t *testing.T) {
	c, pool := fleet(t)
	for i := range 20 {
		apply(t, c, fmt.Sprint("more", i), decode(t, runYAML(fmt.Sprint("more", i), "")))
	}
	var seen counter
	conf := pool.Config()
	conf.ConnConfig.Tracer = &seen
	counted, err := pgxpool.NewWithConfig(ctx, conf)
	if err != nil {
		t.Fatal(err)
	}
	defer counted.Close()
	c = New(counted, t.TempDir())
	runNames(t, c, FleetFilter{})
	agentNames(t, c, FleetFilter{})
	c.Projects(ctx)
	if n := seen.n.Load(); n != 3 {
		t.Errorf("%d statements for three lists", n)
	}
}
