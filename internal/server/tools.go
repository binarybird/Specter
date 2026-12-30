package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/host"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

func (c *call) server() (spec.Key, error) {
	k, err := c.key()
	k.Kind = "ToolServer"
	return k, err
}

func listTools(ctx context.Context, c *call) (any, error) {
	k, err := c.server()
	if err != nil {
		return nil, err
	}
	all, err := c.control.Tools(ctx, k)
	return listOf(all), err
}

func acceptTools(ctx context.Context, c *call) (any, error) {
	k, err := c.server()
	if err != nil {
		return nil, err
	}
	var in struct {
		Tools  map[string]string `json:"tools"` // the hash of each description
		DryRun bool              `json:"dryRun"`
	}
	if err := c.body(&in); err != nil {
		return nil, err
	}
	done, err := c.control.AcceptTools(ctx, c.by, k, in.Tools, in.DryRun)
	return listOf(done), err
}

// Progress is one line of an answer that takes a while. The last has Tools or
// Error.
type Progress struct {
	Step  string      `json:"step,omitempty"`
	Tools []FoundTool `json:"tools,omitempty"`
	Error string      `json:"error,omitempty"`
}

type FoundTool struct {
	Name        string `json:"name"`
	Effect      string `json:"effect"`
	Description string `json:"description"`
}

// stream is an answer in lines, each sent as soon as it is known.
type stream func(send func(any))

func (f stream) send(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/x-ndjson")
	h.Set("Cache-Control", "no-store")
	out, flush := json.NewEncoder(w), http.NewResponseController(w)
	f(func(v any) {
		out.Encode(v)
		flush.Flush()
	})
}

func testServer(ctx context.Context, c *call) (any, error) {
	k, err := c.server()
	if err != nil {
		return nil, err
	}
	s, keys, err := c.control.TestServer(ctx, c.by, k)
	if err != nil {
		return nil, err
	}
	return stream(func(send func(any)) {
		// What a server says may hold a secret.
		clean := func(text string) string {
			text, err := c.control.CleanFor(ctx, k.Project, text)
			if err != nil {
				return "(not shown, because it could not be checked for secrets)"
			}
			return text
		}
		tools, err := tryServer(ctx, c, k.Name, s, keys, func(text string) { send(Progress{Step: clean(text)}) })
		if err != nil {
			send(Progress{Error: clean(err.Error())})
			return
		}
		for i := range tools {
			tools[i].Name, tools[i].Description = clean(tools[i].Name), clean(tools[i].Description)
		}
		send(Progress{Tools: tools})
	}), nil
}

func tryServer(ctx context.Context, c *call, name string, s control.Server, keys map[spec.SecretRef]model.Key, step func(string)) ([]FoundTool, error) {
	if c.starter == nil {
		return nil, host.ErrNoRuntime
	}
	step("Starting " + name)
	began := time.Now()
	r, err := c.starter.Start(ctx, host.StartOptions{Name: name, Server: s, Secrets: keys, Progress: step,
		Pin: func(ctx context.Context, digest string) (string, error) {
			image, err := c.control.PinTested(ctx, s, digest)
			if err == nil && image != "" {
				step("Using the image " + image)
			}
			return image, err
		}})
	if err != nil {
		return nil, err
	}
	defer r.Close()
	step(fmt.Sprintf("It answers after %.1f s", time.Since(began).Seconds()))
	limited, cancel := context.WithTimeout(ctx, time.Duration(s.Spec.StartTimeout))
	defer cancel()
	all, err := r.Tools(limited)
	if err != nil {
		return nil, fmt.Errorf("it does not list its tools: %w", err)
	}
	if len(all) == 0 {
		return nil, errors.New("it has no tools")
	}
	var out []FoundTool
	for _, d := range all {
		out = append(out, FoundTool{d.Name, s.Spec.Tool(d.Name).Effect, d.Description})
	}
	return out, nil
}
