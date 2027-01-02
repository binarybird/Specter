package cli

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"strconv"
	"strings"
	"time"

	"specter/api"
	"specter/client"
	"specter/internal/spec"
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
		p, err := c.here()
		if err != nil {
			return err
		}
		do := map[string]func(context.Context, string) error{"pause": p.PauseRun, "resume": p.ResumeRun, "cancel": p.CancelRun}[args[0]]
		if err := do(ctx, n); err != nil {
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
	params := map[string]string{}
	rest, err := c.parse(args, "a team and a request in quotes", 2, 2, func(f *flag.FlagSet) {
		f.BoolVar(&follow, "follow", false, "")
		f.Func("param", "", func(s string) error {
			k, v, ok := strings.Cut(s, "=")
			if _, twice := params[k]; !ok || k == "" || twice {
				return fmt.Errorf("give each parameter once, as NAME=VALUE, not %q", s)
			}
			params[k] = v
			return nil
		})
	})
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
	body := map[string]any{"teamRef": team, "task": map[string]any{"input": map[string]any{"text": rest[1]}}}
	if len(params) > 0 {
		body["parameters"] = params
	}
	run := &spec.Object{APIVersion: spec.APIVersion, Kind: "TeamRun",
		Metadata: spec.Meta{Name: runName(team), Project: c.project},
		Spec:     body}
	if _, err := c.send([]*spec.Object{run}, false, 0); err != nil {
		return err
	}
	fmt.Fprintln(c.out, run.Metadata.Name)
	if follow {
		return c.follow(run.Metadata.Name)
	}
	return nil
}

func (c *cli) getRun(run string) (*api.Run, error) {
	n, err := name(run)
	if err != nil {
		return nil, err
	}
	p, err := c.here()
	if err != nil {
		return nil, err
	}
	o, err := p.GetRun(ctx, n)
	if err != nil {
		return nil, err
	}
	if o.Status.Phase == "" {
		return nil, fmt.Errorf("the server sent no status for %s", n)
	}
	return o, nil
}

func (c *cli) runList(args []string) error {
	var everywhere bool
	if _, err := c.parse(args, "only flags", 0, 0, func(f *flag.FlagSet) { f.BoolVar(&everywhere, "all-projects", false, "") }); err != nil {
		return err
	}
	if everywhere {
		return c.runListAll()
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	all, err := p.ListRuns(ctx)
	if err != nil {
		return err
	}
	rows := [][]string{{"NAME", "PHASE", "TOKENS", "UPDATED"}}
	for _, o := range all {
		phase := o.Status.Phase
		if o.Status.Paused {
			phase += " (paused)"
		}
		rows = append(rows, []string{o.Metadata.Name, phase, fmt.Sprint(o.Status.Used.Tokens), ago(o.Metadata.UpdatedAt)})
	}
	c.table(rows)
	return nil
}

func (c *cli) runListAll() error {
	if err := c.connect(); err != nil {
		return err
	}
	rows := [][]string{{"PROJECT", "NAME", "TEAM", "PHASE", "TASKS", "TOKENS", "STARTED"}}
	for f := (client.RunFilter{Limit: 500}); ; {
		page, err := c.client.ListAllRuns(ctx, f)
		if err != nil {
			return err
		}
		for _, r := range page.Items {
			phase := r.Phase
			if r.Paused {
				phase += " (paused)"
			}
			tasks := fmt.Sprintf("%d/%d", r.Tasks.Ended, r.Tasks.Total)
			if r.Tasks.Blocked > 0 {
				tasks += fmt.Sprintf(", %d blocked", r.Tasks.Blocked)
			}
			rows = append(rows, []string{r.Project, r.Name, r.Team, phase, tasks, fmt.Sprint(r.Used.Tokens), ago(r.CreatedAt)})
		}
		if f.After = page.Next; f.After == "" {
			break
		}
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
	s := &o.Status
	fmt.Fprintf(c.out, "%s  %s\n", s.Name, withReason(s.Phase, s.Reason))
	if s.Interactive {
		fmt.Fprintln(c.out, "Interactive: yes")
	}
	c.table(taskRows(s.Tasks))
	fmt.Fprintln(c.out)
	c.table(agentRows(s.Agents))
	if len(s.Activity) > 0 {
		rows := [][]string{{"AGENT", "WORKSPACE", "COMMITS", "RECORDS", "CHANGED", "ARTIFACTS", "CLAIMED", "DONE"}}
		for _, a := range s.Activity {
			rows = append(rows, []string{a.Agent, a.Workspace, fmt.Sprint(a.Commits), fmt.Sprint(a.Records), fmt.Sprint(a.Confirmations), fmt.Sprint(a.Artifacts), fmt.Sprint(a.Claimed), fmt.Sprint(a.Done)})
		}
		fmt.Fprintln(c.out)
		c.table(rows)
	}
	if len(s.Escalations) > 0 {
		fmt.Fprintf(c.out, "\nEscalations:\n  %s\n", strings.Join(escalationLines(s.Escalations), "\n  "))
	}
	c.printResult(s)
	return nil
}

func escalationLines(all []api.Escalation) (lines []string) {
	for _, e := range all {
		line := fmt.Sprintf("%s: %d %s", e.Agent, e.Failures, e.Class)
		if e.Class == api.AgentClass {
			what := "failed"
			if e.Paused {
				what = "paused"
			}
			line = fmt.Sprintf("%s: %s, %s", e.Agent, what, e.Code)
		} else if e.Paused {
			line += ", paused"
		}
		who := "told " + e.Told
		if e.Told == "" {
			who = "nobody to tell"
		}
		lines = append(lines, line+" ("+who+")")
	}
	return lines
}

func (c *cli) printResult(s *api.RunStatus) {
	r := s.Result
	if r == nil {
		return
	}
	fmt.Fprintf(c.out, "\n%s\n", strings.TrimSpace(r.Text))
	c.printData(r.Data)
}

func whyHalted(a api.AgentStatus) string {
	if a.Message != "" && a.Reason != "" {
		return a.Reason + ": " + a.Message
	}
	return a.Reason + a.Message
}

// stuckAgent says why an agent will not go on by itself, and what to do.
func stuckAgent(run string, a api.AgentStatus) string {
	switch {
	case a.Limit != nil:
		return fmt.Sprintf("%s has reached the run's limit of %s. Raise it with `specter run budget %s`", a.Address, a.Limit, run)
	case a.Reason == "PausedByOperator" || a.Reason == "FailurePolicy":
		return fmt.Sprintf("%s is paused. Continue it with `specter agent resume %s`", a.Address, a.Address)
	}
	return fmt.Sprintf("%s will not go on by itself (%s). After dealing with the cause, use `specter run resume %s`",
		a.Address, withReason(a.State, whyHalted(a)), run)
}

func limitText(l api.Limit) string {
	switch {
	case l.Level != "task":
		return fmt.Sprintf("the %s's limit of %s", l.Level, l)
	case l.Task != "":
		return fmt.Sprintf("the limit of task %s, %s", l.Task, l)
	}
	return fmt.Sprintf("its own limit of %s", l)
}

func stuckTask(run string, t api.Task) string {
	if t.Limit != nil {
		cancel := "specter task cancel " + run + "/" + t.Name
		if t.Name == spec.RootTask {
			cancel = "specter run cancel " + run
		}
		return fmt.Sprintf("task %s has reached %s, which is fixed for this run. Cancel it with `%s`, raise the limit, and start another run", t.Name, limitText(*t.Limit), cancel)
	}
	if t.Reason == api.ContextFull {
		return fmt.Sprintf("task %s no longer fits into its model's context window. Cancel it with `specter task cancel %s/%s`, then give smaller tasks or use a model with a larger window", t.Name, run, t.Name)
	}
	return fmt.Sprintf("task %s is blocked: %s. Help it with `specter task resume %s/%s \"what it needs\"`", t.Name, t.Why(), run, t.Name)
}

// cannotGoOn explains why nothing in a run will move without help. It returns
// nil if something still may.
func cannotGoOn(s *api.RunStatus) error {
	halted := func(a api.AgentStatus) bool { return a.State == "Paused" || a.State == "Failed" }
	occupied := map[string]bool{} // agents with a blocked task
	for _, t := range s.Tasks {
		if t.Phase == "Blocked" {
			occupied[t.Agent] = true
		}
	}
	// anyone reports whether some agent of a member can work.
	anyone := func(member string, free bool) bool {
		for _, a := range s.Agents {
			if strings.HasPrefix(a.Address, s.Name+"/"+member+"-") && !strings.Contains(a.Address[len(s.Name+member)+2:], "-") && !halted(a) && !(free && occupied[a.Address]) {
				return true
			}
		}
		return false
	}
	halt, waiting := map[string]bool{}, map[string]bool{}
	for _, a := range s.Agents {
		if a.State == "Active" && !a.Waiting || a.State == "Pending" || !s.Interactive && a.State == "Paused" && (a.Reason == "AuditUnavailable" || a.Reason == "FailurePolicy") { // which ends by itself
			return nil
		}
		halt[a.Address], waiting[a.Address] = halted(a), a.Waiting
	}
	blockedPart := map[string]bool{} // tasks with a blocked subtask
	for _, t := range s.Tasks {
		switch {
		case t.Phase == "Running" && !halt[t.Agent] && !waiting[t.Agent], // what waits goes on with its subtasks
			t.Phase == "Queued" && t.Agent == "" && anyone(t.Member, true),
			t.Phase == "Queued" && t.Agent != "" && !halt[t.Agent] && !occupied[t.Agent],
			t.Phase == "InReview" && (t.Review == nil || anyone(t.Review.By, false)):
			return nil
		}
		if t.Phase == "Blocked" {
			blockedPart[t.Parent] = true
		}
	}
	var why []string
	for _, a := range s.Agents {
		if halted(a) {
			why = append(why, stuckAgent(s.Name, a))
		}
	}
	for _, t := range s.Tasks {
		if t.Phase == "Blocked" && t.Reason != "AgentFailed" && !blockedPart[t.Name] { // what blocks the parent is named already
			why = append(why, stuckTask(s.Name, t))
		}
	}
	if why == nil {
		return fmt.Errorf("nothing in %s can go on. See `specter run show %s`", s.Name, s.Name)
	}
	return errors.New(strings.Join(why, "\n"))
}

// progress remembers what was last printed about each part of a run.
type progress map[string]string

// changes returns a line for each part that is not as it was. Agents are
// mentioned only when they stop, and when they go on after that.
func (p progress) changes(s *api.RunStatus) (lines []string) {
	show := func(key, line string) {
		if p[key] != line {
			p[key] = line
			lines = append(lines, line)
		}
	}
	flat := func(s string) string { return strings.Join(strings.Fields(clean(s)), " ") }
	state := withReason(s.Phase, s.Reason)
	if s.Paused {
		state += " (paused)"
	}
	show("run", s.Name+"  "+flat(state))
	for _, t := range s.Tasks {
		show("task "+t.Name, fmt.Sprintf("  %s  %s  %s", t.Name, flat(withReason(t.Phase, t.Why())), assignee(t)))
	}
	for _, a := range s.Agents {
		key := "agent " + a.Address
		switch {
		case a.State == "Paused" || a.State == "Failed":
			show(key, fmt.Sprintf("  %s  %s", a.Address, flat(withReason(a.State, whyHalted(a)))))
		case p[key] != "":
			lines = append(lines, fmt.Sprintf("  %s  %s", a.Address, a.State))
			delete(p, key)
		}
	}
	for _, a := range s.Activity {
		agent := strings.TrimPrefix(a.Agent, s.Name+"/")
		for _, did := range []struct {
			n                   int
			verb, one, many, to string
		}{{a.Commits, "made", "commit", "commits", "in"}, {a.Records, "added", "record", "records", "to"}, {a.Confirmations, "changed", "record", "records", "in"},
			{a.Artifacts, "saved", "artifact", "artifacts", "in"}, {a.Claimed, "claimed", "item", "items", "in"}, {a.Done, "finished", "item", "items", "in"}} {
			key := strings.Join([]string{"did", a.Agent, a.Workspace, did.verb, did.one}, " ")
			before, _ := strconv.Atoi(p[key])
			p[key] = strconv.Itoa(did.n)
			if more := did.n - before; more > 0 {
				lines = append(lines, fmt.Sprintf("  %s  %s %s %s %s", agent, did.verb, pluralOf(int64(more), did.one, did.many), did.to, a.Workspace))
			}
		}
	}
	return lines
}

// failure says why a run ended without success, and what to do before another.
func failure(s *api.RunStatus) error {
	lines := []string{fmt.Sprintf("%s did not succeed: %s", s.Name, withReason(s.Phase, s.Reason))}
	budget := strings.HasPrefix(s.Reason, "BudgetExceeded")
	for _, t := range s.Tasks {
		if t.Phase != "Failed" {
			continue
		}
		line := fmt.Sprintf("task %s failed: %s", t.Name, t.Reason)
		if t.Limit != nil {
			line += ", " + limitText(*t.Limit)
		}
		if t.Note != "" {
			line += ": " + t.Why()
		}
		lines, budget = append(lines, line), budget || t.Reason == "BudgetExceeded"
	}
	if keys, ok := strings.CutPrefix(s.Reason, "SecretNotSet: "); ok {
		for _, k := range strings.Split(keys, ", ") {
			name, key, _ := strings.Cut(k, ".")
			lines = append(lines, fmt.Sprintf("Set it with `specter secret set %s %s`, then start another run", name, key))
		}
	}
	if budget {
		lines = append(lines, "Raise the limit, then start another run")
	}
	return errors.New(strings.Join(lines, "\n"))
}

// connection tells the user while a command that follows something is alone.
func (c *cli) connection() func(error) {
	lost := false
	return func(err error) {
		switch {
		case err != nil && !lost:
			fmt.Fprintf(c.err, "specter: lost the connection to Specter at %s, and trying again\n", c.client.Server())
		case err == nil:
			fmt.Fprintln(c.err, "specter: connected again")
		}
		lost = err != nil
	}
}

// follow prints each change until the run ends, or cannot go on by itself.
func (c *cli) follow(run string) error {
	n, err := name(run)
	if err != nil {
		return err
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	states, ended := make(chan *api.RunStatus), make(chan error, 1)
	go func() {
		ended <- p.WatchRun(ctx, n, client.WatchOptions{Connection: c.connection()}, func(e api.RunEvent) error {
			switch {
			case e.Type == api.EventDeleted:
				return fmt.Errorf("%s was deleted", n)
			case e.Run == nil:
				return nil
			}
			select {
			case states <- &e.Run.Status:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
	}()
	seen := progress{}
	show := func(s *api.RunStatus) {
		for _, line := range seen.changes(s) {
			fmt.Fprintln(c.out, line)
		}
	}
	var quiet <-chan time.Time // runs only while nothing seems to go on
	for {
		select {
		case err := <-ended:
			return err
		case s := <-states:
			show(s)
			switch {
			case s.Phase == "Succeeded":
				c.printResult(s)
				return nil
			case runEnded(s.Phase):
				return failure(s)
			case s.Paused:
				return fmt.Errorf("%s is paused. Continue it with `specter run resume %s`", s.Name, s.Name)
			}
			if quiet = nil; cannotGoOn(s) != nil { // the controller may be about to move it
				quiet = time.After(time.Second)
			}
		case <-quiet:
			// The connection may have been lost meanwhile, so what was told
			// last is not enough.
			quiet = time.After(time.Second)
			o, err := p.GetRun(ctx, n)
			if err != nil || runEnded(o.Status.Phase) {
				continue // the watch will tell
			}
			if err := cannotGoOn(&o.Status); err != nil {
				show(&o.Status)
				return err
			}
		}
	}
}

func runEnded(phase string) bool { return phase != "Running" && phase != "Pending" }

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
	p, err := c.here()
	if err != nil {
		return err
	}
	if err := p.SetRunBudget(ctx, n, b); err != nil {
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
