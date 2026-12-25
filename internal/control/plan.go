package control

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
	"specter.dev/specter/internal/spec"
)

// planTasks stores the tasks that a run starts with: the entrypoint's, and
// those of the team's plan, with their templates filled in.
func (w *write) planTasks(ctx context.Context, run Run, r *spec.TeamRun, team spec.Team) error {
	now := time.Now()
	params := team.ParameterValues(r.Parameters)
	text, err := spec.Fill(r.Task.Input.Text, params, nil)
	if err != nil {
		return err
	}
	input := Input{Text: text, Data: r.Task.Input.Data}
	uids := map[string]string{}
	var all []string
	for _, p := range team.Plan {
		uids[p.Name] = uuid.NewString()
		all = append(all, uids[p.Name])
	}
	root := ""
	if team.Entrypoint != "" {
		root = uuid.NewString()
		// It contains the planned tasks, starts after them, and has their results.
		if err := w.createTask(ctx, run, newTask{uid: root, name: spec.RootTask, member: team.Entrypoint, input: input, dependsOn: all,
			schema: r.Task.ResultSchema, deadline: now.Add(time.Duration(r.Task.Deadline))}); err != nil {
			return err
		}
	}
	whole := strings.TrimSpace(text + "\n" + string(input.Data))
	for _, p := range team.Plan {
		filled, err := spec.Fill(p.Input, params, &whole)
		if err != nil {
			return err
		}
		t := newTask{uid: uids[p.Name], name: p.Name, member: p.Assignee, parent: root, input: Input{Text: filled}, schema: p.ResultSchema,
			runAnyway: p.OnDependencyFailure == "run", review: p.Review, budget: p.Budget, deadline: now.Add(time.Duration(p.Deadline))}
		if p.Deadline == 0 {
			t.deadline = now.Add(time.Duration(r.Task.Deadline))
		}
		for _, d := range p.DependsOn {
			t.dependsOn = append(t.dependsOn, uids[d])
		}
		if err := w.createTask(ctx, run, t); err != nil {
			return err
		}
	}
	return nil
}

// planResult is the result of a run without an entrypoint: that of the
// top-level tasks which no other one depends on.
func planResult(top []Task) (*Result, error) {
	needed := map[string]bool{}
	for _, t := range top {
		for _, d := range t.DependsOn {
			needed[d] = true
		}
	}
	var final []Task
	for _, t := range top {
		if !needed[t.Name] {
			final = append(final, t)
		}
	}
	if len(final) == 1 {
		return final[0].Result, nil
	}
	var texts []string
	data := map[string]json.RawMessage{}
	for _, t := range final {
		if t.Result == nil {
			continue
		}
		texts = append(texts, "## "+t.Name+"\n\n"+strings.TrimSpace(t.Result.Text))
		if t.Result.Data != nil {
			data[t.Name] = t.Result.Data
		}
	}
	r := &Result{Text: strings.Join(texts, "\n\n")}
	if len(data) == 0 {
		return r, nil
	}
	b, err := json.Marshal(data)
	r.Data = b
	return r, err
}
