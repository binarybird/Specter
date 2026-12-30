// Package mcp talks to one MCP server. What a server says is untrusted: it is
// limited in size here, and scrubbed where it is stored.
package mcp

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gowebpki/jcs"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/secret"
)

const (
	maxMessage     = 16 << 20 // one line or event
	maxTools       = 1000
	maxDescription = 16 << 10
	maxSchema      = 256 << 10
	maxImages      = 8
	maxError       = 2 << 10

	notDelivered = -32005 // how the library marks failures of the connection, in the form of an answer
)

// Definition is a tool as its server describes it.
type Definition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

// Hash names exactly this description and schema.
func (d Definition) Hash() string {
	b, _ := json.Marshal(d)
	if c, err := jcs.Transform(b); err == nil {
		b = c
	}
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

type Result struct {
	Text   string
	Images []Image
	Failed bool // the tool says so itself
}

type Image struct {
	Type string
	Data []byte
}

// Error is a call without an answer. If it was sent, it may have taken effect.
type Error struct {
	Sent bool
	Err  error
}

func (e *Error) Error() string { return e.Err.Error() }
func (e *Error) Unwrap() error { return e.Err }

// Session is a connection to a server that has answered.
type Session struct {
	s       *sdk.ClientSession
	changed chan struct{}
	known   *secret.Scrubber
	close   func()
	remote  bool
	once    sync.Once
}

// Local connects to a server over its standard output and input. ctx limits
// only the start. Known secrets are taken out of errors and descriptions.
func Local(ctx context.Context, out io.ReadCloser, in io.WriteCloser, known *secret.Scrubber) (*Session, error) {
	return connect(ctx, &sdk.IOTransport{Reader: out, Writer: in, MaxLineLength: maxMessage}, known, func() {
		in.Close()
		out.Close()
	})
}

// Remote connects to a server by address, and sends the headers with every
// request. It follows no redirects, since headers may hold secrets.
func Remote(ctx context.Context, url string, headers map[string]model.Key, known *secret.Scrubber) (*Session, error) {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	c := &http.Client{Transport: withHeaders{t, headers}, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		return errors.New("the server redirects, which is not followed; use the final address")
	}}
	s, err := connect(ctx, &sdk.StreamableClientTransport{Endpoint: url, HTTPClient: c, MaxRetries: -1, DisableStandaloneSSE: true, MaxEventSize: maxMessage}, known, t.CloseIdleConnections)
	if err != nil {
		return nil, err
	}
	s.remote = true
	return s, nil
}

type withHeaders struct {
	http.RoundTripper
	headers map[string]model.Key
}

func (t withHeaders) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for name, value := range t.headers {
		r.Header.Set(name, value.Value())
	}
	d, _ := r.Context().Value(deliveryKey{}).(*delivery)
	if d != nil && !isCall(r) { // such as the notice that the call is cancelled
		d = nil
	}
	if d != nil {
		d.reached.Store(true) // unless it turns out otherwise
	}
	res, err := t.RoundTripper.RoundTrip(r)
	if err != nil {
		if d != nil && neverSent(err) {
			d.reached.Store(false)
		}
		return nil, err
	}
	if d != nil && res.StatusCode == http.StatusNotFound && r.Header.Get("Mcp-Session-Id") != "" {
		d.reached.Store(false) // the server has forgotten the session, and turns the call away
	}
	// The library limits each event of a stream, but nothing else.
	if typ, _, _ := mime.ParseMediaType(res.Header.Get("Content-Type")); typ != "text/event-stream" {
		res.Body = http.MaxBytesReader(nil, res.Body, maxMessage)
	}
	return res, nil
}

// delivery tells whether a call may have reached a remote server. The library's
// errors do not, since one message that fails can end all calls.
type delivery struct{ reached atomic.Bool }

type deliveryKey struct{}

func isCall(r *http.Request) bool {
	if r.GetBody == nil {
		return true
	}
	b, err := r.GetBody()
	if err != nil {
		return true
	}
	defer b.Close()
	var m struct{ Method string }
	return json.NewDecoder(b).Decode(&m) != nil || m.Method == "tools/call"
}

func connect(ctx context.Context, t sdk.Transport, known *secret.Scrubber, end func()) (*Session, error) {
	s := &Session{known: known, changed: make(chan struct{}, 1), close: end}
	// Without capabilities and handlers, a server's requests for model output,
	// user input or files are refused.
	c := sdk.NewClient(&sdk.Implementation{Name: "specter", Version: "v1alpha1"}, &sdk.ClientOptions{
		Capabilities:   &sdk.ClientCapabilities{},
		MultiRoundTrip: &sdk.MultiRoundTripOptions{Disabled: true},
		ToolListChangedHandler: func(context.Context, *sdk.ToolListChangedRequest) {
			select {
			case s.changed <- struct{}{}:
			default:
			}
		},
	})
	// A stuck read ends only when its connection does.
	stop := context.AfterFunc(ctx, end)
	var err error
	s.s, err = c.Connect(ctx, t, nil)
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		if s.s != nil {
			go s.s.Close()
		}
		end()
		return nil, s.short(err)
	}
	return s, nil
}

// short makes an error fit to show. Secrets go first, because half of one would
// not be recognized later.
func (s *Session) short(err error) error {
	text, changed := s.known.Text(err.Error())
	if len(text) > maxError {
		text, changed = strings.ToValidUTF8(text[:maxError], "")+"…", true
	}
	if !changed {
		return err
	}
	return shown{text, err}
}

// shown is an error with another text.
type shown struct {
	text  string
	cause error
}

func (e shown) Error() string { return e.text }
func (e shown) Unwrap() error { return e.cause }

// Tools lists all tools, by name. Those that no model could be given, or that
// the database cannot hold, are left out.
func (s *Session) Tools(ctx context.Context) ([]Definition, error) {
	var all []Definition
	seen := map[string]bool{}
	for t, err := range s.s.Tools(ctx, nil) {
		if err != nil {
			return nil, s.short(err)
		}
		if len(seen) == maxTools {
			return nil, fmt.Errorf("the server has more than %d tools", maxTools)
		}
		schema, err := json.Marshal(t.InputSchema)
		if err != nil || seen[t.Name] {
			return nil, s.short(fmt.Errorf("the server describes the tool %q badly", t.Name))
		}
		seen[t.Name] = true
		if len(schema) > maxSchema || string(schema) == "null" || strings.Contains(t.Name, "\x00") || bytes.Contains(schema, []byte(`\u0000`)) {
			continue
		}
		description, _ := s.known.Text(strings.ReplaceAll(t.Description, "\x00", ""))
		if len(description) > maxDescription {
			description = strings.ToValidUTF8(description[:maxDescription], "") + "…"
		}
		all = append(all, Definition{t.Name, description, schema})
	}
	slices.SortFunc(all, func(a, b Definition) int { return cmp.Compare(a.Name, b.Name) })
	return all, nil
}

// Changed gets a value when the server says that its tools have changed.
func (s *Session) Changed() <-chan struct{} { return s.changed }

// Call runs a tool. An error is an *Error.
func (s *Session) Call(ctx context.Context, tool string, args json.RawMessage) (Result, error) {
	var d *delivery
	if s.remote {
		d = &delivery{}
		ctx = context.WithValue(ctx, deliveryKey{}, d)
	}
	r, err := s.s.CallTool(ctx, &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		if answered := (*jsonrpc.Error)(nil); errors.As(err, &answered) && answered.Code != notDelivered && ctx.Err() == nil && !errors.Is(err, sdk.ErrConnectionClosed) {
			return Result{Text: s.short(errors.New(answered.Message)).Error(), Failed: true}, nil
		}
		return Result{}, &Error{Sent: d == nil || d.reached.Load(), Err: s.short(err)}
	}
	if r.NeedsInput() {
		return Result{Text: "The tool asks for input from a person or a model, which is not supported.", Failed: true}, nil
	}
	out := Result{Failed: r.IsError}
	var text []string
	left := 0
	for _, c := range r.Content {
		switch c := c.(type) {
		case *sdk.TextContent:
			text = append(text, c.Text)
		case *sdk.ImageContent:
			if len(out.Images) == maxImages {
				left++
				continue
			}
			out.Images = append(out.Images, Image{c.MIMEType, c.Data})
		case *sdk.AudioContent:
			text = append(text, fmt.Sprintf("(audio of type %s, %d bytes, left out)", c.MIMEType, len(c.Data)))
		case *sdk.ResourceLink:
			text = append(text, strings.TrimSpace(c.Name+" "+c.URI))
		case *sdk.EmbeddedResource:
			switch {
			case c.Resource == nil:
			case c.Resource.Blob != nil:
				text = append(text, fmt.Sprintf("(%s of type %s, %d bytes, left out)", c.Resource.URI, c.Resource.MIMEType, len(c.Resource.Blob)))
			default:
				text = append(text, c.Resource.Text)
			}
		}
	}
	if left > 0 {
		text = append(text, fmt.Sprintf("(%d more images left out)", left))
	}
	if len(text) == 0 && r.StructuredContent != nil {
		if b, err := json.Marshal(r.StructuredContent); err == nil {
			text = append(text, string(b))
		}
	}
	out.Text = strings.Join(text, "\n")
	return out, nil
}

// neverSent reports whether a request certainly did not reach the server.
func neverSent(err error) bool {
	var op *net.OpError
	var dns *net.DNSError
	return errors.As(err, &dns) || errors.As(err, &op) && op.Op == "dial"
}

// Close ends the connection, without waiting long for a server that is stuck.
func (s *Session) Close() error {
	s.once.Do(func() {
		done := make(chan struct{})
		go func() {
			s.s.Close()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
		s.close()
	})
	return nil
}
