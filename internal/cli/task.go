package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"strings"
	"time"

	"specter/api"
	"specter/client"
	"specter/internal/spec"
)

// part reads RUN/NAME, where NAME is a task or agent of the run.
func part(s, what string) (run, n string, err error) {
	run, n, ok := strings.Cut(s, "/")
	if !ok || !spec.ValidName(run) || !spec.ValidName(n) {
		return "", "", usageError(what)
	}
	return run, n, nil
}

const (
	taskForm  = "give the task as RUN/TASK, such as my-run/build"
	agentForm = "give the agent as RUN/MEMBER-N, such as my-run/writer-0"
)

func (c *cli) task(args []string) error {
	const commands = "the task commands are: list RUN, show RUN/TASK, cancel RUN/TASK, resume RUN/TASK \"text\""
	if len(args) == 0 {
		return usageError(commands)
	}
	verb, args := args[0], args[1:]
	switch verb {
	case "list":
		rest, err := c.parse(args, "a run", 1, 1, nil)
		if err != nil {
			return err
		}
		o, err := c.getRun(rest[0])
		if err != nil {
			return err
		}
		c.table(append([][]string{{"TASK", "PHASE", "ASSIGNEE"}}, taskRows(o.Status.Tasks)...))
		return nil
	case "show", "cancel":
		rest, err := c.parse(args, "a task", 1, 1, nil)
		if err != nil {
			return err
		}
		run, task, err := part(rest[0], taskForm)
		if err != nil {
			return err
		}
		if verb == "show" {
			return c.taskShow(run, task)
		}
		p, err := c.here()
		if err != nil {
			return err
		}
		if err := p.CancelTask(ctx, run, task); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "%s/%s cancelled\n", run, task)
		return nil
	case "resume":
		rest, err := c.parse(args, "a task and a text in quotes that says what it needs", 2, 2, nil)
		if err != nil {
			return err
		}
		run, task, err := part(rest[0], taskForm)
		if err != nil {
			return err
		}
		p, err := c.here()
		if err != nil {
			return err
		}
		if err := p.ResumeTask(ctx, run, task, rest[1]); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "%s/%s resumed\n", run, task)
		return nil
	}
	return usageError(commands)
}

func assignee(t api.Task) string {
	if t.Agent != "" {
		return t.Agent
	}
	return t.Member
}

// taskRows lists tasks in the order they were created, each below its parent.
func taskRows(tasks []api.Task) (rows [][]string) {
	var add func(parent, indent string)
	add = func(parent, indent string) {
		for _, t := range tasks {
			if t.Parent == parent {
				rows = append(rows, []string{indent + t.Name, withReason(t.Phase, t.Why()), assignee(t)})
				add(t.Name, indent+"  ")
			}
		}
	}
	add("", "")
	return rows
}

func (c *cli) taskShow(run, name string) error {
	o, err := c.getRun(run)
	if err != nil {
		return err
	}
	for _, t := range o.Status.Tasks {
		if t.Name != name {
			continue
		}
		rows := [][]string{{"task", t.Name}, {"phase", withReason(t.Phase, t.Why())}, {"assignee", assignee(t)}}
		add := func(name, value string) {
			if value != "" {
				rows = append(rows, []string{name, value})
			}
		}
		if t.Limit != nil {
			add("limit reached", limitText(*t.Limit))
		}
		add("part of", t.Parent)
		add("depends on", strings.Join(t.DependsOn, ", "))
		if t.Review != nil {
			add("reviewed by", fmt.Sprintf("%s, %d of %d results so far", t.Review.By, t.Round, t.Review.MaxRounds))
		}
		add("deadline", t.Deadline.Local().Format(time.DateTime))
		c.table(rows)
		fmt.Fprintf(c.out, "\nInput:\n%s\n", strings.TrimSpace(t.Input.Text))
		c.printData(t.Input.Data)
		if t.Result != nil {
			fmt.Fprintf(c.out, "\nResult:\n%s\n", strings.TrimSpace(t.Result.Text))
			c.printData(t.Result.Data)
		}
		return nil
	}
	return fmt.Errorf("%s has no task %s", run, name)
}

func (c *cli) printData(data json.RawMessage) {
	var v any
	if len(data) > 0 && json.Unmarshal(data, &v) == nil {
		b, _ := json.MarshalIndent(v, "", "  ")
		fmt.Fprintf(c.out, "\n%s\n", b)
	}
}

func (c *cli) agent(args []string) error {
	const commands = "the agent commands are: list RUN, transcript, pause and resume RUN/AGENT, message RUN/AGENT \"text\""
	if len(args) == 0 {
		return usageError(commands)
	}
	verb, args := args[0], args[1:]
	switch verb {
	case "list":
		rest, err := c.parse(args, "a run", 1, 1, nil)
		if err != nil {
			return err
		}
		o, err := c.getRun(rest[0])
		if err != nil {
			return err
		}
		c.table(append([][]string{{"AGENT", "STATE"}}, agentRows(o.Status.Agents)...))
		return nil
	case "pause", "resume":
		rest, err := c.parse(args, "an agent", 1, 1, nil)
		if err != nil {
			return err
		}
		run, agent, err := part(rest[0], agentForm)
		if err != nil {
			return err
		}
		p, err := c.here()
		if err != nil {
			return err
		}
		do := p.PauseAgent
		if verb == "resume" {
			do = p.ResumeAgent
		}
		if err := do(ctx, run, agent); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "%s/%s %sd\n", run, agent, verb)
		return nil
	case "message":
		rest, err := c.parse(args, "an agent and a text in quotes", 2, 2, nil)
		if err != nil {
			return err
		}
		run, agent, err := part(rest[0], agentForm)
		if err != nil {
			return err
		}
		p, err := c.here()
		if err != nil {
			return err
		}
		sent, err := p.SendMessage(ctx, run, agent, rest[1])
		if err != nil {
			return err
		}
		about := ""
		if sent.Task != "" {
			about = ", about task " + sent.Task
		}
		fmt.Fprintf(c.out, "%s/%s has %s%s\n", run, agent, sent.ID, about)
		return nil
	case "transcript":
		return c.transcript(args)
	}
	return usageError(commands)
}

func agentRows(agents []api.AgentStatus) (rows [][]string) {
	for _, a := range agents {
		rows = append(rows, []string{a.Address, withReason(a.State, whyHalted(a))})
	}
	return rows
}

func (c *cli) transcript(args []string) error {
	var task string
	var follow bool
	rest, err := c.parse(args, "an agent", 1, 1, func(f *flag.FlagSet) {
		f.StringVar(&task, "task", "", "")
		f.BoolVar(&follow, "follow", false, "")
	})
	if err != nil {
		return err
	}
	run, agent, err := part(rest[0], agentForm)
	if err != nil {
		return err
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	unknown := fmt.Errorf("%s/%s has no conversation about a task %s", run, agent, task)
	if follow {
		found, err := c.followTranscript(p, run, agent, task)
		if err == nil && !found && task != "" {
			return unknown
		}
		return err
	}
	all, err := p.GetTranscript(ctx, run, agent)
	if err != nil {
		return err
	}
	found := task == ""
	for _, v := range all {
		if task != "" && v.Task != task {
			continue
		}
		found = true
		c.printHeading(v.Kind, v.Task)
		for _, m := range v.Turns {
			c.printTurn(m)
		}
	}
	if !found {
		return unknown
	}
	return nil
}

func (c *cli) printHeading(kind, task string) {
	fmt.Fprintf(c.out, "=== %s\n\n", strings.TrimSpace(kind+" "+task))
}

func (c *cli) printTurn(m api.Turn) {
	if m.Text != "" {
		fmt.Fprintf(c.out, "[%s]\n%s\n\n", m.Role, m.Text)
	}
	for _, t := range m.ToolCalls {
		fmt.Fprintf(c.out, "[%s calls %s]\n%s\n\n", m.Role, t.Name, t.Args)
	}
	for _, r := range m.ToolResults {
		fmt.Fprintf(c.out, "[%s]\n%s\n\n", withReason("tool result", r.Error), r.Text)
	}
}

// followTranscript prints an agent's turns as they come, until its run ends. It
// reports whether there were any about the task, if one is given.
func (c *cli) followTranscript(p *client.Project, run, agent, task string) (found bool, err error) {
	running, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, 1)
	go func() {
		defer stop()
		err := p.WatchRun(running, run, client.WatchOptions{Connection: c.connection()}, func(e api.RunEvent) error {
			if e.Type == api.EventDeleted || e.Run != nil && runEnded(e.Run.Status.Phase) {
				return errOver
			}
			return nil
		})
		if errors.Is(err, errOver) {
			err = nil
		}
		ended <- err
	}()
	var o client.WatchOptions
	last := ""                    // the conversation that was printed last
	printed := map[string]int64{} // up to which number, by conversation
	show := func(e api.TurnEvent) error {
		switch {
		case e.Type == api.EventBookmark:
			o.After = e.Position
		case e.Type == api.EventDeleted:
			return fmt.Errorf("%s was deleted", run)
		case e.Turn == nil || task != "" && e.Task != task || e.Number <= printed[e.Conversation]:
		default:
			if found = true; last != e.Conversation {
				c.printHeading(e.Kind, e.Task)
				last = e.Conversation
			}
			c.printTurn(*e.Turn)
			printed[e.Conversation] = e.Number
		}
		return nil
	}
	if err := p.WatchTranscript(running, run, agent, o, show); running.Err() == nil {
		return found, err
	}
	if err := <-ended; err != nil {
		return found, err
	}
	// The last turns may not have come before the news of the end. A new watch
	// begins with all that is missing.
	err = p.WatchTranscript(ctx, run, agent, o, func(e api.TurnEvent) error {
		if err := show(e); err != nil || e.Type != api.EventBookmark {
			return err
		}
		return errOver
	})
	if errors.Is(err, errOver) {
		err = nil
	}
	return found, err
}

// errOver ends a watch that has told enough.
var errOver = errors.New("over")

func (c *cli) contacts(args []string) error {
	rest, err := c.parse(args, "an agent, and a word to look for if you like", 1, 2, nil)
	if err != nil {
		return err
	}
	run, agent, err := part(rest[0], agentForm)
	if err != nil {
		return err
	}
	word := ""
	if len(rest) > 1 {
		word = rest[1]
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	l, err := p.GetContacts(ctx, run, agent, word)
	if err != nil {
		return err
	}
	if len(l.Contacts) == 0 {
		fmt.Fprintln(c.out, "no contacts")
		return nil
	}
	rows := [][]string{{"ADDRESS", "KINDS AND TYPES", "DESCRIPTION"}}
	for _, k := range l.Contacts {
		var allowed []string
		for _, a := range k.Allowed {
			allowed = append(allowed, a.Kind+" ("+strings.Join(a.Types, ", ")+")")
		}
		rows = append(rows, []string{k.Address, strings.Join(allowed, ", "), k.Description})
		for _, a := range k.Agents {
			state := a.State
			if a.Waiting > 0 {
				state += fmt.Sprintf(", %d unread", a.Waiting)
			}
			rows = append(rows, []string{"  " + run + "/" + a.Address + " " + state})
		}
	}
	c.table(rows)
	if l.More {
		fmt.Fprintln(c.out, "There are more. Add a word to look for.")
	}
	return nil
}

func (c *cli) canSend(args []string) error {
	rest, err := c.parse(args, "an agent, whom it would write to, tell or ask, and a message type if it is not text", 3, 4, nil)
	if err != nil {
		return err
	}
	run, agent, err := part(rest[0], agentForm)
	if err != nil {
		return err
	}
	typ := ""
	if len(rest) > 3 {
		typ = rest[3]
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	d, err := p.CanSend(ctx, run, client.Sending{From: agent, To: rest[1], Kind: rest[2], Type: typ})
	if err != nil {
		return err
	}
	if !d.Allowed {
		return fmt.Errorf("refused: %s", d.Rule)
	}
	if d.Rate != "" {
		d.Rule += ", at most " + d.Rate
	}
	fmt.Fprintln(c.out, "allowed:", d.Rule)
	return nil
}
