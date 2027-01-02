package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"specter/api"
	"specter/client"
)

// runScreen is one run with all its parts, as they change.
type runScreen struct {
	*table
	at   target
	feed *feed[api.RunEvent]
	run  *api.Run
	gone bool
}

func newRun(at target) *runScreen {
	s := &runScreen{at: at}
	s.table = &table{title: line(at.run), columns: []column{{title: "NAME"}, {title: "STATE", toned: true}, {title: "ABOUT"}}, banner: s.about}
	return s
}

func (s *runScreen) open(u *ui) tea.Cmd {
	p := u.client.Project(s.at.project)
	s.feed = follow(u.ctx, func(ctx context.Context, o client.WatchOptions, fn func(api.RunEvent) error) error {
		return p.WatchRun(ctx, s.at.run, o, fn)
	})
	return s.feed.next()
}

func (s *runScreen) close() { s.feed.close() }

func (s *runScreen) lost() (error, time.Time) { return s.feed.lost, s.feed.since }

func (s *runScreen) hints() string { return s.table.hints() + " · @ message" }

// target is the run itself if no part of it is selected.
func (s *runScreen) target() target {
	if t := s.table.target(); t.run != "" {
		return t
	}
	return s.at
}

func (s *runScreen) update(u *ui, m tea.Msg) tea.Cmd {
	f, ok := m.(fed[api.RunEvent])
	if !ok || f.from != s.feed {
		return nil
	}
	s.feed.take(f.news, u.now(), func(e api.RunEvent) {
		switch {
		case e.Type == api.EventDeleted:
			s.gone = true
		case e.Run != nil:
			s.run, s.gone = e.Run, false
		}
	})
	if s.run != nil {
		s.set(s.parts())
	}
	return s.feed.next()
}

func (s *runScreen) about(u *ui, width int) (lines []string) {
	if s.gone {
		lines = append(lines, red.Render("This run was deleted."))
	}
	if s.feed.end != nil {
		lines = append(lines, red.Render(fit(line(s.feed.end.Error()), width)))
	}
	if s.run == nil {
		return lines
	}
	st := s.run.Status
	state := withReason(st.Phase, st.Reason)
	if st.Paused {
		state = "Paused"
	}
	ended := 0
	for _, t := range st.Tasks {
		if t.Phase == "Succeeded" || t.Phase == "Failed" || t.Phase == "Cancelled" {
			ended++
		}
	}
	var spec struct {
		TeamRef string `json:"teamRef"`
	}
	json.Unmarshal(s.run.Spec, &spec) // without it, no team is shown
	facts := []string{"team " + line(spec.TeamRef), fmt.Sprintf("%d/%d tasks", ended, len(st.Tasks)), spent(st.Used.Tokens, st.Budget.Tokens) + " tokens", "started " + short(u.now().Sub(s.run.Metadata.CreatedAt)) + " ago"}
	return append(lines, fit(" "+tone(strings.Trim(strings.Fields(state + " ?")[0], ":")).Render(state)+faint.Render(" · "+strings.Join(facts, " · ")), width), "")
}

// parts are the rows: tasks, agents, escalations and the result.
func (s *runScreen) parts() (rows []row) {
	st := s.run.Status
	heading := func(name string) { rows = append(rows, row{id: name, cells: []string{name}, head: true}) }

	depth, working := map[string]int{}, map[string][]string{}
	if len(st.Tasks) > 0 {
		heading("TASKS")
	}
	for _, t := range st.Tasks {
		if t.Parent != "" {
			depth[t.Name] = depth[t.Parent] + 1
		}
		if t.Phase == "Running" || t.Phase == "InReview" {
			working[t.Agent] = append(working[t.Agent], line(t.Name))
		}
		about := line(bare(t.Agent))
		if about == "" {
			about = line(t.Member)
		}
		if why := line(t.Why()); why != "" {
			about += ": " + why
		}
		at := target{project: s.at.project, run: s.at.run, task: t.Name}
		rows = append(rows, row{id: "task " + t.UID, about: at,
			cells:  []string{strings.Repeat("  ", min(depth[t.Name], 8)) + line(t.Name), line(t.Phase), about},
			detail: func(width int) []string { return aboutTask(t, width) },
			enter: func(u *ui) tea.Cmd {
				return u.push(&reader{title: "task " + line(t.Name), about: at, body: func(width int) []string { return aboutTask(s.task(t), width) }})
			}})
	}
	if len(st.Agents) > 0 {
		heading("AGENTS")
	}
	for _, a := range st.Agents {
		about := strings.Join(working[a.Address], ", ")
		switch {
		case a.Message != "":
			about = line(a.Message)
		case a.Waiting:
			about = strings.TrimPrefix(about+", waits for subtasks", ", ")
		}
		at := target{project: s.at.project, run: s.at.run, agent: bare(a.Address)}
		rows = append(rows, row{id: "agent " + a.UID, about: at,
			cells:  []string{line(at.agent), withReason(a.State, a.Reason), about},
			detail: func(width int) []string { return aboutAgent(st, a, working[a.Address], width) },
			enter:  func(u *ui) tea.Cmd { return u.push(newTranscript(at)) }})
	}
	var spaces []string
	sums := map[string]*api.Activity{}
	for _, w := range st.Activity {
		if sums[w.Workspace] == nil {
			sums[w.Workspace] = &api.Activity{}
			spaces = append(spaces, w.Workspace)
		}
		s := sums[w.Workspace]
		s.Commits += w.Commits
		s.Records += w.Records
		s.Artifacts += w.Artifacts
		s.Claimed += w.Claimed
		s.Done += w.Done
	}
	if slices.Sort(spaces); len(spaces) > 0 {
		heading("WORKSPACES")
	}
	for _, name := range spaces {
		rows = append(rows, row{id: "workspace " + name, about: s.at, cells: []string{line(name), "", did(*sums[name])},
			enter: func(u *ui) tea.Cmd { return u.push(workspace(u, s.at, name)) }})
	}
	if len(st.Escalations) > 0 {
		heading("ESCALATIONS")
	}
	for i, e := range st.Escalations {
		told := "nobody was told"
		if e.Told != "" {
			told = bare(e.Told) + " was told"
		}
		rows = append(rows, row{id: fmt.Sprint("escalation ", e.At.UnixNano(), i), about: target{project: s.at.project, run: s.at.run, agent: bare(e.Agent)},
			cells: []string{line(bare(e.Agent)), line(e.Code), line(plural(e.Failures, "failure") + ", " + told)},
			detail: func(width int) []string {
				return append([]string{bold.Render("Escalation"), ""}, facts(width, "agent", bare(e.Agent), "told", bare(e.Told), "about", e.Class, "code", e.Code,
					"failures", fmt.Sprint(e.Failures), "paused", yes(e.Paused, "yes"), "at", e.At.Local().Format(time.DateTime))...)
			}})
	}
	if r := st.Result; r != nil {
		heading("RESULT")
		text := result(r)
		rows = append(rows, row{id: "result", about: s.at, cells: []string{"result", "", line(text)},
			detail: func(width int) []string { return wrap(clean(text), width) },
			enter: func(u *ui) tea.Cmd {
				return u.push(&reader{title: "result", about: s.at, body: func(width int) []string { return wrap(clean(text), width) }})
			}})
	}
	return rows
}

// did says what was done in a workspace.
func did(w api.Activity) string {
	var all []string
	for _, c := range []struct {
		n    int
		what string
	}{{w.Commits, "commit"}, {w.Records, "record"}, {w.Artifacts, "artifact"}} {
		if c.n > 0 {
			all = append(all, plural(c.n, c.what))
		}
	}
	if s := some(w.Confirmations, "confirmed", w.Claimed, "claimed", w.Done, "done"); s != "" {
		all = append(all, s)
	}
	return strings.Join(all, ", ")
}

// task is how a task is by now.
func (s *runScreen) task(t api.Task) api.Task {
	for _, now := range s.run.Status.Tasks {
		if now.UID == t.UID {
			return now
		}
	}
	return t
}

func result(r *api.Result) string {
	if r == nil {
		return ""
	}
	return strings.TrimSpace(r.Text + "\n" + pretty(r.Data))
}

// pretty indents JSON, if it is that.
func pretty(b json.RawMessage) string {
	if len(b) == 0 || string(b) == "null" {
		return ""
	}
	var v any
	if json.Unmarshal(b, &v) != nil {
		return string(b)
	}
	s, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return string(b)
	}
	return string(s)
}

func aboutTask(t api.Task, width int) []string {
	until, review := "", ""
	if !t.Deadline.IsZero() {
		until = t.Deadline.Local().Format(time.DateTime)
	}
	if t.Review != nil {
		review = fmt.Sprintf("by %s, round %d of %d", t.Review.By, t.Round, t.Review.MaxRounds)
	}
	limit := ""
	if t.Limit != nil {
		limit = t.Limit.String() + " for the " + t.Limit.Level
	}
	lines := append([]string{bold.Render(line(t.Name)), tone(t.Phase).Render(withReason(t.Phase, t.Reason)), ""}, facts(width,
		"why", t.Note, "limit", limit, "agent", bare(t.Agent), "member", t.Member, "part of", t.Parent, "after", strings.Join(t.DependsOn, ", "), "review", review, "deadline", until)...)
	lines = append(lines, part(width, "Request", t.Input.Text+"\n"+pretty(t.Input.Data))...)
	return append(lines, part(width, "Result", result(t.Result))...)
}

func aboutAgent(st api.RunStatus, a api.AgentStatus, working []string, width int) []string {
	limit, restarts := "", ""
	if a.Limit != nil {
		limit = a.Limit.String() + " for the " + a.Limit.Level
	}
	if a.Restarts > 0 {
		restarts = fmt.Sprint(a.Restarts)
	}
	lines := append([]string{bold.Render(line(bare(a.Address))), tone(a.State).Render(withReason(a.State, a.Reason)), ""}, facts(width,
		"why", a.Message, "limit", limit, "works on", strings.Join(working, ", "), "waiting", yes(a.Waiting, "for subtasks"), "restarts", restarts)...)
	for _, w := range st.Activity {
		if w.Agent == a.Address {
			lines = append(lines, facts(width, "in "+line(w.Workspace), did(w))...)
		}
	}
	return lines
}
