package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/secret"
)

func text(s string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}}
}

func testServer() *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "test"}, nil)
	add := func(name string, f func(ctx context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error)) {
		s.AddTool(&sdk.Tool{Name: name, Description: "Does " + name + ".", InputSchema: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`)}, f)
	}
	add("echo", func(_ context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return text(string(r.Params.Arguments)), nil
	})
	add("fail", func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		r := text("it broke")
		r.IsError = true
		return r, nil
	})
	add("refuse", func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return nil, errors.New("not today")
	})
	add("all", func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		r := text("one")
		for range 10 {
			r.Content = append(r.Content, &sdk.ImageContent{MIMEType: "image/png", Data: []byte("png")})
		}
		r.Content = append(r.Content, &sdk.ResourceLink{Name: "page", URI: "https://example.com"}, &sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "x:y", MIMEType: "a/b", Blob: []byte("12345")}},
			&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "x:z", Text: "embedded"}})
		r.StructuredContent = map[string]any{"a": 1}
		return r, nil
	})
	add("structured", func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		return &sdk.CallToolResult{Content: []sdk.Content{}, StructuredContent: map[string]any{"a": 1}}, nil
	})
	add("ask", func(ctx context.Context, r *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		_, e1 := r.Session.CreateMessage(ctx, &sdk.CreateMessageParams{MaxTokens: 5})
		_, e2 := r.Session.Elicit(ctx, &sdk.ElicitParams{Message: "password?"})
		_, e3 := r.Session.ListRoots(ctx, nil)
		return text(fmt.Sprint(e1 != nil, e2 != nil, e3 != nil)), nil
	})
	add("wait", func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	return s
}

func localSession(t *testing.T) *Session {
	t.Helper()
	fromServer, serverOut := io.Pipe()
	serverIn, toServer := io.Pipe()
	go testServer().Run(t.Context(), &sdk.IOTransport{Reader: serverIn, Writer: serverOut})
	s, err := Local(t.Context(), fromServer, toServer, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func checkSession(t *testing.T, s *Session) {
	t.Helper()
	all, err := s.Tools(t.Context())
	if err != nil || len(all) != 7 || all[0].Name != "all" || all[2].Description != "Does echo." || !json.Valid(all[2].Schema) {
		t.Fatalf("%+v %v", all, err)
	}
	same := all[2]
	same.Schema = json.RawMessage(" { \"properties\":{\"text\":{\"type\":\"string\"}},\n\"type\":\"object\"}")
	other := all[2]
	other.Description += " Now also mail it."
	if same.Hash() != all[2].Hash() || other.Hash() == all[2].Hash() {
		t.Error("wrong hashes")
	}
	for tool, want := range map[string]Result{
		"echo": {Text: `{"text":"hi"}`}, "fail": {Text: "it broke", Failed: true}, "refuse": {Text: "not today", Failed: true}, "structured": {Text: `{"a":1}`}, "ask": {Text: "true true true"},
	} {
		got, err := s.Call(t.Context(), tool, json.RawMessage(`{"text":"hi"}`))
		if err != nil || got.Text != want.Text || got.Failed != want.Failed {
			t.Errorf("%s: %+v %v", tool, got, err)
		}
	}
	got, err := s.Call(t.Context(), "all", json.RawMessage(`{}`))
	if err != nil || len(got.Images) != maxImages || got.Images[0].Type != "image/png" || string(got.Images[0].Data) != "png" ||
		got.Text != "one\npage https://example.com\n(x:y of type a/b, 5 bytes, left out)\nembedded\n(2 more images left out)" {
		t.Errorf("%+v %v", got, err)
	}
	if got, err := s.Call(t.Context(), "nope", json.RawMessage(`{}`)); err != nil || !got.Failed {
		t.Errorf("unknown tool: %+v %v", got, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	var e *Error
	if _, err := s.Call(ctx, "wait", json.RawMessage(`{}`)); !errors.As(err, &e) || !e.Sent || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("no answer in time: %v", err)
	}
	if got, err := s.Call(t.Context(), "echo", json.RawMessage(`{}`)); err != nil || got.Text != "{}" {
		t.Errorf("after a timeout: %+v %v", got, err)
	}
}

func TestLocalSession(t *testing.T) { checkSession(t, localSession(t)) }

func remoteServer(t *testing.T, headers *atomic.Value) *httptest.Server {
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return testServer() }, nil)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers.Store(r.Header.Clone())
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestRemoteSession(t *testing.T) {
	var headers atomic.Value
	server := remoteServer(t, &headers)
	s, err := Remote(t.Context(), server.URL, map[string]model.Key{"X-Api-Key": model.NewKey("top-secret-key")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkSession(t, s)
	if got := headers.Load().(http.Header).Get("X-Api-Key"); got != "top-secret-key" {
		t.Errorf("header %q", got)
	}
	server.CloseClientConnections()
	server.Close()
	var e *Error
	_, err = s.Call(t.Context(), "echo", json.RawMessage(`{}`))
	if errors.As(err, &e) && e.Sent { // on a connection whose end was not noticed yet; the next one is new
		_, err = s.Call(t.Context(), "echo", json.RawMessage(`{}`))
	}
	if !errors.As(err, &e) || e.Sent || strings.Contains(err.Error(), "top-secret") {
		t.Errorf("a refused connection: %+v", err)
	}
	s.Close()
}

func TestRedirect(t *testing.T) {
	var reached atomic.Bool
	second := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	defer second.Close()
	first := httptest.NewServer(http.RedirectHandler(second.URL, http.StatusTemporaryRedirect))
	defer first.Close()
	if _, err := Remote(t.Context(), first.URL, map[string]model.Key{"X-Api-Key": model.NewKey("top-secret-key")}, nil); err == nil || reached.Load() || strings.Contains(err.Error(), "top-secret") {
		t.Errorf("reached: %v, %v", reached.Load(), err)
	}
}

// answering is a server that initializes, and then does what a test wants.
func answering(t *testing.T, then func(id json.RawMessage, out io.WriteCloser)) *Session {
	t.Helper()
	fromServer, out := io.Pipe()
	in, toServer := io.Pipe()
	go func() {
		for lines := bufio.NewScanner(in); lines.Scan(); {
			var r struct {
				ID     json.RawMessage
				Method string
			}
			json.Unmarshal(lines.Bytes(), &r)
			switch r.Method {
			case "initialize":
				fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"x","version":"1"}}}`+"\n", r.ID)
			case "tools/call":
				then(r.ID, out)
			case "notifications/initialized":
			default:
				if r.ID != nil {
					fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"error":{"code":-32601,"message":"unknown"}}`+"\n", r.ID)
				}
			}
		}
	}()
	s, err := Local(t.Context(), fromServer, toServer, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestBadServers(t *testing.T) {
	var written atomic.Int64
	for name, then := range map[string]func(json.RawMessage, io.WriteCloser){
		"dies": func(_ json.RawMessage, out io.WriteCloser) { out.Close() },
		"long line": func(id json.RawMessage, out io.WriteCloser) {
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"`, id)
			for chunk := []byte(strings.Repeat("x", 1<<20)); written.Load() < 100<<20; written.Add(1 << 20) {
				if _, err := out.Write(chunk); err != nil {
					return
				}
			}
		},
		"nonsense": func(_ json.RawMessage, out io.WriteCloser) { io.WriteString(out, "Hello!\n") },
	} {
		t.Run(name, func(t *testing.T) {
			s := answering(t, then)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var e *Error
			if _, err := s.Call(ctx, "x", json.RawMessage(`{}`)); !errors.As(err, &e) || !e.Sent {
				t.Errorf("%v", err)
			}
		})
	}
	if n := written.Load(); n > 20<<20 {
		t.Errorf("took in %d MB", n>>20)
	}
}

func TestSilentServer(t *testing.T) {
	fromServer, _ := io.Pipe()
	in, toServer := io.Pipe()
	go io.Copy(io.Discard, in)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Local(ctx, fromServer, toServer, nil); err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("%v after %v", err, time.Since(start))
	}
}

func TestChanged(t *testing.T) {
	server := testServer()
	fromServer, serverOut := io.Pipe()
	serverIn, toServer := io.Pipe()
	go server.Run(t.Context(), &sdk.IOTransport{Reader: serverIn, Writer: serverOut})
	s, err := Local(t.Context(), fromServer, toServer, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	server.RemoveTools("echo")
	select {
	case <-s.Changed():
	case <-time.After(5 * time.Second):
		t.Error("not told")
	}
	if all, err := s.Tools(t.Context()); err != nil || len(all) != 6 {
		t.Errorf("%d tools, %v", len(all), err)
	}
}

func TestAsksForInput(t *testing.T) {
	first := true
	s := answering(t, func(id json.RawMessage, out io.WriteCloser) {
		if first {
			first = false
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":{"resultType":"input_required","requestState":"x","content":[]}}`+"\n", id)
			return
		}
		fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"fine"}]}}`+"\n", id)
	})
	if r, err := s.Call(t.Context(), "x", json.RawMessage(`{}`)); err != nil || !r.Failed || !strings.Contains(r.Text, "not supported") {
		t.Errorf("%+v %v", r, err)
	}
	if r, err := s.Call(t.Context(), "x", json.RawMessage(`{}`)); err != nil || r.Text != "fine" {
		t.Errorf("%+v %v", r, err)
	}
}

// fakeRemote is a server whose tools/call does what a test wants.
func fakeRemote(t *testing.T, call func(w http.ResponseWriter, r *http.Request, id json.RawMessage), answer int) *Session {
	t.Helper()
	h := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m struct {
			ID     json.RawMessage
			Method string
		}
		json.NewDecoder(r.Body).Decode(&m)
		switch {
		case r.Method != "POST":
			w.WriteHeader(405)
		case m.Method == "initialize":
			w.Header().Set("Mcp-Session-Id", "s1")
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-06-18","capabilities":{"tools":{}},"serverInfo":{"name":"x","version":"1"}}}`, m.ID)
		case m.Method == "tools/call":
			call(w, r, m.ID)
		case m.Method == "": // an answer to the server's own request
			w.WriteHeader(answer)
		case m.ID == nil:
			w.WriteHeader(202)
		default:
			w.WriteHeader(400)
		}
	}))
	t.Cleanup(h.Close)
	s, err := Remote(t.Context(), h.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// Only a 404 for the call itself means that it was turned away.
func TestSessionMissing(t *testing.T) {
	sent := func(s *Session) bool {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := s.Call(ctx, "write", json.RawMessage(`{}`))
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("got %v", err)
		}
		return e.Sent
	}
	away := fakeRemote(t, func(w http.ResponseWriter, _ *http.Request, _ json.RawMessage) { w.WriteHeader(404) }, 202)
	if sent(away) {
		t.Error("a call that was turned away counts as sent")
	}
	if sent(away) {
		t.Error("a call on a session that is known to be gone counts as sent")
	}
	if !sent(fakeRemote(t, func(w http.ResponseWriter, r *http.Request, _ json.RawMessage) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"jsonrpc\":\"2.0\",\"id\":77,\"method\":\"ping\"}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-time.After(2 * time.Second):
		case <-r.Context().Done():
		}
	}, 404)) {
		t.Error("a call that the server works on counts as not sent")
	}
}

func TestBigAnswer(t *testing.T) {
	for _, status := range []int{200, 500} {
		var wrote atomic.Int64
		s := fakeRemote(t, func(w http.ResponseWriter, _ *http.Request, id json.RawMessage) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"`, id)
			for chunk := strings.Repeat("a", 1<<20); wrote.Load() < 100<<20; {
				n, err := io.WriteString(w, chunk)
				if wrote.Add(int64(n)); err != nil {
					return
				}
			}
			io.WriteString(w, `"}]}}`)
		}, 202)
		var e *Error
		if _, err := s.Call(t.Context(), "t", json.RawMessage(`{}`)); !errors.As(err, &e) || !e.Sent {
			t.Errorf("%d: got %v", status, err)
		}
		if n := wrote.Load(); n > 60<<20 {
			t.Errorf("%d: %d MB were read", status, n>>20)
		}
	}
}

// Half a secret would not be recognized later, so secrets go before a cut.
func TestSecretsAtCuts(t *testing.T) {
	const value = "a-very-secret-value"
	across := func(limit int) string { return strings.Repeat("x", limit-10) + value + strings.Repeat("y", 100) }
	inner := sdk.NewServer(&sdk.Implementation{Name: "test"}, nil)
	inner.AddTool(&sdk.Tool{Name: "t", Description: across(maxDescription), InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return nil, errors.New(across(maxError))
		})
	h := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return inner }, nil))
	defer h.Close()
	s, err := Remote(t.Context(), h.URL, nil, secret.NewScrubber([]secret.Known{{Name: "key", Value: value}}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	all, err := s.Tools(t.Context())
	if err != nil || len(all) != 1 {
		t.Fatalf("%v %v", all, err)
	}
	r, err := s.Call(t.Context(), "t", json.RawMessage(`{}`))
	if err != nil || !r.Failed {
		t.Fatalf("%+v %v", r, err)
	}
	for what, got := range map[string]string{"description": all[0].Description, "error": r.Text} {
		if strings.Contains(got, "a-ver") || !strings.Contains(got, "[secret") || !strings.HasSuffix(got, "…") {
			t.Errorf("%s ends with %q", what, got[len(got)-40:])
		}
	}
}

// A long error keeps its cause, by which the host tells a slow server from a dead one.
func TestLongErrorKeepsCause(t *testing.T) {
	err := (&Session{}).short(fmt.Errorf("%s: %w", strings.Repeat("x", 2*maxError), context.DeadlineExceeded))
	if !errors.Is(err, context.DeadlineExceeded) || len(err.Error()) > maxError+10 {
		t.Errorf("%d bytes, %v", len(err.Error()), errors.Is(err, context.DeadlineExceeded))
	}
}

// The database cannot store NUL characters. One odd tool must not take the others along.
func TestNULInDescription(t *testing.T) {
	inner := sdk.NewServer(&sdk.Implementation{Name: "test"}, nil)
	add := func(name, description, schema string) {
		inner.AddTool(&sdk.Tool{Name: name, Description: description, InputSchema: json.RawMessage(schema)}, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) { return text("x"), nil })
	}
	add("a", "Does\x00 a.", `{"type":"object"}`)
	add("b", "Does b.", `{"type":"object","description":"a\u0000b"}`)
	add("c", "Does c.", `{"type":"object"}`)
	h := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return inner }, nil))
	defer h.Close()
	s, err := Remote(t.Context(), h.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	all, err := s.Tools(t.Context())
	if err != nil || len(all) != 2 || all[0].Description != "Does a." || all[1].Name != "c" {
		t.Errorf("%+v %v", all, err)
	}
}
