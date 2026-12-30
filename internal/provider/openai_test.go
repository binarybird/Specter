package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/model"
)

func data(chunks ...string) string {
	return "data: " + strings.Join(chunks, "\n\ndata: ") + "\n\n"
}

func delta(d, finish string) string {
	if finish != "null" {
		finish = `"` + finish + `"`
	}
	return `{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":` + d + `,"finish_reason":` + finish + `}]}`
}

const (
	usageEvent = `{"id":"c1","choices":[],"usage":{"prompt_tokens":310,"completion_tokens":40,"total_tokens":350,"prompt_tokens_details":{"cached_tokens":300}}}`
	doneEvent  = "[DONE]"
)

func answers(finish string, deltas ...string) string {
	var all []string
	for _, d := range deltas {
		all = append(all, delta(d, "null"))
	}
	return data(append(all, delta("{}", finish), usageEvent, doneEvent)...)
}

const openAITools = `"model":"m","stream":true,"stream_options":{"include_usage":true},"tools":[{"type":"function","function":{"name":"look","description":"Looks.","parameters":{"type":"object","additionalProperties":false,"required":["q"],"properties":{"q":{"type":"string","minLength":1}},"$defs":{"x":{"type":"null"}}}}}]`

func TestOpenAIRequest(t *testing.T) {
	f := serve(t, stream(answers("stop", `{"content":"Hello."}`)))
	send := func(url string, r model.Request) map[string]any {
		t.Helper()
		if _, _, err := adapter(t, "openai-compatible", url).Call(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		return f.body(t, f.count()-1)
	}
	sameJSON(t, send(f.URL+"/v1", first()), `{`+openAITools+`,"max_completion_tokens":32000,"messages":[{"role":"system","content":"Be useful."},{"role":"user","content":"What is new?"}]}`)
	if f.paths[0] != "/v1/chat/completions" || f.headers[0].Get("Authorization") != "Bearer "+testKey {
		t.Error(f.paths, f.headers[0])
	}

	r := first()
	r.Key, r.Effort, r.MaxOutput, r.Parameters = model.Key{}, "xhigh", 5000, json.RawMessage(`{"max_tokens":9000,"temperature":0.5,"thinking":{"type":"enabled"}}`)
	r.Messages = append(r.Messages,
		model.Message{Role: "assistant", Text: "Looking.", Reasoning: "Hm <x>.", ToolCalls: []model.ToolCall{{ID: "a", Name: "look", Args: `{"q":"x"}`}, {ID: "new", WireID: "b", Name: "look", Args: `{"q":`}}},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "a", Text: "found"}}},
		model.Message{Role: "user", Text: "A message."},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "new", Text: "bad JSON", Error: "ToolInvalidArguments"}}},
		model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "c", Name: "look", Args: `{}`}}},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "c"}}},
		model.Message{Role: "assistant"},
		model.Message{Role: "user", Text: "Go on."})
	sameJSON(t, send(f.URL+"/v1/", r), `{`+openAITools+`,"max_tokens":5000,"temperature":0.5,"thinking":{"type":"enabled"},"reasoning_effort":"xhigh","messages":[
		{"role":"system","content":"Be useful."},
		{"role":"user","content":"What is new?"},
		{"role":"assistant","content":"Looking.","reasoning_content":"Hm <x>.","tool_calls":[
			{"id":"a","type":"function","function":{"name":"look","arguments":"{\"q\":\"x\"}"}},{"id":"b","type":"function","function":{"name":"look","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"a","content":"found"},
		{"role":"tool","tool_call_id":"b","content":"ToolInvalidArguments: bad JSON"},
		{"role":"user","content":"A message."},
		{"role":"assistant","content":"","tool_calls":[{"id":"c","type":"function","function":{"name":"look","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"c","content":"(no text)"},
		{"role":"assistant","content":"(no text)"},
		{"role":"user","content":"Go on."}]}`)
	if _, has := f.headers[1]["Authorization"]; has || f.paths[1] != "/v1/chat/completions" {
		t.Error(f.paths, f.headers[1])
	}

	r = first()
	r.Tools = nil
	if _, has := send(f.URL, r)["tools"]; has {
		t.Error("an empty list of tools is refused by some providers")
	}
}

func TestOpenAIStream(t *testing.T) {
	calls := []string{
		`{"role":"assistant","content":null,"tool_calls":[{"index":0,"id":"a","type":"function","function":{"name":"look","arguments":""}}]}`,
		`{"tool_calls":[{"index":1,"id":"b","type":"function","function":{"name":"look","arguments":"{\"q\""}}]}`,
		`{"tool_calls":[{"index":0,"function":{"arguments":"{\"q\":"}},{"index":1,"function":{"arguments":":2}"}}]}`,
		`{"tool_calls":[{"index":0,"function":{"arguments":"1}"}}]}`}
	both := []model.ToolCall{{ID: "a", Name: "look", Args: `{"q":1}`}, {ID: "b", Name: "look", Args: `{"q":2}`}}
	used := &model.Usage{Tokens: 50, CachedTokens: 300}
	for name, tt := range map[string]struct {
		body  string
		want  model.Message
		usage *model.Usage
	}{
		"text":            {answers("stop", `{"role":"assistant","content":""}`, `{"content":"Hel"}`, `{"content":"lo é."}`), model.Message{Text: "Hello é."}, used},
		"two tools":       {answers("tool_calls", calls...), model.Message{ToolCalls: both}, used},
		"reasoning":       {answers("stop", `{"reasoning_content":"Think"}`, `{"reasoning_content":"ing."}`, `{"content":"Yes."}`), model.Message{Text: "Yes.", Reasoning: "Thinking."}, used},
		"no arguments":    {answers("tool_calls", `{"tool_calls":[{"index":0,"id":"a","function":{"name":"look"}}]}`), model.Message{ToolCalls: []model.ToolCall{{ID: "a", Name: "look", Args: "{}"}}}, used},
		"no index":        {answers("tool_calls", `{"tool_calls":[{"id":"a","function":{"name":"look","arguments":"{\"q\":1}"}}]}`, `{"tool_calls":[{"id":"b","function":{"name":"look","arguments":"{\"q\":2}"}}]}`), model.Message{ToolCalls: both}, used},
		"calls, but stop": {answers("stop", calls...), model.Message{ToolCalls: both}, used},
		"usage on the choice": {data(delta(`{"content":"Yes."}`, "null"), `{"choices":[{"index":0,"delta":{},"finish_reason":"stop","usage":{"prompt_tokens":310,"completion_tokens":40,"cached_tokens":300}}]}`, doneEvent),
			model.Message{Text: "Yes."}, used},
		"no usage":       {data(delta(`{"content":"Yes."}`, "stop"), doneEvent), model.Message{Text: "Yes."}, nil},
		"null usage":     {data(strings.Replace(delta(`{"content":"Yes."}`, "stop"), `"choices"`, `"usage":null,"choices"`, 1), doneEvent), model.Message{Text: "Yes."}, nil},
		"no [DONE]":      {data(delta(`{"content":"Yes."}`, "stop"), usageEvent), model.Message{Text: "Yes."}, used},
		"nothing cached": {data(delta(`{"content":"Yes."}`, "stop"), `{"choices":[],"usage":{"prompt_tokens":10,"completion_tokens":4}}`, doneEvent), model.Message{Text: "Yes."}, &model.Usage{Tokens: 14}},
	} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, stream(tt.body))
			m, u, err := adapter(t, "openai-compatible", f.URL).Call(t.Context(), first())
			tt.want.Role = "assistant"
			if err != nil || !reflect.DeepEqual(m, tt.want) || !reflect.DeepEqual(u, tt.usage) {
				t.Errorf("%+v %+v %v", m, u, err)
			}
		})
	}
}

func TestOpenAIBadArguments(t *testing.T) {
	f := serve(t, stream(answers("tool_calls", `{"tool_calls":[{"index":0,"id":"a","function":{"name":"look","arguments":"{\"q\": oops"}}]}`)))
	p := adapter(t, "openai-compatible", f.URL)
	r := first()
	m, _, err := p.Call(t.Context(), r)
	if err != nil || m.ToolCalls[0].Args != `{"q": oops` {
		t.Fatalf("%+v %v", m, err)
	}
	r.Messages = append(r.Messages, m, model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "a", Error: "ToolInvalidArguments", Text: "not JSON"}}})
	if _, _, err := p.Call(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	call := f.body(t, 1)["messages"].([]any)[2].(map[string]any)["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)
	if call["arguments"] != "{}" {
		t.Error(call)
	}
}

func TestOpenAIStops(t *testing.T) {
	half := `{"tool_calls":[{"index":0,"id":"a","function":{"name":"look","arguments":"{\"q\""}}]}`
	for name, tt := range map[string]struct {
		body string
		text string
	}{
		"length":         {answers("length", `{"content":"Hal"}`), "Hal"},
		"length in call": {answers("length", `{"content":"Hal"}`, half), "Hal"},
		"only thoughts":  {answers("length", `{"reasoning_content":"Hm"}`), "(cut off)"},
	} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, stream(tt.body))
			m, _, err := adapter(t, "openai-compatible", f.URL).Call(t.Context(), first())
			if err != nil || !m.Cut || m.Text != tt.text || m.ToolCalls != nil || m.Reasoning != "" {
				t.Errorf("%+v %v", m, err)
			}
		})
	}
	for name, tt := range map[string]struct {
		body string
		kind model.FailureKind
	}{
		"content_filter": {answers("content_filter", `{"content":"I"}`), model.Refused},
		"refusal text":   {answers("stop", `{"refusal":"I cannot."}`), model.Refused},
		"something new":  {answers("paused", `{"content":"I"}`), model.Temporary},
		"none":           {data(delta(`{"content":"I"}`, "null"), doneEvent), model.Temporary},
		"none at all":    {"", model.Temporary},
	} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, stream(tt.body))
			_, _, err := adapter(t, "openai-compatible", f.URL).Call(t.Context(), first())
			if got := failure(t, err); got.Kind != tt.kind || !got.Lost {
				t.Errorf("%+v", got)
			}
		})
	}
}

func TestOpenAIErrors(t *testing.T) {
	say := func(kind, code, message string) string {
		return `{"error":{"message":"` + message + `","type":"` + kind + `","param":null,"code":` + code + `}}`
	}
	long := first()
	long.Messages[0].Text += strings.Repeat("word ", 500)
	for name, tt := range map[string]struct {
		answer  http.HandlerFunc
		request model.Request
		kind    model.FailureKind
		lost    bool
		after   time.Duration
		says    string
	}{
		"rate limit":           {status(429, say("rate_limit_error", `"rate_limit_exceeded"`, "Slow down"), "Retry-After", "7"), first(), model.Temporary, false, 7 * time.Second, "Slow down"},
		"no quota":             {status(429, say("insufficient_quota", `"insufficient_quota"`, "Pay"), "Retry-After", "7"), first(), model.Permanent, false, 0, "Pay"},
		"Kimi's empty balance": {status(429, `{"error":{"message":"Top up","type":"exceeded_current_quota_error"}}`), first(), model.Permanent, false, 0, "Top up"},
		"server error":         {status(500, say("server_error", "null", "Oops")), first(), model.Temporary, false, 0, "Oops"},
		"code is a number":     {status(503, say("server_error", "503", "Oops")), first(), model.Temporary, false, 0, "Oops"},
		"HTML page":            {status(502, "<html><title>Bad gateway, my friend</title></html>", "Content-Type", "text/html"), first(), model.Temporary, false, 0, "502"},
		"text error":           {status(400, `{"error":"no, my friend"}`), first(), model.Permanent, false, 0, "400"},
		"bad key":              {status(401, say("invalid_request_error", `"invalid_api_key"`, "Wrong key")), first(), model.Permanent, false, 0, "Wrong key"},
		"unknown model":        {status(404, say("invalid_request_error", `"model_not_found"`, "No model m")), first(), model.Permanent, false, 0, "No model m"},
		"too long by code":     {status(400, say("invalid_request_error", `"context_length_exceeded"`, "Too long")), first(), model.TooLong, false, 0, "Too long"},
		"too long by size":     {status(400, say("invalid_request_error", "null", "Too long")), long, model.TooLong, false, 0, "Too long"},
		"filtered":             {status(400, say("content_filter", "null", "Risky")), first(), model.Refused, false, 0, "Risky"},
		"error in the stream":  {stream(data(delta(`{"content":"I"}`, "null"), say("server_error", "null", "Oops"))), first(), model.Temporary, true, 0, "Oops"},
		"no stream":            {status(200, `{"choices":[{"message":{"content":"Hi, my friend"},"finish_reason":"stop"}]}`, "Content-Type", "application/json"), first(), model.Permanent, true, 0, "stream"},
		"200 with an error":    {status(200, say("invalid_request_error", "null", "Bad"), "Content-Type", "application/json"), first(), model.Permanent, true, 0, "Bad"},
		"closed halfway":       {stream(data(delta(`{"content":"I"}`, "null")), hangUp), first(), model.Temporary, true, 0, "connection"},
		"not JSON in a stream": {stream(data("oops, my friend")), first(), model.Temporary, true, 0, "no sense"},
	} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, tt.answer)
			_, _, err := adapter(t, "openai-compatible", f.URL).Call(t.Context(), tt.request)
			got := failure(t, err)
			if got.Kind != tt.kind || got.Lost != tt.lost || got.After != tt.after || !strings.Contains(got.Message, tt.says) || strings.Contains(got.Error(), "my friend") {
				t.Errorf("%+v", got)
			}
		})
	}
	t.Run("silence", func(t *testing.T) {
		shorten(t, 100*time.Millisecond)
		f := serve(t, stream(data(delta(`{"content":"I"}`, "null")), hold))
		_, _, err := adapter(t, "openai-compatible", f.URL).Call(t.Context(), first())
		if got := failure(t, err); got.Kind != model.Temporary || !got.Lost || !strings.Contains(got.Message, "100ms") {
			t.Errorf("%+v", got)
		}
	})
	t.Run("redirect and bad key", func(t *testing.T) {
		stranger := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("a stranger was asked") }))
		defer stranger.Close()
		f := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, stranger.URL, 307) })
		p := adapter(t, "openai-compatible", f.URL)
		_, _, err := p.Call(t.Context(), first())
		if got := failure(t, err); got.Kind != model.Permanent || !strings.Contains(got.Message, "redirect") {
			t.Errorf("%+v", got)
		}
		r := first()
		r.Key = model.NewKey(testKey + "\nx")
		_, _, err = p.Call(t.Context(), r)
		if got := failure(t, err); !strings.Contains(got.Message, "SecretInvalid") || f.count() != 1 {
			t.Errorf("%+v", got)
		}
	})
}

func TestOpenAIPrefix(t *testing.T) {
	n := 0
	f := serve(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		stream(answers("tool_calls", `{"reasoning_content":"Because."}`, fmt.Sprintf(`{"tool_calls":[{"index":0,"id":"a%d","function":{"name":"look","arguments":"{}"}},{"index":1,"id":"b%d","function":{"name":"look","arguments":"{"}}]}`, n, n)))(w, r)
	})
	grow(t, f, adapter(t, "openai-compatible", f.URL), "tools", "model", "max_completion_tokens")
}

func TestSSE(t *testing.T) {
	big := strings.Repeat("x", 3<<20)
	for name, tt := range map[string]struct {
		text string
		want []string
	}{
		"plain":             {"data: a\n\ndata: b\n\n", []string{"a", "b"}},
		"CRLF":              {"data: a\r\n\r\ndata: b\r\n\r\n", []string{"a", "b"}},
		"comments":          {": hello\n\ndata: a\n: more\n\n:\n\n", []string{"a"}},
		"several lines":     {"data: a\ndata: b\ndata:\n\n", []string{"a\nb\n"}},
		"no space":          {"data:a\n\ndata:  b\n\n", []string{"a", " b"}},
		"other fields":      {"event: x\nid: 1\nretry: 5\ndata: a\n\nevent: y\n\n", []string{"a"}},
		"no final line end": {"data: a\n\ndata: b", []string{"a", "b"}},
		"large":             {"data: " + big + "\n\ndata: b\n\n", []string{big, "b"}},
	} {
		t.Run(name, func(t *testing.T) {
			var got []string
			for d, err := range events(strings.NewReader(tt.text)) {
				if err != nil {
					t.Fatal(err)
				}
				got = append(got, string(d))
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("%d events: %.100q", len(got), got)
			}
		})
	}
	var err error
	for _, err = range events(strings.NewReader("data: " + strings.Repeat("x", maxEvent+10))) {
	}
	if err == nil {
		t.Error("an endless event is taken")
	}
}

func TestOpenAIImages(t *testing.T) {
	f := serve(t, stream(answers("stop", `{"content":"Seen."}`)))
	if _, _, err := adapter(t, "openai-compatible", f.URL).Call(t.Context(), withImages()); err != nil {
		t.Fatal(err)
	}
	const png = `{"type":"image_url","image_url":{"url":"data:image/png;base64,cG5nIQ=="}}`
	sameJSON(t, f.body(t, 0)["messages"].([]any)[3:], `[
		{"role":"tool","tool_call_id":"a","content":"two"},
		{"role":"tool","tool_call_id":"b","content":"(no text)"},
		{"role":"user","content":[{"type":"text","text":"Images from the tool results above, in order:"},`+png+`,{"type":"text","text":"(image no longer kept)"},`+png+`]},
		{"role":"user","content":"A message."}]`)
}
