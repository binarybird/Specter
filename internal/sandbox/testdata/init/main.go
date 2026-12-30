// Command init is what tests put into sandboxes instead of specterd.
package main

import (
	"os"

	"specter.dev/specter/internal/sandbox"
)

func main() { os.Exit(sandbox.Inside()) }
