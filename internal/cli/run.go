package cli

import (
	"crypto/rand"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

func (c *cli) runs(args []string) error {
	if len(args) == 0 {
		return usageError("give a team and a request, or list, show, pause, resume, cancel or budget")
	}
	switch args[0] {
	case "list":
		return c.runList(args[1:])
	case "show":
		return c.runShow(args[1:])
	case "pause", "resume", "cancel":
		rest, err := c.parse(args[1:], "a run", 1, 1, nil)
		if err != nil {
			return err
		}
		n, err := name(rest[0])
		if err != nil {
			return err
		}
		if err := c.call("POST", "teamruns/"+n+"/"+args[0], nil, nil); err != nil {
			return err
		}
		done := map[string]string{"pause": "paused", "resume": "resumed", "cancel": "cancelled"}
		fmt.Fprintln(c.out, n, done[args[0]])
		return nil
	case "budget":
		return c.runBudget(args[1:])
	}
	return c.runStart(args)
}

func runName(team string) string {
	const letters = "abcdefghijklmnopqrstuvwxyz234567" // 32, so each byte gives an even choice
	b := make([]byte, 6)
	rand.Read(b)
	for i := range b {
		b[i] = letters[b[i]%32]
	}
	return team[:min(len(team), 56)] + "-" + string(b) // names have at most 63 characters
}

func (c *cli) runStart(args []string) error {
	var follow bool
	rest, err := c.parse(args, "a team and a request in quotes", 2, 2, func(f *flag.FlagSet) { f.BoolVar(&follow, "follow", false, "") })
	if err != nil {
		return err
	}
	team, err := name(rest[0])
	if err != nil {
		return err
	}
	if strings.TrimSpace(rest[1]) == "" {
		return usageError("the request is empty")
	}
	run := &spec.Object{APIVersion: spec.APIVersion, Kind: "TeamRun",
		Metadata: spec.Meta{Name: runName(team), Project: c.project},
		Spec:     map[string]any{"teamRef": team, "task": map[string]any{"input": map[string]any{"text": rest[1]}}}}
	if _, err := c.send([]*spec.Object{run}, false, 0); err != nil {
		return err
	}
	fmt.Fprintln(c.out, run.Metadata.Name)
	if follow {
		return c.follow(run.Metadata.Name)
	}
	return nil
}

func (c *cli) getRun(run string) (object, error) {
	var o object
	n, err := name(run)
	if err != nil {
		return o, err
	}
	if err := c.call("GET", "teamruns/"+n, nil, &o); err != nil {
		return o, err
	}
	if o.Status == nil {
		return o, fmt.Errorf("the server sent no status for %s", n)
	}
	return o, nil
}

func (c *cli) runList(args []string) error {
	if _, err := c.parse(args, "only flags", 0, 0, nil); err != nil {
		return err
	}
	var all items[object]
	if err := c.call("GET", "teamruns", nil, &all); err != nil {
		return err
	}
	rows := [][]string{{"NAME", "PHASE", "TOKENS", "UPDATED"}}
	for _, o := range all.Items {
		phase, tokens := "", ""
		if s := o.Status; s != nil {
			phase, tokens = s.Phase, fmt.Sprint(s.Used.Tokens)
			if s.Paused {
				phase += " (paused)"
			}
		}
		rows = append(rows, []string{o.Metadata.Name, phase, tokens, ago(o.Metadata.UpdatedAt)})
	}
	c.table(rows)
	return nil
}

func withReason(s, reason string) string {
	if reason != "" {
		return s + ": " + reason
	}
	return s
}

func (c *cli) runShow(args []string) error {
	var follow bool
	rest, err := c.parse(args, "a run", 1, 1, func(f *flag.FlagSet) { f.BoolVar(&follow, "follow", false, "") })
	if err != nil {
		return err
	}
	if follow {
		return c.follow(rest[0])
	}
	o, err := c.getRun(rest[0])
	if err != nil {
		return err
	}
	s := o.Status
	fmt.Fprintf(c.out, "%s  %s\n", s.Name, withReason(s.Phase, s.Reason))
	var rows [][]string
	for _, t := range s.Tasks {
		rows = append(rows, []string{t.Name, withReason(t.Phase, t.Reason)})
	}
	for _, a := range s.Agents {
		rows = append(rows, []string{a.Address, withReason(a.State, a.Reason)})
	}
	c.table(rows)
	c.printResult(s)
	return nil
}

func (c *cli) printResult(s *control.RunStatus) {
	r := s.Result
	if r == nil {
		return
	}
	fmt.Fprintf(c.out, "\n%s\n", strings.TrimSpace(r.Text))
	if len(r.Data) > 0 {
		var v any
		if json.Unmarshal(r.Data, &v) == nil {
			b, _ := json.MarshalIndent(v, "", "  ")
			fmt.Fprintf(c.out, "\n%s\n", b)
		}
	}
}

// stuck says why an agent will not go on by itself, and what to do.
func stuck(run string, a control.AgentStatus) error {
	switch {
	case a.Limit != nil && a.Limit.Level == "role":
		return fmt.Errorf("%s has reached its role's limit of %s, which is fixed for this run. "+
			"Cancel it with `specter run cancel %s`, raise the limit in the role, and start another", a.Address, a.Limit, run)
	case a.Limit != nil:
		return fmt.Errorf("%s has reached the run's limit of %s. Raise it with `specter run budget %s`", a.Address, a.Limit, run)
	}
	return fmt.Errorf("%s will not go on by itself (%s). After dealing with the cause, use `specter run resume %s`",
		a.Address, withReason(a.State, a.Reason), run)
}

// follow prints each change until the run ends, or cannot go on by itself.
func (c *cli) follow(run string) error {
	var last string
	for {
		o, err := c.getRun(run)
		if err != nil {
			return err
		}
		s := o.Status
		var line strings.Builder
		fmt.Fprintf(&line, "%s  %s", s.Name, withReason(s.Phase, s.Reason))
		for _, a := range s.Agents {
			fmt.Fprintf(&line, "  %s %s", a.Address, withReason(a.State, a.Reason))
		}
		if now := strings.Join(strings.Fields(line.String()), " "); now != last {
			fmt.Fprintln(c.out, now)
			last = now
		}
		switch {
		case s.Phase == "Succeeded":
			c.printResult(s)
			return nil
		case s.Phase != "Running":
			return fmt.Errorf("%s did not succeed: %s", s.Name, withReason(s.Phase, s.Reason))
		case s.Paused:
			return fmt.Errorf("%s is paused. Continue it with `specter run resume %s`", s.Name, s.Name)
		}
		for _, t := range s.Tasks {
			if t.Phase == "Blocked" && t.Reason != "AgentFailed" { // the agent says more
				return fmt.Errorf("task %s is blocked: %s", t.Name, t.Reason)
			}
		}
		for _, a := range s.Agents {
			if a.State == "Paused" || a.State == "Failed" {
				return stuck(s.Name, a)
			}
		}
		time.Sleep(300 * time.Millisecond)
	}
}

func (c *cli) runBudget(args []string) error {
	var b spec.Budget
	var active string
	rest, err := c.parse(args, "a run", 1, 1, func(f *flag.FlagSet) {
		f.Int64Var(&b.Tokens, "tokens", 0, "")
		f.Int64Var(&b.CachedTokens, "cached-tokens", 0, "")
		f.Int64Var(&b.Turns, "turns", 0, "")
		f.StringVar(&active, "active-time", "", "")
	})
	if err != nil {
		return err
	}
	if active != "" {
		if b.ActiveTime, err = spec.ParseDuration(active); err != nil {
			return usageError(err.Error())
		}
	}
	if b == (spec.Budget{}) {
		return usageError("name a limit, such as --tokens 50000")
	}
	n, err := name(rest[0])
	if err != nil {
		return err
	}
	if err := c.call("POST", "teamruns/"+n+"/budget", b, nil); err != nil {
		return err
	}
	fmt.Fprintln(c.out, n, "budget changed")
	return nil
}

func (c *cli) usage(args []string) error {
	rest, err := c.parse(args, "a run", 1, 1, nil)
	if err != nil {
		return err
	}
	o, err := c.getRun(rest[0])
	if err != nil {
		return err
	}
	used, limit := o.Status.Used, o.Status.Budget
	row := func(name string, used, limit int64) []string {
		if limit == 0 {
			return []string{name, fmt.Sprint(used), "none"}
		}
		return []string{name, fmt.Sprint(used), fmt.Sprint(limit)}
	}
	most := "none"
	if limit.ActiveTime > 0 {
		most = limit.ActiveTime.String()
	}
	c.table([][]string{{"", "USED", "LIMIT"},
		row("tokens", used.Tokens, limit.Tokens),
		row("cached tokens", used.CachedTokens, limit.CachedTokens),
		row("turns", used.Turns, limit.Turns),
		{"active time", time.Duration(used.ActiveTime).Round(time.Millisecond).String(), most}})
	return nil
}

func (c *cli) agent(args []string) error {
	if len(args) == 0 || args[0] != "transcript" {
		return usageError("the agent command is: transcript AGENT")
	}
	rest, err := c.parse(args[1:], "an agent, such as my-run/writer-0", 1, 1, nil)
	if err != nil {
		return err
	}
	run, _, ok := strings.Cut(rest[0], "/")
	if !ok {
		return usageError("give the agent as RUN/MEMBER-N, such as my-run/writer-0")
	}
	o, err := c.getRun(run)
	if err != nil {
		return err
	}
	found := false
	for _, a := range o.Status.Agents {
		found = found || a.Address == rest[0]
	}
	if !found {
		return fmt.Errorf("there is no agent %s", rest[0])
	}
	var all items[model.Message]
	if err := c.call("GET", "teamruns/"+run+"/transcript", nil, &all); err != nil {
		return err
	}
	for _, m := range all.Items {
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
	return nil
}
