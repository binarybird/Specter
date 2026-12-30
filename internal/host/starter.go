package host

import (
	"context"
	"fmt"
	"io"
	"time"

	"specter.dev/specter/internal/mcp"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/sandbox"
	"specter.dev/specter/internal/secret"
)

type starter struct {
	runtime *sandbox.Runtime
	why     error
}

// NewStarter runs local servers in sandboxes. Without a runtime, why says what
// is missing, and only remote servers can be used.
func NewStarter(r *sandbox.Runtime, why error) Starter { return starter{r, why} }

type running struct {
	*mcp.Session
	box       *sandbox.Sandbox // nil for a remote server
	artifacts bool
}

func (s starter) Start(ctx context.Context, o StartOptions) (Running, error) {
	server := o.Server.Spec
	limit := time.Duration(server.StartTimeout)
	var all []secret.Known
	for ref, value := range o.Secrets {
		all = append(all, secret.Known{Name: ref.Name, Value: value.Value()})
	}
	known := secret.NewScrubber(all) // what the server could show
	if server.Remote != nil {
		headers := map[string]model.Key{}
		if auth := server.Remote.Auth; auth != nil {
			if auth.SecretRef != nil {
				headers["Authorization"] = model.NewKey("Bearer " + o.Secrets[*auth.SecretRef].Value())
			}
			for _, h := range auth.Headers {
				headers[h.Name] = o.Secrets[h.SecretRef]
			}
		}
		limited, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		session, err := mcp.Remote(limited, server.Remote.URL, headers, known)
		if err != nil {
			return nil, fmt.Errorf("it cannot be reached: %w", err)
		}
		return &running{Session: session}, nil
	}

	if s.runtime == nil {
		return nil, fmt.Errorf("%w: %v", ErrNoRuntime, s.why)
	}
	image, err := o.Pin(ctx, "")
	if err != nil {
		return nil, err
	}
	fixed := image != ""
	if !fixed {
		image = o.Server.Profile.Image
	}
	// A download may take long, so it is not part of the limit.
	if image, err = s.runtime.Resolve(ctx, image, o.Progress); err != nil {
		return nil, err
	}
	if !fixed {
		mine := image
		if image, err = o.Pin(ctx, image); err != nil {
			return nil, err
		}
		if image != mine { // another conversation was first
			if image, err = s.runtime.Resolve(ctx, image, o.Progress); err != nil {
				return nil, err
			}
		}
	}
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	local := server.Local
	options := sandbox.Options{Profile: *o.Server.Profile, Image: image, Command: local.Command, Args: local.Args, Artifacts: local.Artifacts, Known: known,
		Env: map[string]string{}, Files: map[string][]byte{}}
	for _, e := range local.Secrets {
		value := o.Secrets[e.SecretRef].Value()
		if e.ExposeAs.File != "" {
			options.Files[e.ExposeAs.File] = []byte(value)
		} else {
			options.Env[e.ExposeAs.Env] = value
		}
	}
	box, err := s.runtime.Start(limited, options)
	if err != nil {
		return nil, err
	}
	out, in := box.Stdio()
	session, err := mcp.Local(limited, out, in, known)
	if err != nil {
		time.Sleep(50 * time.Millisecond) // its last words may still be on their way
		log := lastLines(box.Log())
		box.Close()
		if log != "" {
			log = "\nIts log ends with:\n" + log
		}
		if limited.Err() != nil && ctx.Err() == nil {
			return nil, fmt.Errorf("it did not answer within %v%s", server.StartTimeout, log)
		}
		return nil, fmt.Errorf("it does not speak MCP: %w%s", err, log)
	}
	return &running{session, box, local.Artifacts != ""}, nil
}

func (r *running) Collect(ctx context.Context, each func(name string, size int64, r io.Reader) error) error {
	if !r.artifacts {
		return nil
	}
	return r.box.Collect(ctx, each)
}

func (r *running) Events(ctx context.Context) (sandbox.Events, error) {
	if r.box == nil {
		return sandbox.Events{}, nil
	}
	return r.box.Events(ctx)
}

func (r *running) Log() string {
	if r.box == nil {
		return ""
	}
	return r.box.Log()
}

func (r *running) Done() <-chan struct{} {
	if r.box == nil {
		return nil // a remote server's end shows with the next call
	}
	return r.box.Done()
}

func (r *running) Close() error {
	if r.box == nil {
		return r.Session.Close()
	}
	// Ending the sandbox ends the session, however the server behaves.
	err := r.box.Close()
	r.Session.Close()
	return err
}
