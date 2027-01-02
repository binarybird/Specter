// Command specter-console is a live view of everything that Specter runs, in
// the terminal. It is an ordinary client of Specter's API.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/term"

	"specter-console/ui"
	"specter/client"
)

const help = `specter-console [--project NAME]   a live view of everything that Specter runs

Leaving it stops nothing. Press ? in it to see its keys and commands.
The server and token come from SPECTER_SERVER and SPECTER_TOKEN, or from the
.specter folder that specterd dev writes.
`

func main() { os.Exit(start(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func start(args []string, in, out *os.File, errs io.Writer) int {
	f := flag.NewFlagSet("specter-console", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	project := f.String("project", "", "")
	err := f.Parse(args)
	switch {
	case errors.Is(err, flag.ErrHelp) || err == nil && f.NArg() == 1 && f.Arg(0) == "help":
		fmt.Fprint(out, help)
		return 0
	case err == nil && f.NArg() > 0:
		err = fmt.Errorf("it takes no argument %q", f.Arg(0))
	}
	if err != nil {
		fmt.Fprintf(errs, "specter-console: %v\n\n%s", err, help)
		return 2
	}
	if !term.IsTerminal(int(in.Fd())) || !term.IsTerminal(int(out.Fd())) {
		fmt.Fprintln(errs, "specter-console: this needs a terminal. In a script, use the specter command")
		return 1
	}
	c, err := client.FromEnv()
	if err == nil {
		// A terminal that closes must not leave the console running.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM)
		defer stop()
		if err = ui.Run(ctx, c, *project, in, out); ctx.Err() != nil {
			return 1
		}
	}
	if err != nil {
		fmt.Fprintln(errs, "specter-console:", err)
		return 1
	}
	return 0
}
