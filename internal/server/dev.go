package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"specter.dev/specter/internal/actor"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/controller"
	"specter.dev/specter/internal/db"
	"specter.dev/specter/internal/gitrepo"
	"specter.dev/specter/internal/host"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/provider"
	"specter.dev/specter/internal/spec"
)

const mailbox = 1000

type DevOptions struct {
	Data     string    // folder for the token and database
	Listen   string    // a loopback address
	Database string    // empty to run PostgreSQL in Data
	Script   io.Reader // replies to use instead of calling models, or nil
	Log      io.Writer

	Containers string // address of a rootless Docker or Podman; empty to look for one
}

// Dev runs the control plane and one host in this process until ctx ends.
func Dev(ctx context.Context, o DevOptions) (err error) {
	h, _, err := net.SplitHostPort(o.Listen)
	if err != nil {
		return fmt.Errorf("listen address %q: %w", o.Listen, err)
	}
	// There is no TLS here, so the token must not cross a network.
	if ip := net.ParseIP(h); h != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return fmt.Errorf("specterd dev listens on this machine only: use 127.0.0.1, not %q", h)
	}
	providers := provider.New
	if o.Script != nil {
		script, err := model.LoadScript(o.Script)
		if err != nil {
			return err
		}
		providers = func(spec.ModelEndpoint) (model.Provider, error) { return script, nil }
	}
	if err := os.MkdirAll(o.Data, 0o700); err != nil {
		return err
	}
	if err := gitrepo.Check(ctx); err != nil {
		return err
	}
	if o.Database == "" {
		fmt.Fprintln(o.Log, "starting PostgreSQL; the first start on a machine downloads it")
		url, stop, err := db.Embedded(ctx, filepath.Join(o.Data, "postgres"))
		if err != nil {
			return err
		}
		defer stop()
		o.Database = url
	}
	if err := db.Migrate(ctx, o.Database); err != nil {
		return fmt.Errorf("prepare the database: %w", err)
	}
	pool, err := db.Open(ctx, o.Database)
	if err != nil {
		return fmt.Errorf("open the database: %w", err)
	}
	defer pool.Close()
	c := control.New(pool, o.Data)
	log := slog.New(c.LogHandler(slog.NewTextHandler(o.Log, nil)))
	c.Log = log
	if err := c.Open(ctx); err != nil {
		return err
	}

	tokenFile := filepath.Join(o.Data, "token")
	_, statErr := os.Stat(tokenFile)
	token, err := db.Secret(tokenFile)
	if err != nil {
		return err
	}
	if errors.Is(statErr, os.ErrNotExist) {
		if err := c.RecordAccess(ctx, control.Caller{Actor: admin}, "token.created"); err != nil {
			return err
		}
	}

	servers, closeServers, err := openContainers(ctx, o.Containers, token, log)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, closeServers()) }()

	l, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return err
	}
	defer l.Close()
	system, err := actor.NewErgo("specter", mailbox)
	if err != nil {
		return err
	}
	agents := host.New(host.Options{Control: c, Providers: providers, System: system, Servers: servers, Log: log})
	api := &http.Server{Handler: New(c, token, agents.Wake, log, servers), ReadHeaderTimeout: 10 * time.Second}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- api.Serve(l)
		cancel()
	}()
	// The address goes to a file too, so that the CLI finds it.
	address := "http://" + l.Addr().String()
	if err := os.WriteFile(filepath.Join(o.Data, "address"), []byte(address+"\n"), 0o600); err != nil {
		return err
	}
	fmt.Fprintf(o.Log, "listening on %s\n", address)

	moved := make(chan error, 1)
	go func() { moved <- controller.New(c, log).Run(ctx) }()
	err = agents.Run(ctx) // returns when ctx ends
	err = errors.Join(err, <-moved)
	stop, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	api.Shutdown(stop)
	if serveErr := <-served; !errors.Is(serveErr, http.ErrServerClosed) {
		err = errors.Join(err, serveErr)
	}
	return err
}
