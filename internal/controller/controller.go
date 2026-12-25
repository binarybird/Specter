// Package controller moves runs forward: it starts tasks whose dependencies
// have ended, gives them to agents, and acts on deadlines. It works from what
// is stored and never from what it was told, so a missed signal costs only
// time, and a second copy would do no harm.
package controller

import (
	"context"
	"log/slog"
	"time"
)

type Control interface {
	Changed() <-chan struct{}
	ActiveRuns(ctx context.Context) ([]string, error)
	Reconcile(ctx context.Context, run string, now time.Time) error
	DeleteOldOperations(ctx context.Context, now time.Time) error
}

const (
	interval = 500 * time.Millisecond // between looks without a signal
	quiet    = time.Minute            // between reports of trouble with the same run
)

type Controller struct {
	control Control
	log     *slog.Logger
	logged  map[string]time.Time
	cleaned time.Time
}

func New(c Control, log *slog.Logger) *Controller {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Controller{control: c, log: log, logged: map[string]time.Time{}}
}

// Run looks at every active run after each change, until ctx ends.
func (c *Controller) Run(ctx context.Context) error {
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for ctx.Err() == nil {
		changed := c.control.Changed() // before looking, so that nothing is missed
		c.pass(ctx, time.Now())
		select {
		case <-ctx.Done():
		case <-tick.C:
		case <-changed:
		}
	}
	return nil
}

func (c *Controller) pass(ctx context.Context, now time.Time) {
	for run, t := range c.logged {
		if now.Sub(t) >= quiet {
			delete(c.logged, run)
		}
	}
	if now.Sub(c.cleaned) >= time.Hour {
		c.cleaned = now
		c.report(ctx, "", now, c.control.DeleteOldOperations(ctx, now))
	}
	runs, err := c.control.ActiveRuns(ctx)
	c.report(ctx, "", now, err)
	for _, run := range runs { // one run's trouble does not hold up the others
		c.report(ctx, run, now, c.control.Reconcile(ctx, run, now))
	}
}

func (c *Controller) report(ctx context.Context, run string, now time.Time, err error) {
	if err == nil || ctx.Err() != nil {
		return
	}
	if _, recent := c.logged[run]; !recent {
		c.logged[run] = now
		c.log.Error("cannot move a run forward; will retry", "run", run, "error", err)
	}
}
