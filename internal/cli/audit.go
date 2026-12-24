package cli

import (
	"flag"
	"fmt"
	"net/url"
	"time"

	"specter.dev/specter/internal/audit"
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
		var raw []byte
		if err := c.call("GET", "audit/"+url.PathEscape(rest[0]), nil, &raw); err != nil {
			return err
		}
		return c.printYAML(raw)
	}
	return usageError(fmt.Sprintf("there is no command audit %q", args[0]))
}

func (c *cli) auditList(args []string) error {
	filters := []string{"run", "task", "action", "actor", "outcome", "since", "until"}
	values := map[string]*string{}
	if _, err := c.parse(args, "only flags", 0, 0, func(f *flag.FlagSet) {
		for _, n := range filters {
			values[n] = f.String(n, "", "")
		}
	}); err != nil {
		return err
	}
	q := url.Values{}
	for n, v := range values {
		if *v != "" {
			q.Set(n, *v)
		}
	}
	var all items[audit.Entry]
	if err := c.call("GET", "audit?"+q.Encode(), nil, &all); err != nil {
		return err
	}
	rows := [][]string{{"TIME", "ACTOR", "ACTION", "OUTCOME", "TARGET", "ID"}}
	for _, e := range all.Items {
		rows = append(rows, []string{e.Time.Local().Format(time.DateTime), e.Actor.Name, e.Action, e.Outcome,
			e.Target.Kind + " " + e.Target.Name, e.ID})
	}
	c.table(rows)
	if len(all.Items) == auditPage {
		fmt.Fprintf(c.err, "Only the first %d entries are shown. See later ones with --since.\n", auditPage)
	}
	return nil
}
