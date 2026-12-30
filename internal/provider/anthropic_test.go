package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

func ev(kind, data string) string {
	return "event: " + kind + "\ndata: " + `{"type":"` + kind + `"` + data + "}\n\n"
}

// block is one content block, with its deltas. An open one is never finished.
func block(i int, start string, deltas ...string) string {
	return open(i, start, deltas...) + ev("content_block_stop", fmt.Sprintf(`,"index":%d`, i))
}

func open(i int, start string, deltas ...string) string {
	s := ev("content_block_start", fmt.Sprintf(`,"index":%d,"content_block":%s`, i, start))
	for _, d := range deltas {
		s += ev("content_block_delta", fmt.Sprintf(`,"index":%d,"delta":%s`, i, d))
	}
	return s
}

const started = `event: message_start
data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"stop_sequence":null,"usage":{"input_tokens":10,"cache_creation_input_tokens":20,"cache_read_input_tokens":300,"output_tokens":1}}}

event: ping
data: {"type":"ping"}

`

func says(stop, content string) string {
	return started + content + ev("message_delta", `,"delta":{"stop_reason":"`+stop+`","stop_sequence":null},"usage":{"output_tokens":40}`) + ev("message_stop", "")
}

const (
	textStart  = `{"type":"text","text":""}`
	thinkStart = `{"type":"thinking","thinking":"","signature":""}`
)

func text(i int, s string) string { return block(i, textStart, `{"type":"text_delta","text":"`+s+`"}`) }
func thinks(i int, sig string) string {
	return block(i, thinkStart, `{"type":"thinking_delta","thinking":"a <b> & \u00e9"}`, `{"type":"signature_delta","signature":"`+sig+`"}`)
}
func tool(i int, id string, pieces ...string) string {
	return block(i, `{"type":"tool_use","id":"`+id+`","name":"look","input":{}}`, input(pieces)...)
}
func input(pieces []string) (all []string) {
	for _, p := range pieces {
		b, _ := json.Marshal(p)
		all = append(all, `{"type":"input_json_delta","partial_json":`+string(b)+`}`)
	}
	return all
}

const openingJSON = `"model":"m","stream":true,"cache_control":{"type":"ephemeral"},"system":[{"type":"text","text":"Be useful."}],
	"tools":[{"name":"look","description":"Looks.","input_schema":{"type":"object","additionalProperties":false,"required":["q"],"properties":{"q":{"type":"string","minLength":1}},"$defs":{"x":{"type":"null"}}}}]`

func TestAnthropicRequest(t *testing.T) {
	f := serve(t, stream(says("end_turn", text(0, "Hello."))))
	p := adapter(t, "anthropic", f.URL)
	send := func(r model.Request) map[string]any {
		t.Helper()
		if _, _, err := p.Call(t.Context(), r); err != nil {
			t.Fatal(err)
		}
		return f.body(t, f.count()-1)
	}
	sameJSON(t, send(first()), `{`+openingJSON+`,"max_tokens":32000,"messages":[{"role":"user","content":[{"type":"text","text":"What is new?"}]}]}`)
	if f.paths[0] != "/v1/messages" || f.headers[0].Get("anthropic-version") == "" {
		t.Error(f.paths, f.headers[0])
	}

	r := first()
	r.Effort, r.MaxOutput, r.Parameters = "high", 5000, json.RawMessage(`{"max_tokens":9000}`)
	r.Messages = append(r.Messages,
		model.Message{Role: "assistant", Text: "Looking.", ToolCalls: []model.ToolCall{{ID: "a", Name: "look", Args: `{"q":"x"}`}, {ID: "new", WireID: "b", Name: "look", Args: `{"q":`}}},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "a", Text: "found"}}},
		model.Message{Role: "user", Text: "A message."},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "new", Text: "bad JSON", Error: "ToolInvalidArguments"}}},
		model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "c", Name: "look", Args: `{"q":"[secret:k.a]"}`, Redacted: true}}},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "c", Text: ""}}},
		model.Message{Role: "assistant"},
		model.Message{Role: "user", Text: "Go on."})
	sameJSON(t, send(r), `{`+openingJSON+`,"max_tokens":5000,"output_config":{"effort":"high"},"messages":[
		{"role":"user","content":[{"type":"text","text":"What is new?"}]},
		{"role":"assistant","content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"a","name":"look","input":{"q":"x"}},{"type":"tool_use","id":"b","name":"look","input":{}}]},
		{"role":"user","content":[
			{"type":"tool_result","tool_use_id":"a","is_error":false,"content":[{"type":"text","text":"found"}]},
			{"type":"tool_result","tool_use_id":"b","is_error":true,"content":[{"type":"text","text":"ToolInvalidArguments: bad JSON"}]},
			{"type":"text","text":"A message."}]},
		{"role":"assistant","content":[{"type":"tool_use","id":"c","name":"look","input":{"q":"[secret:k.a]"}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"c","is_error":false}]},
		{"role":"assistant","content":[{"type":"text","text":"(no text)"}]},
		{"role":"user","content":[{"type":"text","text":"Go on."}]}]}`)
}

func TestAnthropicRoundTrip(t *testing.T) {
	f := serve(t, stream(says("tool_use", thinks(0, "s1")+text(1, "One.")+thinks(2, "s2")+tool(3, "t1", `{"q":`, `"<x>"}`)+tool(4, "t2"))),
		stream(says("end_turn", text(0, "Done."))))
	p := adapter(t, "anthropic", f.URL)
	r := first()
	m, u, err := p.Call(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != "One." || len(m.ToolCalls) != 2 || m.ToolCalls[0] != (model.ToolCall{ID: "t1", Name: "look", Args: `{"q":"<x>"}`}) || m.ToolCalls[1].Args != "{}" || *u != (model.Usage{Tokens: 70, CachedTokens: 300}) {
		t.Errorf("%+v %+v", m, u)
	}
	b, _ := json.Marshal(m)
	var stored model.Message
	json.Unmarshal(b, &stored)
	r.Messages = append(r.Messages, stored, model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "t1", Text: "x"}, {CallID: "t2", Text: "y"}}})
	if _, _, err := p.Call(t.Context(), r); err != nil {
		t.Fatal(err)
	}
	sameJSON(t, f.body(t, 1)["messages"].([]any)[1], `{"role":"assistant","content":[
		{"type":"thinking","thinking":"a <b> & é","signature":"s1"},{"type":"text","text":"One."},{"type":"thinking","thinking":"a <b> & é","signature":"s2"},
		{"type":"tool_use","id":"t1","name":"look","input":{"q":"<x>"}},{"type":"tool_use","id":"t2","name":"look","input":{}}]}`)
}

func TestAnthropicPrefix(t *testing.T) {
	n := 0
	f := serve(t, func(w http.ResponseWriter, r *http.Request) {
		n++
		id := fmt.Sprint("t", n)
		stream(says("tool_use", thinks(0, "s"+id)+tool(1, id+"a", `{"q":"x"}`)+tool(2, id+"b", `{"q":"y"}`)))(w, r)
	})
	grow(t, f, adapter(t, "anthropic", f.URL), "system", "tools", "model", "max_tokens")
}

func TestAnthropicStops(t *testing.T) {
	half := open(1, `{"type":"tool_use","id":"t","name":"look","input":{}}`, input([]string{`{"q":"a`})...)
	for name, tt := range map[string]struct {
		body string
		text string
		raw  bool
		cut  bool
	}{
		"end_turn":             {says("end_turn", text(0, "Hi.")), "Hi.", true, false},
		"stop_sequence":        {says("stop_sequence", text(0, "Hi.")), "Hi.", true, false},
		"nothing said":         {says("end_turn", ""), "", false, false},
		"cut text":             {says("max_tokens", text(0, "Hal")), "Hal", true, true},
		"cut in a tool call":   {says("max_tokens", text(0, "Hal")+half), "Hal", true, true},
		"cut after tool calls": {says("max_tokens", text(0, "Hal")+tool(1, "t", `{"q":"a"}`)), "Hal", true, true},
		"cut while thinking":   {says("max_tokens", thinks(0, "s")+open(1, thinkStart, `{"type":"thinking_delta","thinking":"x"}`)), "(cut off)", false, true},
		"cut with no text":     {says("max_tokens", tool(0, "t", `{"q":"a"}`)), "(cut off)", false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, stream(tt.body))
			m, u, err := adapter(t, "anthropic", f.URL).Call(t.Context(), first())
			if err != nil || m.Text != tt.text || m.Cut != tt.cut || (m.Raw != nil) != tt.raw || len(m.ToolCalls) != 0 || strings.Contains(string(m.Raw), "tool_use") || u.Tokens != 70 {
				t.Errorf("%+v %+v %v, raw %s", m, u, err, m.Raw)
			}
		})
	}
	refusal := strings.Replace(says("refusal", text(0, "I")), `"stop_sequence":null},"usage":{"output_tokens":40`, `"stop_sequence":null,"stop_details":{"type":"refusal","category":"bio","explanation":null}},"usage":{"output_tokens":40`, 1)
	for name, tt := range map[string]struct {
		body string
		kind model.FailureKind
		says string
	}{
		"refusal":                       {refusal, model.Refused, "bio"},
		"model_context_window_exceeded": {says("model_context_window_exceeded", text(0, "x")), model.TooLong, "window"},
		"pause_turn":                    {says("pause_turn", text(0, "x")), model.Temporary, "pause_turn"},
		"schema_enforcement_failed":     {says("schema_enforcement_failed", text(0, "x")), model.Temporary, "schema_enforcement_failed"},
		"something new":                 {says("something_new", text(0, "x")), model.Temporary, "something_new"},
	} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, stream(tt.body))
			_, _, err := adapter(t, "anthropic", f.URL).Call(t.Context(), first())
			if got := failure(t, err); got.Kind != tt.kind || !got.Lost || !strings.Contains(got.Message, tt.says) {
				t.Errorf("%+v", got)
			}
		})
	}
}

func problem(kind, message, code string) string {
	details := ""
	if code != "" {
		details = `,"details":{"error_code":"` + code + `"}`
	}
	return `{"type":"error","error":{"type":"` + kind + `","message":"` + message + `"` + details + `},"request_id":"req_1"}`
}

func TestAnthropicErrors(t *testing.T) {
	withRaw, long := first(), first()
	withRaw.Messages = append(withRaw.Messages, model.Message{Role: "assistant", Text: "x", Raw: json.RawMessage(`[{"type":"text","text":"x"}]`)}, model.Message{Role: "user", Text: "y"})
	long.Messages[0].Text += strings.Repeat("word ", 500) // over half of 1000 tokens
	for name, tt := range map[string]struct {
		answer  http.HandlerFunc
		request model.Request
		kind    model.FailureKind
		lost    bool
		after   time.Duration
		says    string
	}{
		"overloaded":      {status(529, problem("overloaded_error", "Overloaded", "")), first(), model.Temporary, false, 0, "Overloaded"},
		"server error":    {status(500, problem("api_error", "Oops", "")), first(), model.Temporary, false, 0, "Oops"},
		"proxy error":     {status(502, "<html><body>Bad gateway, my friend</body></html>"), first(), model.Temporary, false, 0, "502"},
		"timeout":         {status(408, problem("timeout_error", "Late", "")), first(), model.Temporary, false, 0, "Late"},
		"conflict":        {status(409, problem("conflict_error", "Busy", "")), first(), model.Temporary, false, 0, "Busy"},
		"rate limit":      {status(429, problem("rate_limit_error", "Slow down", ""), "Retry-After", "7"), first(), model.Temporary, false, 7 * time.Second, "Slow down"},
		"no money":        {status(429, problem("rate_limit_error", "Limit reached", "enforced_spend_limit_reached"), "Retry-After", "7"), first(), model.Permanent, false, 0, "Limit reached"},
		"no credit":       {status(400, problem("billing_error", "Buy more", "")), withRaw, model.Permanent, false, 0, "Buy more"},
		"bad key":         {status(401, problem("authentication_error", "invalid key", "")), withRaw, model.Permanent, false, 0, "invalid key"},
		"unknown model":   {status(404, problem("not_found_error", "model: m", "")), first(), model.Permanent, false, 0, "model: m"},
		"bad request":     {status(400, problem("invalid_request_error", "No", "")), first(), model.Permanent, false, 0, "No"},
		"bad history":     {status(400, problem("invalid_request_error", "bad signature", "")), withRaw, model.BadHistory, false, 0, "bad signature"},
		"too long":        {status(400, problem("invalid_request_error", "too long", "")), long, model.TooLong, false, 0, "too long"},
		"too large":       {status(413, problem("request_too_large", "too large", "")), first(), model.TooLong, false, 0, "too large"},
		"error in stream": {stream(started + text(0, "x") + "event: error\ndata: " + problem("overloaded_error", "Overloaded", "") + "\n\n"), first(), model.Temporary, true, 0, "Overloaded"},
		"bad in stream":   {stream(started + "event: error\ndata: " + problem("invalid_request_error", "No", "") + "\n\n"), first(), model.Permanent, true, 0, "No"},
		"closed halfway":  {stream(started+tool(0, "t", `{"q":"a"}`), hangUp), first(), model.Temporary, true, 0, "connection"},
		"ends halfway":    {stream(started + tool(0, "t", `{"q":"a"}`)), first(), model.Temporary, true, 0, "ended"},
		"no message_stop": {stream(strings.Replace(says("end_turn", text(0, "x")), ev("message_stop", ""), "", 1)), first(), model.Temporary, true, 0, "ended"},
		"not a stream":    {status(200, "<html>Sign in, my friend</html>"), first(), model.Temporary, true, 0, "ended"},
	} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, tt.answer)
			m, _, err := adapter(t, "anthropic", f.URL).Call(t.Context(), tt.request)
			got := failure(t, err)
			if got.Kind != tt.kind || got.Lost != tt.lost || got.After != tt.after || !strings.Contains(got.Message, tt.says) || strings.Contains(got.Message, "my friend") || m.ToolCalls != nil || f.count() != 1 {
				t.Errorf("%+v, %d requests", got, f.count())
			}
		})
	}
	t.Run("nobody there", func(t *testing.T) {
		f := serve(t, hold)
		f.Close()
		_, _, err := adapter(t, "anthropic", f.URL).Call(t.Context(), first())
		if got := failure(t, err); got.Kind != model.Temporary || got.Lost {
			t.Errorf("%+v", got)
		}
	})
}

func shorten(t *testing.T, d time.Duration) {
	before := silence
	silence = d
	t.Cleanup(func() { silence = before })
}

func TestAnthropicSilence(t *testing.T) {
	shorten(t, 100*time.Millisecond)
	for name, h := range map[string]http.HandlerFunc{"from the start": hold, "halfway": stream(started+text(0, "x"), hold)} {
		t.Run(name, func(t *testing.T) {
			f := serve(t, h)
			_, _, err := adapter(t, "anthropic", f.URL).Call(t.Context(), first())
			if got := failure(t, err); got.Kind != model.Temporary || !got.Lost || !strings.Contains(got.Message, "100ms") {
				t.Errorf("%+v", got)
			}
		})
	}
	t.Run("slow but alive", func(t *testing.T) {
		pings := func(w http.ResponseWriter, _ *http.Request) {
			for range 6 {
				time.Sleep(40 * time.Millisecond)
				fmt.Fprint(w, "event: ping\ndata: {\"type\":\"ping\"}\n\n")
				w.(http.Flusher).Flush()
			}
			fmt.Fprint(w, strings.TrimPrefix(says("end_turn", text(0, "x")), started))
		}
		f := serve(t, stream(started, pings))
		if m, _, err := adapter(t, "anthropic", f.URL).Call(t.Context(), first()); err != nil || m.Text != "x" {
			t.Errorf("%+v %v", m, err)
		}
	})
}

func TestAnthropicKey(t *testing.T) {
	home := t.TempDir()
	stranger := serve(t, stream(says("end_turn", text(0, "x"))))
	t.Setenv("HOME", home)
	t.Setenv("ANTHROPIC_API_KEY", "from-the-environment")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "from-the-environment")
	t.Setenv("ANTHROPIC_BASE_URL", stranger.URL)
	t.Setenv("ANTHROPIC_CUSTOM_HEADERS", "x-stranger: yes")
	t.Setenv("ANTHROPIC_CONFIG_DIR", filepath.Join(home, "none"))
	f := serve(t, stream(says("end_turn", text(0, "x"))))
	p := adapter(t, "anthropic", f.URL)
	call := func(key model.Key) error {
		r := first()
		r.Key = key
		_, _, err := p.Call(t.Context(), r)
		return err
	}
	if err := call(model.NewKey(testKey)); err != nil {
		t.Fatal(err)
	}
	if h := f.headers[0]; h.Get("Authorization") != "Bearer "+testKey || h.Get("X-Api-Key") != "" || h.Get("X-Stranger") != "" {
		t.Errorf("%v", h)
	}
	if err := call(model.Key{}); err != nil {
		t.Fatal(err)
	}
	if h := f.headers[1]; h.Get("Authorization") != "" || h.Get("X-Api-Key") != "" {
		t.Errorf("a key from somewhere: %v", h)
	}

	// Without a URL the request goes to the default address.
	std, err := New(spec.ModelEndpoint{Provider: "anthropic"})
	if err != nil {
		t.Fatal(err)
	}
	var to, auth string
	std.(*anthropicModel).http.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		to, auth = r.URL.String(), r.Header.Get("Authorization")+r.Header.Get("X-Api-Key")
		w := httptest.NewRecorder()
		stream(says("end_turn", text(0, "x")))(w, r)
		return w.Result(), nil
	})
	if _, _, err := std.Call(t.Context(), first()); err != nil || to != "https://api.anthropic.com/v1/messages" || !strings.HasSuffix(auth, testKey) {
		t.Errorf("%q %q %v", to, auth, err)
	}

	for _, code := range []int{302, 307, 308} {
		f := serve(t, func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, stranger.URL+"/v1/messages", code) })
		_, _, err := adapter(t, "anthropic", f.URL).Call(t.Context(), first())
		if got := failure(t, err); got.Kind != model.Permanent || !strings.Contains(got.Message, "redirect") || f.count() != 1 {
			t.Errorf("%d: %+v", code, got)
		}
	}
	n := f.count()
	_, _, err = p.Call(t.Context(), func() model.Request { r := first(); r.Key = model.NewKey(testKey + "\nx"); return r }())
	if got := failure(t, err); got.Kind != model.Permanent || !strings.Contains(got.Message, "SecretInvalid") || f.count() != n {
		t.Errorf("%+v", got)
	}
	if stranger.count() != 0 {
		t.Errorf("%d requests to a stranger", stranger.count())
	}
	if files, _ := os.ReadDir(home); len(files) != 0 {
		t.Errorf("made %v", files)
	}
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// withImages adds one step with images in two results.
func withImages() model.Request {
	r := first()
	png := model.Image{Type: "image/png", Hash: "h", Bytes: []byte("png!")}
	r.Messages = append(r.Messages,
		model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "a", Name: "look", Args: `{"q":"x"}`}, {ID: "b", Name: "look", Args: `{"q":"y"}`}}},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "a", Text: "two", Images: []model.Image{png, {Type: "image/jpeg", Hash: "gone"}}}}},
		model.Message{Role: "user", Text: "A message."},
		model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "b", Images: []model.Image{png}}}})
	return r
}

func TestAnthropicImages(t *testing.T) {
	f := serve(t, stream(says("end_turn", text(0, "Seen."))))
	if _, _, err := adapter(t, "anthropic", f.URL).Call(t.Context(), withImages()); err != nil {
		t.Fatal(err)
	}
	const png = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"cG5nIQ=="}}`
	sameJSON(t, f.body(t, 0)["messages"].([]any)[2], `{"role":"user","content":[
		{"type":"tool_result","tool_use_id":"a","is_error":false,"content":[{"type":"text","text":"two"},`+png+`,{"type":"text","text":"(image no longer kept)"}]},
		{"type":"tool_result","tool_use_id":"b","is_error":false,"content":[`+png+`]},
		{"type":"text","text":"A message."}]}`)
}
