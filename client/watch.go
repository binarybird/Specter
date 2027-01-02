package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"specter/api"
)

// WatchOptions narrow down a watch. All of it is optional.
type WatchOptions struct {
	Project string // only for WatchAll
	After   string // the Position of a bookmark, to get only what changed since

	// Connection is called with the cause when a watch that had begun loses its
	// connection, and after each attempt to connect again that fails. It is
	// called with nil before the first event that comes after that.
	Connection func(error)
}

// WatchAll follows all changes, and gives each event to fn: a reset, then
// everything there is, then what changes. It goes on until ctx ends, fn returns
// an error, or the server refuses for good. If the connection breaks, it
// connects again and goes on from the last bookmark. If that is too old, there
// is another reset. Events may come twice.
func (c *Client) WatchAll(ctx context.Context, o WatchOptions, fn func(api.Event) error) error {
	return watch(ctx, c, "/v1/watch", o, func(e api.Event) string { return e.Position }, fn)
}

// WatchRun follows a run as WatchAll does. Each change comes with the whole run.
func (p *Project) WatchRun(ctx context.Context, name string, o WatchOptions, fn func(api.RunEvent) error) error {
	path, err := p.path("teamruns", name, "watch")
	if err != nil {
		return err
	}
	o.Project = ""
	return watch(ctx, p.client, path, o, func(e api.RunEvent) string { return e.Position }, fn)
}

// WatchTranscript follows the conversations of an agent as WatchAll does. Each
// change comes with one turn. Every connection is recorded in the audit log.
func (p *Project) WatchTranscript(ctx context.Context, run, agent string, o WatchOptions, fn func(api.TurnEvent) error) error {
	path, err := p.path("teamruns", run, "agents", agent, "transcript", "watch")
	if err != nil {
		return err
	}
	o.Project = ""
	return watch(ctx, p.client, path, o, func(e api.TurnEvent) string { return e.Position }, fn)
}

func watch[T any](ctx context.Context, c *Client, path string, o WatchOptions, position func(T) string, fn func(T) error) error {
	reached, broken := false, false
	for n := 0; ; n++ {
		var stopped error // by fn, or by a line that makes no sense
		// The server says something every 15 seconds, or the connection is dead.
		one, cancel := context.WithCancel(ctx)
		alarm := time.AfterFunc(c.silence, cancel)
		err := c.stream(one, http.MethodGet, withQuery(path, query("project", o.Project, "after", o.After)), func(line json.RawMessage) error {
			alarm.Stop()
			var e T
			if stopped = json.Unmarshal(line, &e); stopped != nil {
				return stopped
			}
			if broken {
				broken = false
				o.Connection(nil)
			}
			if stopped = fn(e); stopped != nil {
				return stopped
			}
			if p := position(e); p != "" {
				o.After = p
			}
			reached, n = true, 0
			alarm.Reset(c.silence)
			return nil
		})
		if !alarm.Stop() || err == nil {
			err = fmt.Errorf("the connection to Specter at %s has ended", c.server)
		}
		cancel()
		if stopped != nil {
			return stopped
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var refused *api.Error
		switch {
		case errors.As(err, &refused) && refused.Code == api.RevisionExpired && o.After != "":
			o.After = ""
			continue
		case refused != nil && refused.Retry != api.RetrySameKey && refused.Retry != api.RetryAfter:
			return err
		case !reached && (refused == nil || n+1 >= attempts):
			return err
		}
		if reached && o.Connection != nil {
			broken = true
			o.Connection(err)
		}
		select {
		case <-time.After(min(c.wait<<min(n, 10), c.longest)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
