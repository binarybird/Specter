package provider

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// openAIModel calls a provider that offers OpenAI's chat completions.
type openAIModel struct {
	endpoint spec.ModelEndpoint
	http     client
	address  string
}

func newOpenAI(e spec.ModelEndpoint) (*openAIModel, error) {
	address, err := url.JoinPath(e.URL, "chat/completions")
	if err != nil {
		return nil, fmt.Errorf("the endpoint's url: %w", err)
	}
	return &openAIModel{endpoint: e, http: newClient(), address: address}, nil
}

type openAIFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type openAICall struct {
	Index    *int           `json:"index,omitempty"` // only in a stream
	ID       string         `json:"id"`
	Type     string         `json:"type"`
	Function openAIFunction `json:"function"`
}

type openAIMessage struct {
	Role       string       `json:"role"`
	Content    any          `json:"content"` // text, or parts with images
	Reasoning  string       `json:"reasoning_content,omitempty"`
	ToolCalls  []openAICall `json:"tool_calls,omitempty"`
	ToolCallID string       `json:"tool_call_id,omitempty"`
}

type openAIUsage struct {
	Prompt     int64 `json:"prompt_tokens"`
	Completion int64 `json:"completion_tokens"`
	Cached     int64 `json:"cached_tokens"`
	Details    *struct {
		Cached *int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u *openAIUsage) usage() *model.Usage {
	if u == nil || *u == (openAIUsage{}) {
		return nil
	}
	cached := u.Cached
	if u.Details != nil && u.Details.Cached != nil {
		cached = *u.Details.Cached
	}
	return &model.Usage{Tokens: max(0, u.Prompt-cached) + u.Completion, CachedTokens: cached}
}

type openAIChunk struct {
	Choices []struct {
		Delta struct {
			Content   string       `json:"content"`
			Reasoning string       `json:"reasoning_content"`
			Refusal   string       `json:"refusal"`
			ToolCalls []openAICall `json:"tool_calls"`
		} `json:"delta"`
		Finish string       `json:"finish_reason"`
		Usage  *openAIUsage `json:"usage"` // some providers put it here
	} `json:"choices"`
	Usage *openAIUsage    `json:"usage"`
	Error json.RawMessage `json:"error"`
}

func (o *openAIModel) Call(ctx context.Context, r model.Request) (model.Message, *model.Usage, error) {
	var none model.Message
	if err := badKey(r.Key); err != nil {
		return none, nil, err
	}
	body, err := openAIBody(r)
	if err != nil {
		return none, nil, &model.Failure{Message: "the request cannot be built", Err: err}
	}
	watching, w := newWatch(ctx)
	defer w.timer.Stop()
	req, err := http.NewRequestWithContext(watching, "POST", o.address, bytes.NewReader(body))
	if err != nil {
		return none, nil, &model.Failure{Message: "the request cannot be built", Err: err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("User-Agent", "specter")
	if key := r.Key.Value(); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	lost := func(err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return w.failed(o.endpoint.URL, err)
	}
	res, err := o.http.Do(req)
	if err != nil {
		return none, nil, lost(err)
	}
	defer res.Body.Close()
	report := func(problem json.RawMessage) error {
		a := answer{status: res.StatusCode, header: res.Header, size: int64(len(body)), window: o.endpoint.Window(r.Model)}
		a.read(problem)
		return a.failure(fmt.Errorf("status %d, type %q, code %q", a.status, a.kind, a.code))
	}
	if res.StatusCode != http.StatusOK || strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		if err != nil && res.StatusCode == http.StatusOK {
			return none, nil, lost(err)
		}
		var said openAIChunk
		json.Unmarshal(b, &said) // it may be a page of HTML
		if res.StatusCode == http.StatusOK && len(said.Error) == 0 {
			// It has probably cost tokens, and so would each new try.
			return none, nil, &model.Failure{Lost: true, Message: "the provider sent its reply in one piece, although a stream was asked for. Specter needs a provider that can stream"}
		}
		return none, nil, report(said.Error)
	}

	var reply openAIReply
	for data, err := range events(res.Body) {
		if err != nil {
			if reply.finish != "" {
				break // only the usage is missing
			}
			return none, nil, lost(err)
		}
		if string(data) == "[DONE]" {
			break
		}
		var c openAIChunk
		if err := json.Unmarshal(data, &c); err != nil {
			// The decoder's error may quote the reply.
			return none, nil, &model.Failure{Kind: model.Temporary, Lost: true, Message: "the provider sent a reply that makes no sense"}
		}
		if len(c.Error) > 0 && string(c.Error) != "null" {
			return none, nil, report(c.Error)
		}
		reply.add(c)
	}
	if ctx.Err() != nil {
		return none, nil, ctx.Err()
	}
	m, err := reply.message()
	if err != nil {
		return none, nil, err
	}
	return m, reply.usage.usage(), nil
}

// read takes what an error object says. Providers differ in its types.
func (a *answer) read(problem json.RawMessage) {
	var e struct{ Message, Type, Code any }
	if json.Unmarshal(problem, &e) != nil {
		return
	}
	text := func(v any) string {
		s, _ := v.(string)
		return s
	}
	a.message, a.kind, a.code = text(e.Message), text(e.Type), text(e.Code)
}

// openAIReply joins the pieces of a reply.
type openAIReply struct {
	text, reasoning, refusal strings.Builder
	calls                    []model.ToolCall
	places                   map[int]int // from the provider's index to calls
	finish                   string
	usage                    *openAIUsage
}

func (r *openAIReply) add(c openAIChunk) {
	if c.Usage != nil {
		r.usage = c.Usage
	}
	if len(c.Choices) == 0 {
		return
	}
	choice := c.Choices[0]
	if choice.Usage != nil {
		r.usage = choice.Usage
	}
	if choice.Finish != "" {
		r.finish = choice.Finish
	}
	r.text.WriteString(choice.Delta.Content)
	r.reasoning.WriteString(choice.Delta.Reasoning)
	r.refusal.WriteString(choice.Delta.Refusal)
	for _, piece := range choice.Delta.ToolCalls {
		at := len(r.calls) - 1
		if piece.Index != nil {
			known := false
			if at, known = r.places[*piece.Index]; !known {
				at = -1
			}
		} else if piece.ID != "" && (at < 0 || r.calls[at].ID != piece.ID) {
			at = -1 // without an index, a new ID starts the next call
		}
		if at < 0 {
			at = len(r.calls)
			r.calls = append(r.calls, model.ToolCall{})
			if piece.Index != nil {
				if r.places == nil {
					r.places = map[int]int{}
				}
				r.places[*piece.Index] = at
			}
		}
		call := &r.calls[at]
		if call.ID == "" {
			call.ID = piece.ID
		}
		if call.Name == "" {
			call.Name = piece.Function.Name
		}
		call.Args += piece.Function.Arguments
	}
}

func (r *openAIReply) message() (m model.Message, err error) {
	m = model.Message{Role: "assistant", Text: r.text.String(), Reasoning: r.reasoning.String()}
	switch r.finish {
	case "stop", "tool_calls":
	case "length":
		m.Cut, m.Reasoning = true, ""
		if m.Text == "" {
			m.Text = model.CutOff
		}
		return m, nil
	case "content_filter":
		return m, &model.Failure{Kind: model.Refused, Lost: true, Message: "the provider's content filter stopped the reply"}
	case "":
		return m, ended()
	default:
		return m, &model.Failure{Kind: model.Temporary, Lost: true, Message: fmt.Sprintf("the reply stopped with %q", r.finish)}
	}
	if r.refusal.Len() > 0 && m.Text == "" && r.calls == nil {
		return m, &model.Failure{Kind: model.Refused, Lost: true, Message: "the model declined to answer"}
	}
	m.ToolCalls = r.calls
	for i := range m.ToolCalls {
		if c := &m.ToolCalls[i]; c.Args == "" {
			c.Args = "{}"
		}
	}
	return m, nil
}

const imagesFollow = "Images from the tool results above, in order:"

func openAIBody(r model.Request) ([]byte, error) {
	body := map[string]any{}
	if len(r.Parameters) > 0 {
		var extra map[string]any
		if err := json.Unmarshal(r.Parameters, &extra); err != nil {
			return nil, err
		}
		maps.Copy(body, extra)
	}
	limit := r.MaxOutput
	if limit == 0 {
		limit = defaultOutput
	}
	if _, old := body["max_tokens"]; old {
		body["max_tokens"] = limit
	} else {
		body["max_completion_tokens"] = limit
	}
	if r.Effort != "" {
		body["reasoning_effort"] = r.Effort
	}
	body["model"], body["stream"], body["stream_options"] = r.Model, true, map[string]any{"include_usage": true}
	var tools []map[string]any
	for _, t := range r.Tools {
		tools = append(tools, map[string]any{"type": "function", "function": map[string]any{"name": t.Name, "description": t.Description, "parameters": t.Schema}})
	}
	if tools != nil {
		body["tools"] = tools
	}
	messages := []openAIMessage{{Role: "system", Content: r.System}}
	for _, t := range turns(r.Messages) {
		if t.reply != nil {
			m := openAIMessage{Role: "assistant", Content: t.reply.Text, Reasoning: t.reply.Reasoning}
			for _, c := range t.reply.ToolCalls {
				m.ToolCalls = append(m.ToolCalls, openAICall{ID: wireID(c), Type: "function", Function: openAIFunction{toolName(c.Name), string(object(c.Args))}})
			}
			if t.reply.Text == "" && m.ToolCalls == nil {
				m.Content = noText
			}
			messages = append(messages, m)
		}
		var images []map[string]any
		for _, res := range t.results {
			if res.Text == "" {
				res.Text = noText
			}
			messages = append(messages, openAIMessage{Role: "tool", ToolCallID: res.CallID, Content: res.Text})
			for _, i := range res.Images {
				if i.Bytes == nil {
					images = append(images, map[string]any{"type": "text", "text": i.Missing()})
					continue
				}
				images = append(images, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + i.Type + ";base64," + base64.StdEncoding.EncodeToString(i.Bytes)}})
			}
		}
		if images != nil { // a tool's message can hold only text
			messages = append(messages, openAIMessage{Role: "user", Content: append([]map[string]any{{"type": "text", "text": imagesFollow}}, images...)})
		}
		for _, text := range t.texts {
			messages = append(messages, openAIMessage{Role: "user", Content: text})
		}
	}
	body["messages"] = messages
	return json.Marshal(body)
}
