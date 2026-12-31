package cli

import (
	"flag"
	"fmt"
	"net/url"
	"regexp"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/server"
	"specter.dev/specter/internal/spec"
)

const letterForm = "give the message as RUN/mN, such as my-run/m12"

var letterID = regexp.MustCompile(`^m[1-9][0-9]*$`)

func (c *cli) deadLetters(args []string) error {
	const commands = "the dead-letters commands are: list, show RUN/mN, resend RUN/mN, discard RUN/mN"
	if len(args) == 0 {
		return usageError(commands)
	}
	verb, args := args[0], args[1:]
	switch verb {
	case "list":
		return c.listDeadLetters(args)
	case "show", "resend", "discard":
	default:
		return usageError(commands)
	}
	var deadline string
	rest, err := c.parse(args, "a message", 1, 1, func(f *flag.FlagSet) {
		if verb == "resend" {
			f.StringVar(&deadline, "deadline", "", "")
		}
	})
	if err != nil {
		return err
	}
	run, id, err := part(rest[0], letterForm)
	if err != nil {
		return err
	}
	if !letterID.MatchString(id) {
		return usageError(letterForm)
	}
	path := "teamruns/" + run + "/deadletters/" + id
	switch verb {
	case "discard":
		if err := c.call("POST", path+"/discard", nil, nil); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "%s/%s discarded\n", run, id)
	case "resend":
		if deadline != "" {
			if _, err := spec.ParseDuration(deadline); err != nil {
				return usageError(err.Error())
			}
		}
		var out server.Resent
		if err := c.call("POST", path+"/resend", map[string]string{"deadline": deadline}, &out); err != nil {
			return err
		}
		fmt.Fprintf(c.out, "%s/%s was sent again as %s/%s, to %s\n", run, id, run, out.ID, out.Agent)
	case "show":
		var d control.DeadLetter
		if err := c.call("GET", path, nil, &d); err != nil {
			return err
		}
		c.printDeadLetter(d)
	}
	return nil
}

func (c *cli) printDeadLetter(d control.DeadLetter) {
	name := d.Run + "/" + d.ID
	fmt.Fprintf(c.out, "%s  %s from %s to %s\n%s, %s. Kept until %s.\n\n", name, d.Kind, d.From, d.To, d.Reason, ago(d.At), d.Until.Format("2006-01-02"))
	if d.Text != "" {
		fmt.Fprintln(c.out, d.Text)
	}
	c.printData(d.Data)
	if d.ClosedBy != "" {
		fmt.Fprintf(c.out, "\nIt was %s.\n", d.ClosedBy)
		return
	}
	fmt.Fprintf(c.out, "\nSend it again with `specter dead-letters resend %s`, or drop it with `specter dead-letters discard %s`.\n", name, name)
}

func (c *cli) listDeadLetters(args []string) error {
	var run string
	if _, err := c.parse(args, "only flags", 0, 0, func(f *flag.FlagSet) { f.StringVar(&run, "run", "", "") }); err != nil {
		return err
	}
	var all items[control.DeadLetter]
	if err := c.call("GET", "deadletters?"+url.Values{"run": {run}}.Encode(), nil, &all); err != nil {
		return err
	}
	if len(all.Items) == 0 {
		fmt.Fprintln(c.out, "There are no dead letters.")
		return nil
	}
	rows := [][]string{{"MESSAGE", "KIND", "FROM", "TO", "REASON", "WHEN", "STATE"}}
	for _, d := range all.Items {
		rows = append(rows, []string{d.Run + "/" + d.ID, d.Kind, d.From, d.To, d.Reason, ago(d.At), d.ClosedBy})
	}
	c.table(rows)
	fmt.Fprintln(c.out, "\nRead one with `specter dead-letters show MESSAGE`.")
	return nil
}
