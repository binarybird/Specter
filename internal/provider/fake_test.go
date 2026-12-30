package provider

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

const testKey = "sk-the-very-secret-key"

// fake is a provider's server. It answers each request with the next reply,
// and the last one again once they run out.
type fake struct {
	*httptest.Server
	mu      sync.Mutex
	replies []http.HandlerFunc
	bodies  []string
	headers []http.Header
	paths   []string
}

func serve(t *testing.T, replies ...http.HandlerFunc) *fake {
	t.Helper()
	f := &fake{replies: replies}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.bodies, f.headers, f.paths = append(f.bodies, string(b)), append(f.headers, r.Header.Clone()), append(f.paths, r.URL.Path)
		next := f.replies[0]
		if len(f.replies) > 1 {
			f.replies = f.replies[1:]
		}
		f.mu.Unlock()
		next(w, r)
	}))
	t.Cleanup(func() {
		f.CloseClientConnections()
		f.Close()
	})
	return f
}

func (f *fake) body(t *testing.T, i int) map[string]any {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if i >= len(f.bodies) {
		t.Fatalf("only %d requests", len(f.bodies))
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(f.bodies[i]), &v); err != nil {
		t.Fatalf("request %d is not JSON: %v\n%s", i, err, f.bodies[i])
	}
	return v
}

func (f *fake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.bodies)
}

func status(code int, body string, headers ...string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		for i := 0; i < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	}
}

// stream sends text as server-sent events, then ends as usual, or as then does.
func stream(text string, then ...func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, text)
		w.(http.Flusher).Flush()
		for _, f := range then {
			f(w, r)
		}
	}
}

func hangUp(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }
func hold(_ http.ResponseWriter, r *http.Request) {
	select {
	case <-r.Context().Done():
	case <-time.After(10 * time.Second):
	}
}

func adapter(t *testing.T, kind, url string) model.Provider {
	t.Helper()
	p, err := New(spec.ModelEndpoint{Provider: kind, URL: url, Models: []spec.EndpointModel{{Name: "m", ContextWindow: 1000}}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// failure checks that err is a Failure that shows neither the key nor a request.
func failure(t *testing.T, err error) *model.Failure {
	t.Helper()
	var f *model.Failure
	if !errors.As(err, &f) {
		t.Fatalf("not a failure: %v", err)
	}
	if s := f.Message + f.Error(); f.Message == "" || strings.Contains(s, testKey) || strings.Contains(s, "What is new") {
		t.Errorf("message %q", s)
	}
	return f
}

func sameJSON(t *testing.T, got any, want string) {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(want), &v); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	var g any
	json.Unmarshal(b, &g)
	if !reflect.DeepEqual(g, v) {
		w, _ := json.MarshalIndent(v, "", " ")
		b, _ = json.MarshalIndent(g, "", " ")
		t.Errorf("got\n%s\nwant\n%s", b, w)
	}
}

var schema = json.RawMessage(`{"type":"object","additionalProperties":false,"required":["q"],"properties":{"q":{"type":"string","minLength":1}},"$defs":{"x":{"type":"null"}}}`)

func first() model.Request {
	return model.Request{Model: "m", System: "Be useful.", Key: model.NewKey(testKey),
		Messages: []model.Message{{Role: "user", Text: "What is new?"}}, Tools: []model.Tool{{Name: "look", Description: "Looks.", Schema: schema}}}
}

// grow sends 20 requests, each with the replies so far and what a host adds,
// and checks that each begins with the one before.
func grow(t *testing.T, f *fake, p model.Provider, opening ...string) {
	t.Helper()
	r := first()
	var before map[string]any
	for i := range 20 {
		m, _, err := p.Call(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		m.Role = "assistant"
		b, _ := json.Marshal(m) // as it is stored
		m = model.Message{}
		json.Unmarshal(b, &m)
		r.Messages = append(r.Messages, m)
		for _, c := range m.ToolCalls {
			res := model.ToolResult{CallID: c.ID, Text: fmt.Sprint("result ", i)}
			if i%5 == 0 {
				res.Error = "NotFound"
			} else if i%2 == 0 {
				res.Images = []model.Image{{Type: "image/png", Bytes: []byte(c.ID)}}
			}
			r.Messages = append(r.Messages, model.Message{Role: "tool", ToolResults: []model.ToolResult{res}})
		}
		if i%3 == 0 {
			r.Messages = append(r.Messages, model.Message{Role: "user", Text: "Message m1"}, model.Message{Role: "user", Text: "Budget warning"})
		}
		now := f.body(t, i)
		if before != nil {
			for _, k := range opening {
				if !reflect.DeepEqual(before[k], now[k]) {
					t.Errorf("request %d changed %s", i, k)
				}
			}
			old, all := before["messages"].([]any), now["messages"].([]any)
			if len(all) <= len(old) || !reflect.DeepEqual(old, all[:len(old)]) {
				t.Errorf("request %d changed earlier messages", i)
			}
		}
		before = now
	}
}
