// Package apitest checks in tests that a server does what api/openapi.json says.
package apitest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"specter/api"
)

type operation struct {
	OperationID string `json:"operationId"`
	Parameters  []struct {
		Name string `json:"name"`
		In   string `json:"in"`
	} `json:"parameters"`
	RequestBody struct {
		Content map[string]media `json:"content"`
	} `json:"requestBody"`
	Responses map[string]struct {
		Description string           `json:"description"`
		Content     map[string]media `json:"content"`
	} `json:"responses"`
}

type media struct {
	Schema json.RawMessage `json:"schema"`
}

var (
	load = sync.OnceValue(func() (f struct {
		operations map[string]operation // by pattern
		mux        *http.ServeMux
		schemas    map[string]any
	}) {
		var doc struct {
			Paths      map[string]map[string]operation
			Components struct{ Schemas map[string]any }
		}
		if err := json.Unmarshal(api.OpenAPI, &doc); err != nil {
			panic(err)
		}
		f.operations, f.mux, f.schemas = map[string]operation{}, http.NewServeMux(), doc.Components.Schemas
		for path, item := range doc.Paths {
			for method, op := range item {
				pattern := strings.ToUpper(method) + " " + path
				f.operations[pattern] = op
				f.mux.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {})
			}
		}
		return f
	})
	mu       sync.Mutex
	resolved = map[string]*jsonschema.Resolved{}
	tried    = map[string]bool{} // operation and "ok" or "error"
)

// Untried lists the operations that no test of this program has used both
// with success and with an error.
func Untried() (all []string) {
	mu.Lock()
	defer mu.Unlock()
	for _, op := range load().operations {
		for _, how := range []string{"ok", "error"} {
			if !tried[op.OperationID+" "+how] {
				all = append(all, op.OperationID+" "+how)
			}
		}
	}
	slices.Sort(all)
	return all
}

// matches checks a JSON value against a schema of the file, and allows no
// fields that the file does not name.
func matches(schema json.RawMessage, value []byte) error {
	mu.Lock()
	r := resolved[string(schema)]
	mu.Unlock()
	if r == nil {
		var root map[string]any
		if err := json.Unmarshal(schema, &root); err != nil {
			return err
		}
		root["$defs"] = load().schemas
		b, err := json.Marshal(strict(root))
		if err != nil {
			return err
		}
		var s jsonschema.Schema
		if err := json.Unmarshal(bytes.ReplaceAll(b, []byte("#/components/schemas/"), []byte("#/$defs/")), &s); err != nil {
			return err
		}
		if r, err = s.Resolve(nil); err != nil {
			return err
		}
		mu.Lock()
		resolved[string(schema)] = r
		mu.Unlock()
	}
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return err
	}
	return r.Validate(v)
}

func strict(v any) any {
	switch v := v.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, e := range v {
			out[k] = strict(e)
		}
		if _, isMap := v["properties"].(map[string]any); isMap && v["type"] == "object" {
			out["additionalProperties"] = false
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = strict(e)
		}
		return out
	}
	return v
}

var code = regexp.MustCompile("`(\\w+)`")

// Check says how an exchange differs from the file.
func Check(r *http.Request, sent []byte, status int, header http.Header, body []byte) error {
	_, pattern := load().mux.Handler(r)
	op, ok := load().operations[pattern]
	if !ok {
		if status == http.StatusOK {
			return fmt.Errorf("the file has no such operation")
		}
		return nil
	}
	how := "error"
	if status == http.StatusOK {
		how = "ok"
	}
	mu.Lock()
	tried[op.OperationID+" "+how] = true
	mu.Unlock()
	answer, ok := op.Responses[strconv.Itoa(status)]
	if !ok {
		return fmt.Errorf("the file has no status %d", status)
	}
	kind := header.Get("Content-Type")
	m, ok := answer.Content[kind]
	if !ok {
		return fmt.Errorf("the file has no answer of type %q", kind)
	}
	if status != http.StatusOK {
		var e api.Error
		json.Unmarshal(body, &e)
		if !slices.ContainsFunc(code.FindAllStringSubmatch(answer.Description, -1), func(m []string) bool { return m[1] == e.Code }) {
			return fmt.Errorf("the file does not name the code %s for status %d", e.Code, status)
		}
	}
	switch kind {
	case "application/json":
		if err := matches(m.Schema, body); err != nil {
			return fmt.Errorf("the answer: %w", err)
		}
	case "application/x-ndjson":
		for line := range bytes.Lines(body) {
			if err := matches(m.Schema, line); err != nil {
				return fmt.Errorf("a line: %w", err)
			}
		}
	}
	if status != http.StatusOK {
		return nil // what was sent may be wrong
	}
	for name := range r.URL.Query() {
		if !slices.ContainsFunc(op.Parameters, func(p struct {
			Name string `json:"name"`
			In   string `json:"in"`
		}) bool {
			return p.In == "query" && p.Name == name
		}) {
			return fmt.Errorf("the file has no parameter %s", name)
		}
	}
	if m, ok := op.RequestBody.Content["application/json"]; ok {
		if err := matches(m.Schema, sent); err != nil {
			return fmt.Errorf("the request: %w", err)
		}
	}
	return nil
}

// Server serves h until the test ends, and fails the test where h and the file
// disagree.
func Server(t testing.TB, h http.Handler) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, err := io.ReadAll(r.Body)
		if err != nil {
			panic(http.ErrAbortHandler)
		}
		r.Body = io.NopCloser(bytes.NewReader(sent))
		seen := &recorder{ResponseWriter: w, status: http.StatusOK}
		h.ServeHTTP(seen, r)
		if err := Check(r, sent, seen.status, w.Header(), seen.body.Bytes()); err != nil {
			t.Errorf("%s %s: %v\n%.2000s", r.Method, r.URL, err, seen.body.Bytes())
		}
	}))
	t.Cleanup(s.Close)
	return s
}

type recorder struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	r.body.Write(b)
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
