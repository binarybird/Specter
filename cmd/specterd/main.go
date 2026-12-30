// Command specterd runs Specter.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"specter.dev/specter/internal/sandbox"
	"specter.dev/specter/internal/server"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == sandbox.InitArg {
		os.Exit(sandbox.Inside())
	}
	if len(os.Args) < 2 || os.Args[1] != "dev" {
		fmt.Fprintln(os.Stderr, "usage: specterd dev [--data DIR] [--listen ADDRESS] [--database URL] [--script FILE] [--containers ADDRESS]")
		os.Exit(2)
	}
	f := flag.NewFlagSet("specterd dev", flag.ExitOnError)
	data := f.String("data", ".specter", "folder for the token and database")
	listen := f.String("listen", "127.0.0.1:7070", "address to listen on; this machine only")
	database := f.String("database", os.Getenv("SPECTER_DATABASE"), "PostgreSQL URL; empty to run one in the data folder. Prefer SPECTER_DATABASE, because other users can see arguments")
	script := f.String("script", "", "file of replies to use instead of calling models")
	containers := f.String("containers", "", "address of a rootless Docker or Podman, such as unix:///run/user/1000/docker.sock; empty to look for one")
	f.Parse(os.Args[2:])
	if err := run(*data, *listen, *database, *script, *containers); err != nil {
		fmt.Fprintln(os.Stderr, "specterd:", err)
		os.Exit(1)
	}
}

func run(data, listen, database, script, containers string) error {
	o := server.DevOptions{Data: data, Listen: listen, Database: database, Containers: containers, Log: os.Stdout}
	if script != "" {
		replies, err := os.Open(script)
		if err != nil {
			return err
		}
		defer replies.Close()
		o.Script = replies
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return server.Dev(ctx, o)
}
