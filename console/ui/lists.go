package ui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"specter/api"
	"specter/client"
)

func newRuns() *table {
	return &table{
		title:   "Runs",
		columns: []column{{title: "RUN"}, {title: "PROJECT", auto: true}, {title: "PHASE", toned: true}, {title: "TASKS", right: true, extra: true}, {title: "TOKENS", right: true, extra: true}, {title: "AGE", right: true, extra: true, age: true}},
		empty:   "No runs yet. Start one with :run TEAM \"request\"",
		nothing: func(u *ui) string {
			if u.project != "" && u.project != "default" && !u.known(u.project) {
				return "Nothing is in a project " + line(u.project) + ". :project shows all projects."
			}
			return ""
		},
		local: func(u *ui) (rows []row) {
			for _, r := range u.state.list(u.project) {
				at := target{project: r.Project, run: r.Name}
				rows = append(rows, row{id: r.UID, about: at, age: r.CreatedAt,
					cells:  []string{line(r.Name), line(r.Project), phase(r), fmt.Sprintf("%d/%d", r.Tasks.Ended, r.Tasks.Total), count(r.Used.Tokens)},
					detail: func(width int) []string { return aboutRun(u, r, width) },
					enter:  func(u *ui) tea.Cmd { return u.push(newRun(at)) }})
			}
			return rows
		},
	}
}

// over reports whether a run or task has ended.
func over(phase string) bool {
	return phase == "Succeeded" || phase == "Failed" || phase == "Cancelled"
}

// phase says how a run is in a few words.
func phase(r api.RunSummary) string {
	s := line(r.Phase)
	switch {
	case r.Paused && !over(r.Phase): // a run that was paused stays marked when it ends
		s = "Paused"
	case r.Reason != "":
		s += ": " + line(r.Reason)
	}
	if r.Tasks.Blocked > 0 {
		s += fmt.Sprintf(", %d blocked", r.Tasks.Blocked)
	}
	return s
}

// some leaves out what there is none of.
func some(counts ...any) string {
	var all []string
	for i := 0; i+1 < len(counts); i += 2 {
		if n := counts[i].(int); n > 0 {
			all = append(all, fmt.Sprint(n, " ", counts[i+1]))
		}
	}
	return strings.Join(all, ", ")
}

func spent(used, limit int64) string {
	if limit > 0 {
		return count(used) + " of " + count(limit)
	}
	return count(used)
}

func aboutRun(u *ui, r api.RunSummary, width int) []string {
	took := u.now().Sub(r.CreatedAt)
	if r.EndedAt != nil {
		took = r.EndedAt.Sub(r.CreatedAt)
	}
	worked := ""
	if t := time.Duration(r.Used.ActiveTime); t > 0 || r.Budget.ActiveTime > 0 {
		if worked = short(t); r.Budget.ActiveTime > 0 {
			worked += " of " + r.Budget.ActiveTime.String()
		}
	}
	return append([]string{bold.Render(line(r.Name)), tone(strings.Trim(strings.Fields(phase(r) + " ?")[0], ":,")).Render(phase(r)), ""}, facts(width,
		"team", r.Team,
		"project", r.Project,
		"tasks", fmt.Sprintf("%d of %d ended", r.Tasks.Ended, r.Tasks.Total),
		"", some(r.Tasks.Blocked, "blocked", r.Tasks.Failed, "failed"),
		"agents", plural(r.Agents.Total, "agent"),
		"", some(r.Agents.Active, "active", r.Agents.Paused, "paused", r.Agents.Failed, "failed"),
		"tokens", spent(r.Used.Tokens, r.Budget.Tokens),
		"cached", spent(r.Used.CachedTokens, r.Budget.CachedTokens),
		"turns", spent(r.Used.Turns, r.Budget.Turns),
		"working", worked,
		"started", r.CreatedAt.Local().Format(time.DateTime),
		"took", short(took))...)
}

func newProjects() *table {
	return &table{
		title:   "Projects",
		columns: []column{{title: "PROJECT"}, {title: "RUNNING", right: true}, {title: "SUCCEEDED", right: true, extra: true}, {title: "FAILED", right: true}, {title: "AGENTS ACTIVE", right: true, extra: true}, {title: "TOKENS", right: true, extra: true}},
		empty:   "No projects yet. Applying the first object makes one.",
		live:    true,
	}
}

func projects(u *ui) *table {
	t := newProjects()
	t.load = func(ctx context.Context, _ string) (rows []row, _ string, err error) {
		all, err := u.client.ListProjects(ctx)
		for _, p := range all {
			rows = append(rows, row{id: p.Name, about: target{project: p.Name},
				cells: []string{line(p.Name), fmt.Sprint(p.Runs["Running"]), fmt.Sprint(p.Runs["Succeeded"]), fmt.Sprint(p.Runs["Failed"]), fmt.Sprint(p.ActiveAgents), count(p.Used.Tokens)},
				enter: func(u *ui) tea.Cmd {
					u.project = p.Name
					return u.home(nil)
				}})
		}
		return rows, "", err
	}
	return t
}

// agents lists the agents of a run, or of all runs in the chosen project.
func agents(u *ui, project, run string) *table {
	t := &table{
		title:   "Agents",
		columns: []column{{title: "AGENT"}, {title: "RUN", auto: true}, {title: "PROJECT", auto: true}, {title: "STATE", toned: true}, {title: "TASK"}},
		empty:   "No agents here. They come with a run.",
		live:    true,
	}
	if run != "" {
		t.title += " of " + line(run)
	}
	t.load = func(ctx context.Context, after string) (rows []row, next string, err error) {
		p, err := u.client.ListAllAgents(ctx, client.AgentFilter{Project: project, Run: run, After: after, Limit: pageSize})
		if err != nil {
			return nil, "", err
		}
		for _, a := range p.Items {
			at := target{project: a.Project, run: a.Run, agent: bare(a.Address)}
			rows = append(rows, row{id: a.Project + "/" + a.Address, about: at,
				cells: []string{line(at.agent), line(a.Run), line(a.Project), withReason(a.State, a.Reason), line(a.Task)},
				detail: func(width int) []string {
					return append([]string{bold.Render(line(a.Address)), tone(a.State).Render(withReason(a.State, a.Reason)), ""},
						facts(width, "project", a.Project, "task", a.Task, "waiting", yes(a.Waiting, "for others"), "why", a.Message)...)
				},
				enter: func(u *ui) tea.Cmd { return u.push(newTranscript(at)) }})
		}
		return rows, p.Next, nil
	}
	return t
}

// bare is an agent's address without its run.
func bare(address string) string { return address[strings.LastIndexByte(address, '/')+1:] }

func withReason(state, reason string) string {
	if reason != "" {
		return line(state) + ": " + line(reason)
	}
	return line(state)
}

func yes(v bool, s string) string {
	if v {
		return s
	}
	return ""
}

func usage() *table {
	return &table{
		title:   "Usage",
		columns: []column{{title: "RUN"}, {title: "PROJECT", auto: true}, {title: "TOKENS", right: true, extra: true}, {title: "LIMIT", right: true}, {title: "CACHED", right: true, extra: true}, {title: "TURNS", right: true, extra: true}, {title: "WORKING", right: true, extra: true}, {title: "PHASE", toned: true}},
		empty:   "No runs yet, so nothing was used.",
		local: func(u *ui) (rows []row) {
			all := u.state.list(u.project)
			slices.SortStableFunc(all, func(a, b api.RunSummary) int { return cmp.Compare(b.Used.Tokens, a.Used.Tokens) })
			for _, r := range all {
				limit := "none"
				if r.Budget.Tokens > 0 {
					limit = count(r.Budget.Tokens)
				}
				at := target{project: r.Project, run: r.Name}
				rows = append(rows, row{id: r.UID, about: at,
					cells:  []string{line(r.Name), line(r.Project), count(r.Used.Tokens), limit, count(r.Used.CachedTokens), count(r.Used.Turns), short(time.Duration(r.Used.ActiveTime)), phase(r)},
					detail: func(width int) []string { return aboutRun(u, r, width) },
					enter:  func(u *ui) tea.Cmd { return u.push(newRun(at)) }})
			}
			return rows
		},
	}
}
