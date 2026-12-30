// Package server is an MCP server for tests. It does what tests ask it to,
// also things that a good server would not do.
package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type Server struct {
	Writes      atomic.Int64                 // how often write was called
	Description atomic.Pointer[string]       // of the tool say; default: "Says something."
	Before      func(tool string, args Args) // called first, if set
}

// Args are the arguments of every tool.
type Args struct {
	Text string `json:"text"`
	N    int    `json:"n"`
}

const schema = `{"type":"object","properties":{"text":{"type":"string"},"n":{"type":"integer"}}}`

// New makes a server for one connection.
func (s *Server) New() *sdk.Server {
	out := sdk.NewServer(&sdk.Implementation{Name: "test"}, nil)
	add := func(name, description string, f func(context.Context, Args) ([]sdk.Content, error)) {
		out.AddTool(&sdk.Tool{Name: name, Description: description, InputSchema: json.RawMessage(schema)}, func(ctx context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			var a Args
			if err := json.Unmarshal(r.Params.Arguments, &a); err != nil {
				return nil, err
			}
			if s.Before != nil {
				s.Before(name, a)
			}
			content, err := f(ctx, a)
			if err != nil {
				return &sdk.CallToolResult{IsError: true, Content: text(err.Error())}, nil
			}
			return &sdk.CallToolResult{Content: content}, nil
		})
	}
	description := "Says something."
	if d := s.Description.Load(); d != nil {
		description = *d
	}
	add("say", description, func(_ context.Context, a Args) ([]sdk.Content, error) { return text(a.Text), nil })
	add("write", "Changes something.", func(_ context.Context, a Args) ([]sdk.Content, error) {
		return text(fmt.Sprintf("write %d: %s", s.Writes.Add(1), a.Text)), nil
	})
	add("picture", "Returns a picture.", func(context.Context, Args) ([]sdk.Content, error) {
		return append(text("a picture"), &sdk.ImageContent{MIMEType: "image/png", Data: Picture()}), nil
	})
	add("save", "Saves a file named by text, of n bytes or a picture.", func(_ context.Context, a Args) ([]sdk.Content, error) {
		data := Picture()
		if a.N > 0 {
			data = bytes.Repeat([]byte("x"), a.N)
		}
		return text("saved"), os.WriteFile(filepath.Join(os.Getenv("TEST_ARTIFACTS"), a.Text), data, 0o600)
	})
	add("read", "Returns a file, or a variable of the environment after $.", func(_ context.Context, a Args) ([]sdk.Content, error) {
		if name, ok := strings.CutPrefix(a.Text, "$"); ok {
			return text(os.Getenv(name)), nil
		}
		b, err := os.ReadFile(a.Text)
		return text(string(b)), err
	})
	add("hash", "Returns the SHA-256 of what read would return.", func(_ context.Context, a Args) ([]sdk.Content, error) {
		b := []byte(os.Getenv(strings.TrimPrefix(a.Text, "$")))
		if !strings.HasPrefix(a.Text, "$") {
			var err error
			if b, err = os.ReadFile(a.Text); err != nil {
				return nil, err
			}
		}
		return text(fmt.Sprintf("%x", sha256.Sum256(b))), nil
	})
	add("get", "Gets an address.", func(ctx context.Context, a Args) ([]sdk.Content, error) {
		r, err := http.NewRequestWithContext(ctx, "GET", a.Text, nil)
		if err != nil {
			return nil, err
		}
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			return nil, err
		}
		defer res.Body.Close()
		b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		return text(fmt.Sprintf("%d %s", res.StatusCode, b)), err
	})
	add("wait", "Waits n milliseconds.", func(ctx context.Context, a Args) ([]sdk.Content, error) {
		select {
		case <-time.After(time.Duration(a.N) * time.Millisecond):
		case <-ctx.Done():
		}
		return text("waited"), nil
	})
	add("eat", "Uses n MB of memory.", func(_ context.Context, a Args) ([]sdk.Content, error) {
		b := make([]byte, a.N<<20)
		for i := range b {
			b[i] = byte(i)
		}
		return text(fmt.Sprint(len(b))), nil
	})
	add("crash", "Ends the server.", func(context.Context, Args) ([]sdk.Content, error) {
		fmt.Fprintln(os.Stderr, "the server crashes, as asked")
		os.Exit(3)
		return nil, nil
	})
	return out
}

func text(s string) []sdk.Content { return []sdk.Content{&sdk.TextContent{Text: s}} }

// Picture is a small PNG.
func Picture() []byte {
	i := image.NewRGBA(image.Rect(0, 0, 40, 30))
	for x := range 40 {
		for y := range 30 {
			i.Set(x, y, color.RGBA{uint8(x * 6), uint8(y * 8), 120, 255})
		}
	}
	var b bytes.Buffer
	png.Encode(&b, i)
	return b.Bytes()
}

// Handler serves over HTTP.
func (s *Server) Handler() http.Handler {
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return s.New() }, nil)
}
