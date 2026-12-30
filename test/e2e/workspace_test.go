package e2e

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/db"
	"specter.dev/specter/internal/gitrepo"
)

const notes = "/v1/projects/default/workspaces/notes"

// sharedTeam is the shared team's file with another plan and access.
func sharedTeam(t *testing.T, plan string) string {
	t.Helper()
	b, err := os.ReadFile("../../internal/spec/testdata/shared-work.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Replace(string(b), "  entrypoint: lead\n", plan, 1)
}

func (d *daemon) items() []control.WorkItem {
	d.Helper()
	return fetch[list[control.WorkItem]](d, notes+"/work?run=r1").Items
}

func (d *daemon) results(agent string) (all []string) {
	d.Helper()
	for _, v := range d.transcripts(agent) {
		for _, m := range v.Turns {
			for _, r := range m.ToolResults {
				all = append(all, r.Error+" "+r.Text)
			}
		}
	}
	return all
}

// A19: one holder for each item, also when three claim at the same moment. What
// an agent that stopped had claimed is free once its task ends.
func TestNoDoubleWork(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	const ten = "[/1, /2, /3, /4, /5, /6, /7, /8, /9, /10]"
	d := specterd(t, data, write(t, data, `replies:
  - {delay: 500ms, toolCalls: [{name: work_claim, args: {names: `+ten+`}}]}
  - {pattern: '"yours":true', error: permanent}
  - {toolCalls: [{name: task_block, args: {reason: All of it is taken.}}]}
  - {toolCalls: [{name: work_claim, args: {names: `+ten+`}}]}
  - {pattern: '"yours":true', toolCalls: [{name: work_done, args: {items: [{name: /1, result: ok}, {name: /2, result: ok}, {name: /3, result: ok}, {name: /4, result: ok}, {name: /5, result: ok},
      {name: /6, result: ok}, {name: /7, result: ok}, {name: /8, result: ok}, {name: /9, result: ok}, {name: /10, result: ok}]}}]}
  - {toolCalls: [{name: task_complete, args: {text: Done.}}]}
`))
	defer d.stop()
	d.applyRun(sharedTeam(t, `  plan:
    - {name: one, assignee: reader, input: Share}
    - {name: two, assignee: reader, input: Share}
    - {name: three, assignee: reader, input: Share}
`), "shared")
	var stopped string
	var blocked []control.Task
	d.wait("one stopped and two blocked", func() bool {
		s := fetch[run](d, r1).Status
		stopped, blocked = "", nil
		for _, a := range s.Agents {
			if a.State == "Paused" {
				stopped = a.Address
			}
		}
		for _, k := range s.Tasks {
			if k.Phase == "Blocked" {
				blocked = append(blocked, k)
			}
		}
		return stopped != "" && len(blocked) == 2
	})
	holders := func() (n map[string]int) {
		n = map[string]int{}
		for _, i := range d.items() {
			n[i.State+" "+i.Holder]++
		}
		return n
	}
	if n := holders(); len(n) != 1 || n["claimed "+stopped] != 10 {
		t.Fatalf("holders: %v; %s stopped", n, stopped)
	}
	for _, k := range blocked {
		if got := d.results(strings.TrimPrefix(k.Agent, "r1/"))[0]; strings.Count(got, `"holder":"`+stopped+`"`) != 10 || strings.Contains(got, `"yours"`) {
			t.Errorf("%s was told %s", k.Agent, got)
		}
	}
	for _, k := range fetch[run](d, r1).Status.Tasks {
		if k.Agent == stopped {
			d.request("POST", r1+"/tasks/"+k.Name+"/cancel", "")
		}
	}
	if n := holders(); len(n) != 0 {
		t.Fatalf("after its task ended: %v", n)
	}
	for _, k := range blocked {
		d.request("POST", r1+"/tasks/"+k.Name+"/resume", `{"text": "Try again."}`)
		d.wait(k.Name+" done", func() bool { return succeeded(d, k.Name) })
		if n := holders(); len(n) != 1 || n["done "+blocked[0].Agent] != 10 {
			t.Fatalf("after %s: %v", k.Name, n)
		}
	}
}

func succeeded(d *daemon, task string) bool {
	d.Helper()
	for _, k := range fetch[run](d, r1).Status.Tasks {
		if k.Name == task {
			return k.Phase == "Succeeded"
		}
	}
	return false
}

// A20: who may only add records cannot set a guarded field, and who may change
// them can.
func TestGuardedFields(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	d := specterd(t, data, write(t, data, `replies:
  - {match: "/reader-0, an agent", toolCalls: [{name: workspace_append, args: {collection: findings, record: {claim: x, source: s, confirmed: true}}}, {name: workspace_append, args: {collection: findings, record: {claim: x, source: s}}}, {name: workspace_record_update, args: {id: r1, revision: 1, set: {confirmed: true}}}]}
  - {match: "/checker-0, an agent", toolCalls: [{name: workspace_record_update, args: {id: r1, revision: 1, set: {confirmed: true}}}]}
  - {toolCalls: [{name: task_complete, args: {text: Done.}}]}
`))
	defer d.stop()
	d.applyRun(sharedTeam(t, `  plan:
    - {name: read, assignee: reader, input: Read}
    - {name: check, assignee: checker, input: Check, dependsOn: [read]}
`), "shared")
	d.until(r1, `"phase":"Succeeded","budget"`)
	if got := d.results("reader-0"); !strings.HasPrefix(got[0], "FieldGuarded ") || !strings.Contains(got[1], `"id":"r1"`) || !strings.HasPrefix(got[2], "ToolDenied ") && !strings.HasPrefix(got[2], "Denied ") {
		t.Errorf("the reader was told %q", got)
	}
	all := fetch[list[control.StoredRecord]](d, notes+"/records?run=r1&collection=findings").Items
	if len(all) != 1 || all[0].Author != "r1/reader-0" || all[0].Editor != "r1/checker-0" || !strings.Contains(string(all[0].Data), `"confirmed":true`) {
		t.Errorf("records %+v", all)
	}
	denied := 0
	for _, e := range d.entries() {
		if e.Action == "tool.denied" {
			denied++
		}
	}
	if denied != 2 {
		t.Errorf("%d refusals are recorded", denied)
	}
}

// push sends the example's documents.
func (d *daemon) push() {
	d.Helper()
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	if err := w.AddFS(os.DirFS("../../examples/shared-work/files")); err != nil {
		d.Fatal(err)
	}
	w.Close()
	d.request("POST", notes+"/files", b.String())
}

// A crash at any moment of the shared work loses nothing, nothing happens twice,
// and Git agrees with PostgreSQL afterwards.
func TestWorkspaceKillAnywhere(t *testing.T) {
	t.Parallel()
	team, err := os.ReadFile("../../examples/shared-work/team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, 0))
	slots := make(chan struct{}, 4) // each has a PostgreSQL of its own
	for i := range 10 {
		moment := time.Duration(random.Int64N(int64(3500 * time.Millisecond)))
		t.Run(fmt.Sprintf("%d at %s", i, moment.Round(time.Millisecond)), func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			data := t.TempDir()
			const script = "../../examples/shared-work/script.yaml"
			d := specterd(t, data, script)
			d.apply(string(team))
			d.push()
			d.applyRun(string(team), "study")
			time.Sleep(moment)
			d.cmd.Process.Kill()
			d.cmd.Wait()
			d = specterd(t, data, script)
			d.wait("ended", func() bool {
				s := fetch[run](d, r1).Status
				for _, a := range s.Agents {
					if a.State == "Paused" || a.State == "Failed" {
						t.Fatalf("%s is %s: %s", a.Address, a.State, a.Reason)
					}
				}
				return s.Phase != "Running"
			})
			heads := d.checkShared()
			d.stop()
			checkGit(t, data, heads)
		})
	}
}

// checkShared returns the newest commit of each branch, as PostgreSQL has it.
func (d *daemon) checkShared() map[string]string {
	d.Helper()
	if s := fetch[run](d, r1).Status; s.Phase != "Succeeded" || len(s.Tasks) != 5 {
		d.Fatalf("status %+v", s)
	}
	sources := map[string]int{}
	records := fetch[list[control.StoredRecord]](d, notes+"/records?run=r1&collection=findings").Items
	for _, r := range records {
		var f struct {
			Source, Evidence string
			Confirmed        bool
		}
		json.Unmarshal(r.Data, &f)
		sources[f.Source]++
		if !f.Confirmed || r.Revision != 2 {
			d.Errorf("record %+v %s", r, r.Data)
		}
		sources[f.Evidence]++
	}
	artifacts := fetch[list[control.Artifact]](d, notes+"/artifacts?run=r1").Items
	for _, a := range artifacts {
		sources[a.ID]++
	}
	for name, n := range sources {
		if want := map[bool]int{true: 1, false: 2}[strings.HasPrefix(name, "/")]; n != want {
			d.Errorf("%s occurs %d times", name, n)
		}
	}
	items := d.items()
	for _, i := range items {
		if i.State != "done" {
			d.Errorf("item %+v", i)
		}
	}
	history := fetch[list[gitrepo.Entry]](d, notes+"/history?run=r1").Items
	main := fetch[list[gitrepo.Entry]](d, notes+"/history").Items
	if len(records) != 4 || len(artifacts) != 4 || len(items) != 4 || len(history) != 2 || len(main) != 1 || history[1].Commit != main[0].Commit {
		d.Fatalf("%d records, %d artifacts, %d items, commits %+v and %+v", len(records), len(artifacts), len(items), history, main)
	}
	return map[string]string{"run/r1": history[0].Commit, "main": main[0].Commit}
}

func checkGit(t *testing.T, data string, heads map[string]string) {
	t.Helper()
	repos, _ := filepath.Glob(filepath.Join(data, "repositories", "*"))
	if len(repos) != 1 {
		t.Fatalf("repositories: %v", repos)
	}
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", repos[0]}, args...)...).CombinedOutput()
		if err != nil {
			t.Errorf("git %v: %v %s", args, err, out)
		}
		return string(out)
	}
	got := map[string]string{}
	for line := range strings.Lines(git("for-each-ref", "--format=%(refname:lstrip=2) %(objectname)", "refs/heads")) {
		name, commit, _ := strings.Cut(strings.TrimSpace(line), " ")
		got[name] = commit
	}
	if fmt.Sprint(got) != fmt.Sprint(heads) {
		t.Errorf("Git has %v, and PostgreSQL %v", got, heads)
	}
	if out := git("fsck", "--strict", "--no-dangling"); strings.TrimSpace(out) != "" {
		t.Errorf("fsck: %s", out)
	}
}

// A data folder from before there were workspaces, with a run in progress.
func TestOldDataFolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	data := t.TempDir()
	const script = "../../examples/small-team/script.yaml"
	team, err := os.ReadFile("../../examples/small-team/team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d := specterd(t, data, script)
	d.applyRun(string(team), "notes")
	time.Sleep(time.Second)
	d.cmd.Process.Kill()
	d.cmd.Wait()

	url, stop, err := db.Embedded(ctx, filepath.Join(data, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DROP TABLE work_items, records, artifacts, commits, branches, workspaces, installation, secret_values, secret_versions;
		ALTER TABLE runs DROP COLUMN ended_at; ALTER TABLE agents DROP COLUMN message;
		ALTER TABLE conversations DROP COLUMN view_from, DROP COLUMN context_tokens, DROP COLUMN edits; DELETE FROM schema_migrations WHERE name >= '0005'`); err != nil {
		t.Fatal(err)
	}
	conn.Close(ctx)
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"database-id", "master-key", "blobs", "repositories"} {
		os.RemoveAll(filepath.Join(data, name))
	}

	d = specterd(t, data, script)
	defer d.stop()
	d.until(r1, `"phase":"Succeeded","budget"`)
	d.checkExample()
	shared, err := os.ReadFile("../../examples/shared-work/team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d.apply(string(shared))
	d.push()
	if got := d.request("GET", notes+"/file?path=sources/soil.md", ""); !strings.HasPrefix(got, "# Soil") {
		t.Errorf("got %s", got)
	}
}
