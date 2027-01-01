// Command consumer is the smallest console: it lists the runs of a project. It
// is a module of its own, as a console of somebody else would be.
package main

import (
	"context"
	"fmt"
	"os"

	"specter/api"
	"specter/client"
)

func main() {
	if err := list(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, api.Code(err), err)
		os.Exit(1)
	}
}

func list(ctx context.Context) error {
	c, err := client.FromEnv()
	if err != nil {
		return err
	}
	runs, err := c.Project("default").ListRuns(ctx)
	for _, r := range runs {
		fmt.Println(r.Metadata.Name, r.Status.Phase)
	}
	return err
}
