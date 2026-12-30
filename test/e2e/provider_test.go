package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"specter.dev/specter/internal/model"
)

// modelServer stands in for a provider. It speaks both wire formats, gets its
// replies from a script, and checks requests as strictly as providers do.
type modelServer struct {
	*httptest.Server
	t      *testing.T
	script model.Provider
	reply  func(key string, r model.Request) model.Message // used instead of the script

	mu       sync.Mutex
	keys     map[string]bool // the ones it accepts; any if empty
	requests []seen
}

type seen struct {
	key, path string
	size      int // bytes
	model.Request
}

func serveModel(t *testing.T, script string) *modelServer {
	t.Helper()
	s := &modelServer{t: t, keys: map[string]bool{}}
	if script != "" {
		f, err := os.Open(script)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if s.script, err = model.LoadScript(f); err != nil {
			t.Fatal(err)
		}
	}
	s.Server = httptest.NewServer(s)
	t.Cleanup(s.Close)
	return s
}

// endpoint is the spec of a ModelEndpoint that uses this server.
func (s *modelServer) endpoint(provider, more string) string {
	url := s.URL
	if provider == "openai-compatible" {
		url += "/v1"
	}
	return "spec:\n  provider: " + provider + "\n  url: " + url + "\n" + more
}

func (s *modelServer) accept(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[key] = true
}

func (s *modelServer) seen() []seen {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]seen(nil), s.requests...)
}

func (s *modelServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return // specterd was killed
	}
	q := seen{path: r.URL.Path, size: len(b), key: r.Header.Get("X-Api-Key")}
	if q.key == "" {
		q.key = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	openAI := strings.HasSuffix(r.URL.Path, "/chat/completions")
	if openAI {
		q.Request, err = fromOpenAI(b)
	} else {
		q.Request, err = fromAnthropic(b)
	}
	if err == nil {
		err = matched(q.Messages)
	}
	s.mu.Lock()
	known := len(s.keys) == 0 || s.keys[q.key]
	s.requests = append(s.requests, q)
	s.mu.Unlock()
	refuse := func(status int, kind, message string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]any{"type": "error", "error": map[string]string{"type": kind, "message": message}})
	}
	switch {
	case err != nil:
		s.t.Errorf("a bad request: %v: %s", err, b)
		refuse(400, "invalid_request_error", err.Error())
		return
	case !known:
		refuse(401, "authentication_error", "invalid key")
		return
	}
	m, err := s.answer(r, q)
	if err != nil {
		if r.Context().Err() == nil {
			refuse(400, "invalid_request_error", err.Error())
		}
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	if openAI {
		sendOpenAI(w, m, q.size/4)
	} else {
		sendAnthropic(w, m, q.size/4)
	}
}

var (
	marker = regexp.MustCompile(`\[(\d+) replies so far\]`)
	facts  = regexp.MustCompile(`"id":"a\d+"|"name":"/sources/people\.md"[^}]*"yours":true`)
)

// answer takes the next reply of the script. The script counts the replies in a
// conversation, so a summary says how many it has replaced. It also keeps the
// facts that the script looks for.
func (s *modelServer) answer(r *http.Request, q seen) (model.Message, error) {
	if s.reply != nil {
		return s.reply(q.key, q.Request), nil
	}
	n, all := 0, ""
	for _, m := range q.Messages {
		if m.Role == "assistant" {
			n++
		}
		all += "\n" + m.Text
		for _, res := range m.ToolResults {
			all += "\n" + res.Text
		}
	}
	replaced := 0
	if m := marker.FindStringSubmatch(all); m != nil {
		replaced, _ = strconv.Atoi(m[1])
	}
	if strings.Contains(q.Messages[len(q.Messages)-1].Text, "This conversation is about to be shortened.") {
		return model.Message{Text: fmt.Sprintf("[%d replies so far] %s", n+replaced, strings.Join(facts.FindAllString(all, -1), " "))}, nil
	}
	for range replaced {
		q.Messages = append(q.Messages, model.Message{Role: "assistant"})
	}
	m, _, err := s.script.Call(r.Context(), q.Request)
	return m, err
}

// matched checks that each tool call has one result, directly after it.
func matched(ms []model.Message) error {
	for i, m := range ms {
		open := map[string]bool{}
		for _, c := range m.ToolCalls {
			if c.ID == "" || open[c.ID] {
				return fmt.Errorf("message %d: the ID %q is empty or used twice", i, c.ID)
			}
			open[c.ID] = true
		}
		if i > 0 && m.Role == ms[i-1].Role && m.Role == "assistant" {
			return fmt.Errorf("message %d: two replies in a row", i)
		}
		if len(open) == 0 {
			continue
		}
		if i+1 == len(ms) {
			return fmt.Errorf("message %d: calls without results", i)
		}
		for _, r := range ms[i+1].ToolResults {
			if !open[r.CallID] {
				return fmt.Errorf("message %d: a result for %q, which was not called", i+1, r.CallID)
			}
			delete(open, r.CallID)
		}
		if len(open) > 0 {
			return fmt.Errorf("message %d: no results for %v", i, open)
		}
	}
	return nil
}

func fromAnthropic(b []byte) (r model.Request, err error) {
	var in struct {
		Model     string
		MaxTokens int64 `json:"max_tokens"`
		System    []struct{ Text string }
		Messages  []struct {
			Role    string
			Content []struct {
				Type, Text, ID, Name string
				Input                json.RawMessage
				ToolUseID            string `json:"tool_use_id"`
				IsError              bool   `json:"is_error"`
				Content              []struct {
					Type, Text string
					Source     struct{ Data []byte }
				}
			}
		}
	}
	if err = json.Unmarshal(b, &in); err != nil {
		return r, err
	}
	if in.MaxTokens < 1 || len(in.System) != 1 {
		return r, fmt.Errorf("max_tokens %d, %d system texts", in.MaxTokens, len(in.System))
	}
	r.Model, r.System = in.Model, in.System[0].Text
	for _, m := range in.Messages {
		out := model.Message{Role: m.Role}
		for _, c := range m.Content {
			switch c.Type {
			case "text":
				if out.Text != "" {
					out.Text += "\n"
				}
				out.Text += c.Text
			case "tool_use":
				out.ToolCalls = append(out.ToolCalls, model.ToolCall{ID: c.ID, Name: c.Name, Args: string(c.Input)})
			case "tool_result":
				res := model.ToolResult{CallID: c.ToolUseID}
				for _, p := range c.Content {
					res.Text += p.Text
					if p.Type == "image" {
						if c.IsError || len(p.Source.Data) == 0 {
							return r, fmt.Errorf("an image that is empty, or in a failed result")
						}
						res.Images = append(res.Images, model.Image{Bytes: p.Source.Data})
					}
				}
				out.ToolResults = append(out.ToolResults, res)
			default:
				return r, fmt.Errorf("a block of type %q", c.Type)
			}
		}
		r.Messages = append(r.Messages, out)
	}
	return r, nil
}

func fromOpenAI(b []byte) (r model.Request, err error) {
	var in struct {
		Model    string
		Stream   bool
		Messages []struct {
			Role, Content string
			ToolCallID    string `json:"tool_call_id"`
			ToolCalls     []struct {
				ID       string
				Function struct{ Name, Arguments string }
			} `json:"tool_calls"`
		}
	}
	if err = json.Unmarshal(b, &in); err != nil {
		return r, err
	}
	if !in.Stream || len(in.Messages) < 2 || in.Messages[0].Role != "system" {
		return r, fmt.Errorf("no stream, or no opening")
	}
	r.Model, r.System = in.Model, in.Messages[0].Content
	for _, m := range in.Messages[1:] {
		out := model.Message{Role: m.Role}
		for _, c := range m.ToolCalls {
			if !json.Valid([]byte(c.Function.Arguments)) {
				return r, fmt.Errorf("arguments are not JSON: %s", c.Function.Arguments)
			}
			out.ToolCalls = append(out.ToolCalls, model.ToolCall{ID: c.ID, Name: c.Function.Name, Args: c.Function.Arguments})
		}
		last := len(r.Messages) - 1
		switch {
		case m.Role == "tool":
			res := model.ToolResult{CallID: m.ToolCallID, Text: m.Content}
			if last >= 0 && r.Messages[last].ToolResults != nil {
				r.Messages[last].ToolResults = append(r.Messages[last].ToolResults, res)
				continue
			}
			out.ToolResults = []model.ToolResult{res}
		case m.Role == "user" && last >= 0 && r.Messages[last].Role != "assistant":
			// As in the other format, all that comes between two replies is one message.
			if r.Messages[last].Text != "" {
				r.Messages[last].Text += "\n"
			}
			r.Messages[last].Text += m.Content
			continue
		default:
			out.Text = m.Content
		}
		if out.Role == "tool" {
			out.Role = "user"
		}
		r.Messages = append(r.Messages, out)
	}
	return r, nil
}

// Each call is reported as 100 new tokens. The rest of its input is cached.
func sendAnthropic(w io.Writer, m model.Message, size int) {
	event := func(kind string, v map[string]any) {
		v["type"] = kind
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, b)
	}
	type object = map[string]any
	event("message_start", object{"message": object{"id": "msg_1", "type": "message", "role": "assistant", "model": "m", "content": []any{}, "stop_reason": nil,
		"usage": object{"input_tokens": 60, "cache_read_input_tokens": size, "output_tokens": 1}}})
	i := 0
	block := func(start, delta object) {
		event("content_block_start", object{"index": i, "content_block": start})
		event("content_block_delta", object{"index": i, "delta": delta})
		event("content_block_stop", object{"index": i})
		i++
	}
	if m.Text != "" {
		block(object{"type": "text", "text": ""}, object{"type": "text_delta", "text": m.Text})
	}
	stop := "end_turn"
	for _, c := range m.ToolCalls {
		stop = "tool_use"
		block(object{"type": "tool_use", "id": c.ID, "name": c.Name, "input": object{}}, object{"type": "input_json_delta", "partial_json": c.Args})
	}
	event("message_delta", object{"delta": object{"stop_reason": stop}, "usage": object{"output_tokens": 40}})
	event("message_stop", object{})
}

func sendOpenAI(w io.Writer, m model.Message, size int) {
	type object = map[string]any
	event := func(choices []any, usage any) {
		b, _ := json.Marshal(object{"id": "c1", "object": "chat.completion.chunk", "choices": choices, "usage": usage})
		fmt.Fprintf(w, "data: %s\n\n", b)
	}
	delta := func(d object, finish any) {
		event([]any{object{"index": 0, "delta": d, "finish_reason": finish}}, nil)
	}
	if m.Text != "" {
		delta(object{"content": m.Text}, nil)
	}
	stop := "stop"
	for i, c := range m.ToolCalls {
		stop = "tool_calls"
		half := len(c.Args) / 2
		delta(object{"tool_calls": []any{object{"index": i, "id": c.ID, "type": "function", "function": object{"name": c.Name, "arguments": c.Args[:half]}}}}, nil)
		delta(object{"tool_calls": []any{object{"index": i, "function": object{"arguments": c.Args[half:]}}}}, nil)
	}
	delta(object{}, stop)
	event([]any{}, object{"prompt_tokens": size + 60, "completion_tokens": 40, "prompt_tokens_details": object{"cached_tokens": size}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

// checkGrowth checks each conversation's requests: each extends what the one
// before it had up to its last reply, or starts again with a new summary. It
// returns how many summaries there were.
func (s *modelServer) checkGrowth() (summaries int) {
	s.t.Helper()
	last := map[string]seen{}
	for _, q := range s.seen() {
		task, _, _ := strings.Cut(q.Messages[0].Text, "Earlier messages were replaced")
		id := q.System + "\n" + strings.TrimSpace(task)
		before, known := last[id]
		last[id] = q
		if !known {
			continue
		}
		if summary(q) != summary(before) {
			summaries++
			if len(q.Messages) != 1 {
				s.t.Errorf("a new summary is followed by %d messages at once", len(q.Messages)-1)
			}
			continue
		}
		// What follows the last reply may have been lost in a crash.
		kept := len(before.Messages) - 1
		if len(q.Messages) < kept || !reflect.DeepEqual(q.Messages[:kept], before.Messages[:kept]) {
			s.t.Errorf("a request does not extend the one before it:\n%+v\n%+v", before.Messages, q.Messages)
		}
	}
	return summaries
}

func summary(q seen) string {
	_, text, _ := strings.Cut(q.Messages[0].Text, "Earlier messages were replaced by this summary")
	return text
}
