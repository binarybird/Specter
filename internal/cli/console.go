package cli

import (
	"errors"
	"fmt"
	"os/exec"
)

const consoleProgram = "specter-console"

// exitStatus is the failure of a program that has explained it already.
type exitStatus int

func (e exitStatus) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// console starts the console, which is a program of its own: specter knows
// nothing about it but its name.
func (c *cli) console(args []string) error {
	path, err := exec.LookPath(consoleProgram)
	if err != nil {
		return fmt.Errorf("the program %s is not in a folder of your PATH. To build it, run `go build -C console -o ../bin/` in Specter's source, and add bin to your PATH", consoleProgram)
	}
	cmd := exec.Command(path, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = c.in, c.raw, c.rawErr
	err = cmd.Run()
	var ended *exec.ExitError
	if errors.As(err, &ended) {
		return exitStatus(max(1, ended.ExitCode())) // -1 if a signal ended it
	}
	return err
}
