package cli

import (
	"flag"
	"fmt"
	"time"

	"specter/client"
)

const auditPage = 500 // the most entries that the server returns

func (c *cli) audit(args []string) error {
	if len(args) == 0 {
		return usageError("the audit commands are list and show")
	}
	switch args[0] {
	case "list":
		return c.auditList(args[1:])
	case "show":
		rest, err := c.parse(args[1:], "an entry's ID", 1, 1, nil)
		if err != nil {
			return err
		}
		p, err := c.here()
		if err != nil {
			return err
		}
		e, err := p.GetAuditEntry(ctx, rest[0])
		if err != nil {
			return err
		}
		return c.printYAML(e)
	}
	return usageError(fmt.Sprintf("there is no command audit %q", args[0]))
}

func (c *cli) auditList(args []string) error {
	var q client.AuditFilter
	if _, err := c.parse(args, "only flags", 0, 0, func(f *flag.FlagSet) {
		for name, v := range map[string]*string{"run": &q.Run, "task": &q.Task, "action": &q.Action, "actor": &q.Actor, "outcome": &q.Outcome, "since": &q.Since, "until": &q.Until} {
			f.StringVar(v, name, "", "")
		}
	}); err != nil {
		return err
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	all, err := p.ListAudit(ctx, q)
	if err != nil {
		return err
	}
	rows := [][]string{{"TIME", "ACTOR", "ACTION", "OUTCOME", "TARGET", "ID"}}
	for _, e := range all {
		rows = append(rows, []string{e.Time.Local().Format(time.DateTime), e.Actor.Name, e.Action, e.Outcome,
			e.Target.Kind + " " + e.Target.Name, e.ID})
	}
	c.table(rows)
	if len(all) == auditPage {
		fmt.Fprintf(c.err, "Only the first %d entries are shown. See later ones with --since.\n", auditPage)
	}
	return nil
}
