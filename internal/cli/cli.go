// Package cli is the specter command.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"
	"specter.dev/specter/internal/client"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/spec"
)

const help = `specter apply -f PATH [--dry-run] [--if-revision N]   show or make changes; PATH is a file, a folder, or - for standard input
specter lint -f PATH                                 check files without a server
specter get KIND [NAME] [-o yaml]                    show objects
specter delete KIND NAME [--delete-data]             --delete-data: also what a workspace holds

specter run TEAM "request" [--param K=V] [--follow]  start a run
specter run list
specter run show RUN [--follow]
specter run pause | resume | cancel RUN
specter run budget RUN [--tokens N] [--cached-tokens N] [--turns N] [--active-time 1h]
specter task list RUN
specter task show | cancel RUN/TASK
specter task resume RUN/TASK "text"                  give a blocked task what it needs
specter agent list RUN
specter agent pause | resume AGENT                   AGENT is RUN/MEMBER-N
specter agent transcript AGENT [--task NAME]         an agent's conversations
specter contacts AGENT [WORD]                        whom an agent may message
specter can-send AGENT TO KIND [TYPE]                whether it may send a message, and by which rule
specter dead-letters list [--run RUN]                messages that were accepted and then failed
specter dead-letters show | discard RUN/mN
specter dead-letters resend RUN/mN [--deadline 30m]  send it again as a new message
specter usage RUN                                    what a run has used
specter workspace show WS                            what a workspace holds, and its size
specter workspace ls WS [PATH] [--run RUN]           its files; with --run, as that run sees them
specter workspace cat WS PATH [--run RUN]
specter workspace log WS [PATH] [--run RUN]
specter workspace diff WS [FROM [TO]] [--run RUN]    without FROM, what the run changed
specter workspace push WS DIR [--message TEXT] [--delete]   put a folder's files in it; --delete removes all others
specter workspace records WS COLLECTION [--run RUN]
specter workspace artifacts WS [--run RUN]
specter workspace artifact WS ID [-o FILE]
specter workspace work WS [--run RUN]                who has claimed or finished what
specter secret set NAME KEY [--allow-short]          store a value, read from standard input
specter secret show NAME                             its keys and which have a value; never the values
specter secret check NAME                            whether its derived keys can be built
specter tools list SERVER                            what a tool server offers, and whether it has changed
specter tools test SERVER                            start it once, and show its tools
specter tools accept SERVER [TOOL...] [--dry-run]    let agents use tools that it describes differently now
specter audit list [--run RUN] [--task ID] [--action A] [--actor A] [--outcome O] [--since TIME] [--until TIME]
specter audit show ID

Commands that use the server take --project NAME. The server and token come from
SPECTER_SERVER and SPECTER_TOKEN, or from the .specter folder that specterd dev writes.
`

// usageError is a command written wrongly, rather than one that failed.
type usageError string

func (e usageError) Error() string { return string(e) }

// silent is a failure that has been explained already.
var silent = errors.New("")

type cli struct {
	in       io.Reader
	out, err io.Writer
	raw      io.Writer // for the bytes of files
	project  string
	client   *client.Client
}

// Main runs a command. It returns 0 for success, 1 if the command or run
// failed, and 2 if the command is written wrongly.
func Main(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := &cli{in: stdin, out: cleaner{stdout}, err: cleaner{stderr}, raw: stdout}
	err := c.run(args)
	var usage usageError
	var refused *control.Error
	switch {
	case err == nil:
		return 0
	case errors.As(err, &usage):
		fmt.Fprintf(c.err, "specter: %s\nRun `specter help` to see the commands.\n", err)
		return 2
	case errors.Is(err, silent):
	case errors.As(err, &refused) && len(refused.Fields) > 0:
		for _, p := range refused.Fields {
			fmt.Fprintln(c.err, p)
		}
	default:
		fmt.Fprintln(c.err, "specter:", err)
	}
	return 1
}

func (c *cli) run(args []string) error {
	if len(args) == 0 {
		return usageError("name a command")
	}
	switch args[0] {
	case "help", "-h", "--help":
		_, err := io.WriteString(c.out, help)
		return err
	case "apply":
		return c.apply(args[1:])
	case "lint":
		return c.lint(args[1:])
	case "get":
		return c.get(args[1:])
	case "delete":
		return c.delete(args[1:])
	case "run":
		return c.runs(args[1:])
	case "agent":
		return c.agent(args[1:])
	case "task":
		return c.task(args[1:])
	case "contacts":
		return c.contacts(args[1:])
	case "can-send":
		return c.canSend(args[1:])
	case "dead-letters":
		return c.deadLetters(args[1:])
	case "usage":
		return c.usage(args[1:])
	case "workspace":
		return c.workspace(args[1:])
	case "secret":
		return c.secret(args[1:])
	case "tools":
		return c.tools(args[1:])
	case "audit":
		return c.audit(args[1:])
	}
	return usageError(fmt.Sprintf("there is no command %q", args[0]))
}

// parse reads flags, which may come after other arguments, and checks how many
// other arguments there are. Everything after -- is an argument.
func (c *cli) parse(args []string, names string, least, most int, define func(*flag.FlagSet)) ([]string, error) {
	f := flag.NewFlagSet("", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&c.project, "project", spec.DefaultProject, "")
	if define != nil {
		define(f)
	}
	var rest []string
	for len(args) > 0 {
		if err := f.Parse(args); err != nil {
			return nil, usageError(err.Error())
		}
		left := f.Args()
		if used := len(args) - len(left); used > 0 && args[used-1] == "--" {
			rest = append(rest, left...)
			break
		}
		if len(left) == 0 {
			break
		}
		rest, args = append(rest, left[0]), left[1:]
	}
	if len(rest) < least || len(rest) > most {
		return nil, usageError("give " + names)
	}
	if !spec.ValidName(c.project) {
		return nil, usageError(fmt.Sprintf("%q is not a project name", c.project))
	}
	return rest, nil
}

// call uses the API. Paths that start with a slash are complete; others are
// within the project.
func (c *cli) call(method, path string, body, into any) error {
	if err := c.connect(); err != nil {
		return err
	}
	return c.client.Do(context.Background(), method, c.address(path), body, into)
}

func (c *cli) connect() (err error) {
	if c.client == nil {
		c.client, err = client.FromEnv()
	}
	return err
}

func (c *cli) address(path string) string {
	if !strings.HasPrefix(path, "/") {
		path = "/v1/projects/" + c.project + "/" + path
	}
	return path
}

// object is an object as the API shows it.
type object struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name      string    `json:"name"`
		Revision  int64     `json:"revision"`
		UpdatedAt time.Time `json:"updatedAt"`
	} `json:"metadata"`
	Spec   json.RawMessage    `json:"spec"`
	Status *control.RunStatus `json:"status"`
}

type items[T any] struct {
	Items []T `json:"items"`
}

// name checks a name before it becomes part of an address.
func name(s string) (string, error) {
	if !spec.ValidName(s) {
		return "", usageError(fmt.Sprintf("%q is not a name", s))
	}
	return s, nil
}

// table prints rows in columns. Values cannot add rows or columns, but may be indented.
func (c *cli) table(rows [][]string) {
	w := tabwriter.NewWriter(c.out, 0, 4, 2, ' ', 0)
	for _, row := range rows {
		for i, v := range row {
			indent := v[:len(v)-len(strings.TrimLeft(v, " "))]
			row[i] = indent + strings.Join(strings.Fields(clean(v)), " ")
		}
		fmt.Fprintln(w, strings.Join(row, "\t"))
	}
	w.Flush()
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds ago", max(0, int(d.Seconds())))
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// toYAML rewrites JSON as YAML, keeping the order of fields.
func toYAML(b []byte) ([]byte, error) {
	var n yaml.Node
	if err := yaml.Unmarshal(b, &n); err != nil {
		return nil, err
	}
	var plain func(*yaml.Node)
	plain = func(n *yaml.Node) {
		n.Style = 0
		for _, c := range n.Content {
			plain(c)
		}
	}
	plain(&n)
	var out strings.Builder
	e := yaml.NewEncoder(&out)
	e.SetIndent(2)
	if err := e.Encode(&n); err != nil {
		return nil, err
	}
	return []byte(out.String()), nil
}

// clean removes characters that could control the terminal, because much of
// what is printed was written by a model.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s)
}

type cleaner struct{ w io.Writer }

func (c cleaner) Write(p []byte) (int, error) {
	if _, err := io.WriteString(c.w, clean(string(p))); err != nil {
		return 0, err
	}
	return len(p), nil
}
