package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const rootTask = "root"

type Runner struct {
	spec  *Spec
	opts  Options
	model Model
	dir   string
	files string // folder of starting files, if any
	store *Store
	meter *meter

	mu     sync.Mutex
	used   Usage
	budget Budget
	log    *os.File
	start  time.Time
}

type Summary struct {
	Mode    string    `json:"mode"`
	Case    string    `json:"case"`
	Status  string    `json:"status"`
	Usage   Usage     `json:"usage"`
	Seconds float64   `json:"seconds"`
	Tasks   []outcome `json:"tasks"`
}

func (r *Runner) path(p string) string { return filepath.Join(r.dir, p) }

func (r *Runner) spend(u Usage) {
	r.mu.Lock()
	r.used.add(u)
	r.mu.Unlock()
	r.meter.add(u)
}

func (r *Runner) mayContinue(task Usage, b Budget) error {
	if err := r.meter.check(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case r.budget.Tokens > 0 && r.used.Tokens() >= r.budget.Tokens:
		return errors.New("BudgetExceeded: the run's token budget is used up")
	case b.Tokens > 0 && task.Tokens() >= b.Tokens:
		return errors.New("BudgetExceeded: the task's token budget is used up")
	case b.Turns > 0 && task.Calls >= b.Turns:
		return errors.New("BudgetExceeded: the task's turns are used up")
	}
	return nil
}

func (r *Runner) nearLimit(task Usage, b Budget) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	near := func(used, max int64) bool { return max > 0 && used*10 >= max*8 }
	return near(r.used.Tokens(), r.budget.Tokens) || near(task.Tokens(), b.Tokens) || near(int64(task.Calls), int64(b.Turns))
}

func (r *Runner) event(j job, kind string, data map[string]any) {
	data["time"], data["event"], data["agent"], data["task"] = time.Now().UTC().Format(time.RFC3339Nano), kind, j.agent, j.task
	b, err := json.Marshal(data)
	if err != nil {
		b, _ = json.Marshal(map[string]any{"event": kind, "agent": j.agent, "logError": err.Error()})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fmt.Fprintf(r.log, "%s\n", b)
	at := time.Since(r.start).Round(time.Second)
	switch kind {
	case "tool.called":
		mark := ""
		if data["error"] == true {
			mark = "  (error)"
		}
		fmt.Printf("%6s  %-14s %v%s\n", at, j.agent, data["tool"], mark)
	case "task.started":
		fmt.Printf("%6s  %-14s started %s\n", at, j.agent, j.task)
	case "task.finished":
		fmt.Printf("%6s  %-14s %v %s %v\n", at, j.agent, data["status"], j.task, data["error"])
	}
}

func (r *Runner) execute(ctx context.Context, mode, caseName, input string, params map[string]string) (sum Summary, err error) {
	t := r.spec.Teams[r.spec.Run.TeamRef]
	if mode == "team-nolog" { // the same team without a work log, to see what the log is worth
		t.Workspaces = append(t.Workspaces[:0:0], t.Workspaces...)
		for i, w := range t.Workspaces {
			t.Workspaces[i].Access = append([]Access{}, w.Access...)
			for k := range w.Access {
				t.Workspaces[i].Access[k].WorkLog = ""
			}
		}
		spec := *r.spec
		spec.Teams = map[string]Team{r.spec.Run.TeamRef: t}
		r.spec = &spec
	}
	if err = os.MkdirAll(r.dir, 0o755); err != nil {
		return sum, err
	}
	if r.log, err = os.Create(r.path("events.jsonl")); err != nil {
		return sum, err
	}
	defer r.log.Close()
	var ws Workspace
	if len(t.Workspaces) > 0 {
		ws = r.spec.Workspaces[t.Workspaces[0].WorkspaceRef]
	}
	if r.store, err = newStore(r.dir, ws); err != nil {
		return sum, err
	}
	if r.files != "" {
		if err = r.store.load(r.files); err != nil {
			return sum, err
		}
	}
	r.budget, r.start = r.spec.budget(), time.Now()

	all := map[string]string{}
	for _, p := range t.Parameters {
		if p.Default != "" {
			all[p.Name] = p.Default
		}
	}
	for _, m := range []map[string]string{r.spec.Run.Parameters, params} {
		for k, v := range m {
			all[k] = v
		}
	}
	if input == "" {
		input = r.spec.Run.Task.Input.Text
	}
	if input, err = expand(input, all, ""); err != nil {
		return sum, err
	}

	sum = Summary{Mode: mode, Case: caseName}
	if mode == "single" {
		sum.Tasks = []outcome{r.work(ctx, r.spec.single(ws, input))}
	} else if sum.Tasks, err = r.team(ctx, ws, input, all); err != nil {
		return sum, err
	}
	sum.Status = "Succeeded"
	for _, o := range sum.Tasks {
		if o.Status != "Succeeded" {
			sum.Status = "Failed"
		}
	}
	sum.Usage, sum.Seconds = r.used, time.Since(r.start).Seconds()
	return sum, errors.Join(r.store.save(), writeJSON(r.path("summary.json"), sum))
}

func (s *Spec) budget() Budget {
	if s.Run.Budget.Tokens > 0 {
		return s.Run.Budget
	}
	return s.Teams[s.Run.TeamRef].RunBudget
}

func (s *Spec) role(t Team, member string) Role {
	for _, m := range t.Members {
		if m.Name == member {
			return s.Roles[m.RoleRef]
		}
	}
	return Role{}
}

func (s *Spec) job(t Team, ws Workspace, member, task, input string) job {
	role := s.role(t, member)
	j := job{task: task, agent: member + "-0", input: input, model: role.Model.Name, effort: role.Model.Effort,
		budget: role.Budget, access: t.access(member), servers: map[string][]string{}}
	for _, tl := range role.Tools {
		j.servers[tl.ServerRef] = append(j.servers[tl.ServerRef], tl.Allow...)
	}
	j.system = strings.Join([]string{preamble(j.agent, task, ws, j.access), s.rules(role.RuleSets), role.Prompt.Text}, "\n")
	return j
}

func (s *Spec) rules(names []string) string {
	var b strings.Builder
	for _, n := range names {
		b.WriteString(s.Rules[n].Text + "\n")
	}
	return b.String()
}

// single builds the baseline from any team: one agent with every role's
// instructions, tools and access, and the whole run's budget. Splitting up the
// work is then the only thing that differs.
func (s *Spec) single(ws Workspace, input string) job {
	t := s.Teams[s.Run.TeamRef]
	lead := t.Entrypoint
	if lead == "" {
		lead = t.Plan[len(t.Plan)-1].Assignee
	}
	members, ruleNames, seen := []string{}, []string{}, map[string]bool{}
	var duties strings.Builder
	order := []string{}
	for _, p := range t.Plan {
		order = append(order, p.Assignee)
	}
	order = append(order, lead)
	for _, m := range t.Members {
		order = append(order, m.Name)
	}
	j := job{task: rootTask, agent: "solo-0", input: input, servers: map[string][]string{}}
	have := map[string]bool{}
	for _, m := range order {
		if seen[m] {
			continue
		}
		seen[m] = true
		members = append(members, m)
		role := s.role(t, m)
		fmt.Fprintf(&duties, "\n## Part %d: %s\n%s\n", len(members), role.Description, role.Prompt.Text)
		for _, rs := range role.RuleSets {
			if !have["rule/"+rs] {
				have["rule/"+rs] = true
				ruleNames = append(ruleNames, rs)
			}
		}
		for _, tl := range role.Tools {
			for _, a := range tl.Allow {
				if k := tl.ServerRef + "/" + a; !have[k] {
					have[k] = true
					j.servers[tl.ServerRef] = append(j.servers[tl.ServerRef], a)
				}
			}
		}
	}
	r := s.role(t, lead)
	j.model, j.effort, j.access = r.Model.Name, r.Model.Effort, t.access(members...)
	j.access.WorkLog = "" // nobody to share it with
	j.system = strings.Join([]string{preamble(j.agent, rootTask, ws, j.access), s.rules(ruleNames),
		"You do the whole job yourself. It has these parts, usually done in this order. Where a part mentions other people, that is you.", duties.String()}, "\n")
	return j
}

func (r *Runner) team(ctx context.Context, ws Workspace, input string, params map[string]string) ([]outcome, error) {
	t := r.spec.Teams[r.spec.Run.TeamRef]
	type slot struct {
		done chan struct{}
		out  outcome
	}
	slots, order := map[string]*slot{}, []*slot{}
	inputs := make([]string, len(t.Plan))
	for i, p := range t.Plan {
		var err error
		if inputs[i], err = expand(p.Input, params, input); err != nil {
			return nil, fmt.Errorf("plan task %s: %w", p.Name, err)
		}
		slots[p.Name] = &slot{done: make(chan struct{})}
		order = append(order, slots[p.Name])
	}
	// One agent works on one task at a time.
	busy := map[string]*sync.Mutex{}
	for _, m := range t.Members {
		busy[m.Name] = &sync.Mutex{}
	}
	start := func(s *slot, name, member, in string, deps []string) {
		defer close(s.done)
		for _, d := range deps {
			<-slots[d].done
			o := slots[d].out
			if o.Status != "Succeeded" {
				s.out = outcome{Task: name, Agent: member + "-0", Status: "Failed", Error: "dependency " + d + " failed"}
				return
			}
			in += fmt.Sprintf("\n\nResult of %s, from %s:\n%s", d, o.Agent, o.Result)
		}
		busy[member].Lock()
		defer busy[member].Unlock()
		s.out = r.work(ctx, r.spec.job(t, ws, member, name, in))
	}
	names := []string{}
	for i, p := range t.Plan {
		names = append(names, p.Name)
		go start(slots[p.Name], p.Name, p.Assignee, inputs[i], p.DependsOn)
	}
	if t.Entrypoint != "" {
		root := &slot{done: make(chan struct{})}
		order = append(order, root)
		go start(root, rootTask, t.Entrypoint, input, names)
	}
	outs := []outcome{}
	for _, s := range order {
		<-s.done
		outs = append(outs, s.out)
	}
	return outs, nil
}

func sortedKeys[V any](m map[string]V) []string {
	k := make([]string, 0, len(m))
	for n := range m {
		k = append(k, n)
	}
	sort.Strings(k)
	return k
}
