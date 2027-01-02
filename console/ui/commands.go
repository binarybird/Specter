package ui

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"specter/api"
	"specter/client"
)

func errText(s string) error { return errors.New(s) }

type command struct {
	form, help string
	names      bool // it takes the name of a run
	run        func(u *ui, rest string, about target) (tea.Cmd, error)
}

// commands by name. They ask the API for the same as the commands of specter.
var commands map[string]command

func init() { // not as a value, because help reads it
	show := func(s func(u *ui) screen) func(*ui, string, target) (tea.Cmd, error) {
		return func(u *ui, rest string, _ target) (tea.Cmd, error) {
			if rest != "" {
				return nil, errText("this command takes no name")
			}
			return u.home(s(u)), nil
		}
	}
	commands = map[string]command{
		"runs":       {":runs", "the runs, newest first", false, func(u *ui, rest string, _ target) (tea.Cmd, error) { return u.home(nil), nil }},
		"projects":   {":projects", "the projects", false, show(func(u *ui) screen { return projects(u) })},
		"agents":     {":agents [RUN]", "the agents of all runs, or of one", true, showAgents},
		"workspaces": {":workspaces", "the workspaces and what they hold", false, show(func(u *ui) screen { return workspaces() })},
		"tools":      {":tools", "the tool servers and their tools", false, show(func(u *ui) screen { return toolServers() })},
		"secrets":    {":secrets", "the secrets, without their values", false, show(func(u *ui) screen { return secrets() })},
		"usage":      {":usage", "what the runs have used", false, show(func(u *ui) screen { return usage() })},
		"audit":      {":audit [RUN]", "who did what in the last day, or in a run", true, showAudit},
		"project":    {":project [NAME]", "show only this project, or all", false, chooseProject},
		"open":       {":open RUN", "open a run", true, openRun},
		"run":        {":run TEAM REQUEST", "start a run", false, startRun},
		"pause":      {":pause [RUN or RUN/AGENT]", "let it start nothing new", true, pause},
		"resume":     {":resume [RUN or RUN/AGENT], or RUN/TASK TEXT", "go on; a blocked task gets the text", true, resume},
		"cancel":     {":cancel [RUN or RUN/TASK]", "end it for good", true, cancel},
		"budget":     {":budget [RUN] tokens=2M cached=5M turns=100 time=4h", "change these limits of a run", true, budget},
		"help":       {":help", "this help", false, func(u *ui, _ string, _ target) (tea.Cmd, error) { return u.push(newHelp()), nil }},
		"quit": {":quit", "leave; nothing stops because of it", false, func(u *ui, _ string, _ target) (tea.Cmd, error) {
			return u.press(tea.KeyPressMsg{Code: 'q', Text: "q"}), nil
		}},
	}
}

func (u *ui) can(feature string) bool { return slices.Contains(u.features, feature) }

func (u *ui) command(text string, about target) tea.Cmd {
	name, rest, _ := strings.Cut(text, " ")
	c, ok := commands[name]
	if !ok {
		u.say("", fmt.Errorf("there is no command %s. Press ? to see them", name))
		return nil
	}
	cmd, err := c.run(u, strings.TrimSpace(rest), about)
	if err != nil {
		u.say("", err)
	}
	return cmd
}

var validName = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

// find says which run is meant: the one named, or the one selected.
func (u *ui) find(name string, about target) (target, error) {
	if name == "" {
		if about.run == "" {
			return about, errText("name a run, or select one first")
		}
		return about, nil
	}
	run, part, _ := strings.Cut(name, "/")
	if !validName.MatchString(run) || strings.Contains(name, "/") && !validName.MatchString(part) {
		return about, fmt.Errorf("%q does not name a run, or a part of one such as RUN/NAME", name)
	}
	found := u.state.named(u.project, run)
	if about.run == run && about.project != "" {
		found = []api.RunSummary{{Project: about.project, Name: run}}
	}
	switch len(found) {
	case 0:
		where := ""
		if u.project != "" {
			where = " in project " + u.project
		}
		if !u.state.ready {
			where += " so far, and the list is still loading"
		}
		return about, fmt.Errorf("there is no run %s%s", run, where)
	case 1:
		return target{project: found[0].Project, run: run, agent: part, task: part}, nil
	}
	var all []string
	for _, r := range found {
		all = append(all, r.Project)
	}
	slices.Sort(all)
	return about, fmt.Errorf("there is a run %s in several projects: %s. Choose one first, with :project NAME", run, strings.Join(all, ", "))
}

// one is find for commands that take nothing else.
func (u *ui) one(name, rest string, about target) (target, error) {
	if strings.Contains(rest, " ") {
		return about, errText("too much is written. Write " + commands[name].form)
	}
	return u.find(rest, about)
}

func showAgents(u *ui, rest string, _ target) (tea.Cmd, error) {
	project := u.project
	if rest != "" {
		at, err := u.one("agents", rest, target{})
		if err != nil {
			return nil, err
		}
		project, rest = at.project, at.run
	}
	return u.home(agents(u, project, rest)), nil
}

func showAudit(u *ui, rest string, about target) (tea.Cmd, error) {
	project := u.project
	if rest != "" {
		at, err := u.one("audit", rest, target{})
		if err != nil {
			return nil, err
		}
		project, rest = at.project, at.run
	}
	if project == "" {
		if project = about.project; project == "" {
			project = "default"
		}
	}
	return u.home(audit(u, project, rest)), nil
}

func (u *ui) known(project string) bool {
	for _, o := range u.state.objects {
		if o.Project == project {
			return true
		}
	}
	return len(u.state.list(project)) > 0
}

func chooseProject(u *ui, rest string, _ target) (tea.Cmd, error) {
	if rest != "" {
		if !u.known(rest) {
			return nil, fmt.Errorf("there is no project %s", rest)
		}
	}
	u.project = rest
	return u.home(nil), nil
}

func openRun(u *ui, rest string, about target) (tea.Cmd, error) {
	at, err := u.one("open", rest, about)
	if err != nil {
		return nil, err
	}
	return u.home(newRun(target{project: at.project, run: at.run})), nil
}

// runName makes a name that is free, as specter does.
func runName(team string) string {
	return team[:min(len(team), 56)] + "-" + strings.ToLower(rand.Text()[:6]) // names have at most 63 characters
}

func startRun(u *ui, rest string, _ target) (tea.Cmd, error) {
	team, request, _ := strings.Cut(rest, " ")
	request = strings.TrimSpace(request)
	if n := len(request); n > 1 && request[0] == '"' && request[n-1] == '"' {
		request = strings.TrimSpace(request[1 : n-1])
	}
	if !validName.MatchString(team) || request == "" {
		return nil, errText("name a team and say what to do: :run TEAM REQUEST")
	}
	spec, err := json.Marshal(map[string]any{"teamRef": team, "task": map[string]any{"input": map[string]any{"text": request}}})
	if err != nil {
		return nil, err
	}
	at := target{project: u.project, run: runName(team)}
	if at.project == "" {
		at.project = "default"
	}
	c := u.client
	return u.act("Starting a run of "+team+"…", func(ctx context.Context) (string, screen, error) {
		_, err := c.Apply(ctx, api.ApplyRequest{Objects: []api.Definition{{APIVersion: "specter/v1alpha1", Kind: "TeamRun", Metadata: api.DefinitionMetadata{Name: at.run, Project: at.project}, Spec: spec}}})
		return at.run + " has started in project " + at.project + ".", newRun(at), err
	}), nil
}

// change does one thing to a run or a part of it.
func (u *ui) change(at target, doing, did string, fn func(context.Context, *client.Project) error) tea.Cmd {
	p := u.client.Project(at.project)
	return u.act(doing, func(ctx context.Context) (string, screen, error) { return did, nil, fn(ctx, p) })
}

func pause(u *ui, rest string, about target) (tea.Cmd, error) {
	at, err := u.one("pause", rest, about)
	if err != nil {
		return nil, err
	}
	if at.agent != "" {
		return u.change(at, "Pausing "+at.agent+"…", at.agent+" is paused.", func(ctx context.Context, p *client.Project) error { return p.PauseAgent(ctx, at.run, at.agent) }), nil
	}
	if at.task != "" {
		if rest != "" {
			return nil, errText("a task cannot be paused. Pause its agent, or the run with :pause " + at.run)
		}
		at.task = "" // in an open run a task is selected at first, and the run is meant
	}
	return u.change(at, "Pausing "+at.run+"…", at.run+" is paused.", func(ctx context.Context, p *client.Project) error { return p.PauseRun(ctx, at.run) }), nil
}

func resume(u *ui, rest string, about target) (tea.Cmd, error) {
	name, text, _ := strings.Cut(rest, " ")
	at, err := u.find(name, about)
	if err != nil {
		return nil, err
	}
	text = strings.TrimSpace(text)
	switch {
	case text != "" && (at.task == "" || name == ""):
		return nil, errText("a text is for a task that is blocked: :resume RUN/TASK TEXT")
	case text != "":
		return u.change(at, "Telling "+at.task+"…", at.task+" goes on.", func(ctx context.Context, p *client.Project) error { return p.ResumeTask(ctx, at.run, at.task, text) }), nil
	case at.agent != "":
		return u.change(at, "Resuming "+at.agent+"…", at.agent+" goes on.", func(ctx context.Context, p *client.Project) error { return p.ResumeAgent(ctx, at.run, at.agent) }), nil
	case at.task != "":
		return nil, fmt.Errorf("say what the task needs: :resume %s/%s TEXT", at.run, at.task)
	}
	return u.change(at, "Resuming "+at.run+"…", at.run+" goes on.", func(ctx context.Context, p *client.Project) error { return p.ResumeRun(ctx, at.run) }), nil
}

func cancel(u *ui, rest string, about target) (tea.Cmd, error) {
	at, err := u.one("cancel", rest, about)
	if err != nil {
		return nil, err
	}
	switch {
	case at.task != "":
		u.asking = &question{fmt.Sprintf("Cancel the task %s of the run %s in project %s? What it has not finished is lost.", at.task, at.run, at.project), func() tea.Cmd {
			return u.change(at, "Cancelling "+at.task+"…", at.task+" is cancelled.", func(ctx context.Context, p *client.Project) error { return p.CancelTask(ctx, at.run, at.task) })
		}}
	case at.agent != "":
		return nil, fmt.Errorf("an agent cannot be cancelled. Name the run or a task: :cancel %s or :cancel %s/TASK", at.run, at.run)
	default:
		u.asking = &question{fmt.Sprintf("Cancel the run %s in project %s? Its agents stop, and it cannot go on afterwards.", at.run, at.project), func() tea.Cmd {
			return u.change(at, "Cancelling "+at.run+"…", at.run+" is cancelled.", func(ctx context.Context, p *client.Project) error { return p.CancelRun(ctx, at.run) })
		}}
	}
	return nil, nil
}

func budget(u *ui, rest string, about target) (tea.Cmd, error) {
	words := strings.Fields(rest)
	name := ""
	if len(words) > 0 && !strings.Contains(words[0], "=") {
		name, words = words[0], words[1:]
	}
	if len(words) == 0 {
		return nil, errText("say what may be used in all, such as :budget RUN tokens=2M time=4h")
	}
	at, err := u.find(name, about)
	if err != nil {
		return nil, err
	}
	if name != "" && at.agent != "" {
		return nil, errText("only a run has a budget that can change")
	}
	var old, b api.Budget
	for _, r := range u.state.named(at.project, at.run) {
		old = r.Budget
	}
	was := func(n int64) string {
		if n == 0 {
			return "no limit"
		}
		return exact(n)
	}
	var all []string
	for _, w := range words {
		field, value, _ := strings.Cut(w, "=")
		var n int64
		if field == "time" {
			if b.ActiveTime, err = api.ParseDuration(value); err != nil {
				return nil, err
			}
			from := "no limit"
			if old.ActiveTime > 0 {
				from = old.ActiveTime.String()
			}
			all = append(all, "working time from "+from+" to "+b.ActiveTime.String())
			continue
		}
		into, before := map[string]*int64{"tokens": &b.Tokens, "cached": &b.CachedTokens, "turns": &b.Turns}[field], map[string]int64{"tokens": old.Tokens, "cached": old.CachedTokens, "turns": old.Turns}[field]
		if into == nil {
			return nil, fmt.Errorf("%q is not a limit. There are tokens, cached, turns and time", field)
		}
		if n, err = parseCount(value); err != nil {
			return nil, err
		}
		*into = n
		all = append(all, field+" from "+was(before)+" to "+exact(n))
	}
	u.asking = &question{fmt.Sprintf("Change the limits of the run %s in project %s? %s.", at.run, at.project, strings.Join(all, ", ")), func() tea.Cmd {
		return u.change(at, "Changing the budget of "+at.run+"…", at.run+" has a new budget.", func(ctx context.Context, p *client.Project) error { return p.SetRunBudget(ctx, at.run, b) })
	}}
	return nil, nil
}

// message sends what follows the agent's name to it.
func (u *ui) message(rest string, about target) tea.Cmd {
	name, text, _ := strings.Cut(rest, " ")
	text = strings.TrimSpace(text)
	at, err := about, error(nil)
	switch {
	case strings.Contains(name, "/"):
		at, err = u.find(name, about)
	case about.run == "" || about.agent == "" && about.task == "" && !u.inRun():
		err = fmt.Errorf("say in which run: @RUN/%s", name)
	case !validName.MatchString(name):
		err = fmt.Errorf("%q does not name an agent", name)
	default:
		at.agent = name
	}
	if err == nil && text == "" {
		err = fmt.Errorf("write what to say after the name: @%s TEXT", name)
	}
	if err != nil {
		u.say("", err)
		return nil
	}
	p := u.client.Project(at.project)
	return u.act("Telling "+at.agent+"…", func(ctx context.Context) (string, screen, error) {
		sent, err := p.SendMessage(ctx, at.run, at.agent, text)
		if err != nil {
			return "", nil, err
		}
		where := ""
		if sent.Task != "" {
			where = " about its task " + sent.Task
		}
		return at.agent + " has the message" + where + ". It does not answer.", nil, nil
	})
}

// inRun reports whether a run is open, so that its agents need no longer name.
func (u *ui) inRun() bool {
	return slices.ContainsFunc(u.stack, func(s screen) bool { _, ok := s.(*runScreen); return ok })
}

func newHelp() *reader {
	return &reader{title: "Help", body: func(width int) (lines []string) {
		both := func(keys, what string) {
			const room = 28
			if len(keys) < room && width >= 60 {
				for i, l := range wrap(what, width-room) {
					if i > 0 {
						keys = ""
					}
					lines = append(lines, cyan.Render(fit(keys, room))+l)
				}
				return
			}
			for _, l := range wrap(keys, width) {
				lines = append(lines, cyan.Render(l))
			}
			for _, l := range wrap(what, width-4) {
				lines = append(lines, "    "+l)
			}
		}
		lines = append(lines, bold.Render("Keys"))
		for _, k := range [][2]string{{"Enter, →", "open what is selected"}, {"Esc, ←", "go back"}, {"↑ ↓, j k", "move"}, {"PgUp PgDn", "a page"}, {"g G", "the start or the end, where a transcript will follow again"},
			{"/", "show only rows with these words"}, {":", "a command"}, {"@", "a message to an agent"}, {"r", "load a list or text again"}, {"x", "in a transcript, show long tool results in full"}, {"Tab", "the prompt, for any of these"}, {"q", "leave; nothing stops because of it"}} {
			both(k[0], k[1])
		}
		lines = append(lines, "", bold.Render("Commands"))
		names := make([]string, 0, len(commands))
		for name := range commands {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			both(commands[name].form, commands[name].help)
		}
		return append(append(lines, ""), wrap("Without a name, a command is about what is open or selected. Specs and secrets are changed with specter apply and specter secret set.", width)...)
	}}
}
