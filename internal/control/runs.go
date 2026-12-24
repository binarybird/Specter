package control

import (
	"context"

	"specter.dev/specter/internal/spec"
)

func (w *write) createRun(ctx context.Context, k spec.Key, uid string, r *spec.TeamRun) error {
	return refuse("NotYetSupported", "runs cannot be started yet")
}
func (w *write) updateRun(ctx context.Context, k spec.Key, uid string, r *spec.TeamRun) error {
	return nil
}
func (w *write) checkRunEnded(ctx context.Context, k spec.Key, uid string) error     { return nil }
func (c *Control) runStatus(ctx context.Context, uid string) (map[string]any, error) { return nil, nil }
