// Command specter controls Specter.
package main

import (
	"os"

	"specter.dev/specter/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }
