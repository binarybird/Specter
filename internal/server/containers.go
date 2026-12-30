package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"

	"specter.dev/specter/internal/host"
	"specter.dev/specter/internal/sandbox"
)

const setup = "Set up a rootless Docker (https://docs.docker.com/engine/security/rootless/) and start specterd again, with --containers ADDRESS if its socket is not in the usual place."

// openContainers finds what runs local tool servers. Without it, everything
// else works, so only an address that was asked for must be right.
func openContainers(ctx context.Context, address, token string, log *slog.Logger) (starter host.Starter, stop func() error, err error) {
	stop = func() error { return nil }
	asked := address != ""
	if !asked {
		if address = sandbox.Find(); address == "" {
			log.Warn("local tool servers will not work, because no rootless container runtime was found. " + setup)
			return host.NewStarter(nil, errors.New("no rootless container runtime was found. "+setup)), stop, nil
		}
	}
	// The label tells this installation's containers from those of others.
	sum := sha256.Sum256([]byte("containers of " + token))
	runtime, err := sandbox.Open(ctx, sandbox.Config{Address: address, Owner: hex.EncodeToString(sum[:8])})
	if err != nil {
		if asked {
			return nil, stop, err
		}
		log.Warn("local tool servers will not work. "+setup, "address", address, "error", err)
		return host.NewStarter(nil, err), stop, nil
	}
	n, err := runtime.Sweep(ctx)
	if err != nil {
		return nil, stop, errors.Join(err, runtime.Close())
	}
	log.Info("local tool servers run in containers", "address", address, "leftoversRemoved", n)
	return host.NewStarter(runtime, nil), runtime.Close, nil
}
