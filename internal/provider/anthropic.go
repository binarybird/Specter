package provider

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/packages/param"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

type anthropicModel struct {
	endpoint spec.ModelEndpoint
	http     client
	client   anthropic.Client
}

func newAnthropic(e spec.ModelEndpoint) *anthropicModel {
	a := &anthropicModel{endpoint: e, http: newClient()}
	opts := []option.RequestOption{option.WithoutEnvironmentDefaults(), option.WithoutOpenTelemetry(), option.WithMaxRetries(0),
		option.WithStreamIdleTimeout(0), option.WithHTTPClient(a.http)} // the client watches for silence itself
	if e.URL != "" {
		opts = append(opts, option.WithBaseURL(e.URL))
	}
	a.client = anthropic.NewClient(opts...)
	return a
}

const defaultOutput = 32_000 // tokens

func (a *anthropicModel) Call(ctx context.Context, r model.Request) (model.Message, *model.Usage, error) {
	var none model.Message
	if err := badKey(r.Key); err != nil {
		return none, nil, err
	}
	var auth []option.RequestOption
	switch {
	case r.Key.Value() == "":
	case a.endpoint.URL == "":
		auth = append(auth, option.WithAPIKey(r.Key.Value()))
	default:
		auth = append(auth, option.WithAuthToken(r.Key.Value()))
	}
	params, raw := anthropicParams(r)
	watching, w := newWatch(ctx)
	defer w.timer.Stop()
	stream := a.client.Messages.NewStreaming(watching, params, auth...)
	defer stream.Close()

	var m anthropic.Message
	args := map[int64]*strings.Builder{} // as written; the SDK empties what is not JSON
	finished := map[int64]bool{}
	complete := false
	for stream.Next() {
		e := stream.Current()
		if err := m.Accumulate(e); err != nil {
			return none, nil, &model.Failure{Kind: model.Temporary, Lost: true, Message: "the provider sent a reply that makes no sense", Err: err}
		}
		switch e.Type {
		case "content_block_start":
			args[e.Index] = &strings.Builder{}
		case "content_block_delta":
			if e.Delta.Type == "input_json_delta" {
				args[e.Index].WriteString(e.Delta.PartialJSON)
			}
		case "content_block_stop":
			finished[e.Index] = true
		case "message_stop":
			complete = true
		}
	}
	if err := stream.Err(); err != nil {
		if ctx.Err() != nil {
			return none, nil, ctx.Err()
		}
		var reported *anthropic.Error
		if !errors.As(err, &reported) {
			return none, nil, w.failed(a.endpoint.URL, err)
		}
		body, _ := json.Marshal(params)
		said := answer{status: reported.StatusCode, kind: string(reported.Type()), code: string(reported.ErrorCode()), message: reported.Message,
			raw: raw, size: int64(len(body)), window: a.endpoint.Window(r.Model)}
		if reported.Response != nil {
			said.header = reported.Response.Header
		}
		// The SDK's error quotes the whole answer, which may be a page of HTML.
		return none, nil, said.failure(fmt.Errorf("status %d, type %q, code %q, request %s", reported.StatusCode, said.kind, said.code, reported.RequestID))
	}
	if !complete {
		return none, nil, ended()
	}

	switch m.StopReason {
	case anthropic.StopReasonEndTurn, anthropic.StopReasonStopSequence, anthropic.StopReasonToolUse, anthropic.StopReasonMaxTokens:
	case anthropic.StopReasonRefusal:
		text := "the model declined to answer"
		if c := m.StopDetails.Category; c != "" {
			text += " (" + string(c) + ")"
		}
		return none, nil, &model.Failure{Kind: model.Refused, Lost: true, Message: text}
	case anthropic.StopReasonModelContextWindowExceeded:
		return none, nil, &model.Failure{Kind: model.TooLong, Lost: true, Message: "the conversation has filled the model's context window"}
	default:
		return none, nil, &model.Failure{Kind: model.Temporary, Lost: true, Message: fmt.Sprintf("the reply stopped with %q", m.StopReason)}
	}
	out, err := anthropicReply(m, args, finished)
	if err != nil {
		return none, nil, err
	}
	u := m.Usage
	used := model.Usage{Tokens: u.InputTokens + u.CacheCreationInputTokens + u.OutputTokens, CachedTokens: u.CacheReadInputTokens}
	if used == (model.Usage{}) {
		return out, nil, nil
	}
	return out, &used, nil
}

// anthropicReply takes over a finished message. Raw holds its blocks as they
// must be sent back. A reply that was cut off loses its tool calls.
func anthropicReply(m anthropic.Message, args map[int64]*strings.Builder, finished map[int64]bool) (model.Message, error) {
	out := model.Message{Role: "assistant", Cut: m.StopReason == anthropic.StopReasonMaxTokens}
	var kept []anthropic.ContentBlockParamUnion
	last := 0 // the blocks up to the last one that is not only thinking
	for i, b := range m.Content {
		if out.Cut && (!finished[int64(i)] || b.Type == "tool_use") || b.Type == "text" && b.Text == "" {
			continue
		}
		switch b.Type {
		case "text":
			out.Text += b.Text
		case "tool_use":
			written := args[int64(i)].String()
			if written == "" {
				written = string(object(string(b.Input)))
			}
			out.ToolCalls = append(out.ToolCalls, model.ToolCall{ID: b.ID, Name: b.Name, Args: written})
		}
		kept = append(kept, b.ToParam())
		if b.Type != "thinking" && b.Type != "redacted_thinking" {
			last = len(kept)
		}
	}
	if out.Cut {
		kept = kept[:last]
		if out.Text == "" {
			out.Text = model.CutOff
			return out, nil
		}
	}
	if len(kept) == 0 {
		return out, nil
	}
	raw, err := json.Marshal(kept)
	if err != nil {
		return out, &model.Failure{Kind: model.Temporary, Lost: true, Message: "the provider sent a reply that makes no sense", Err: err}
	}
	out.Raw = raw
	return out, nil
}

// anthropicParams builds a request. It reports whether that holds Raw parts.
func anthropicParams(r model.Request) (p anthropic.MessageNewParams, raw bool) {
	p = anthropic.MessageNewParams{Model: anthropic.Model(r.Model), MaxTokens: r.MaxOutput, CacheControl: anthropic.NewCacheControlEphemeralParam(),
		System: []anthropic.TextBlockParam{{Text: r.System}}}
	if p.MaxTokens == 0 {
		p.MaxTokens = defaultOutput
	}
	if r.Effort != "" {
		p.OutputConfig.Effort = anthropic.OutputConfigEffort(r.Effort)
	}
	for _, t := range r.Tools {
		p.Tools = append(p.Tools, anthropic.ToolUnionParam{OfTool: &anthropic.ToolParam{Name: t.Name, Description: anthropic.String(t.Description),
			InputSchema: param.Override[anthropic.ToolInputSchemaParam](t.Schema)}}) // the whole schema, even what the SDK has no field for
	}
	for _, t := range turns(r.Messages) {
		if t.reply != nil {
			blocks := rawBlocks(t.reply.Raw)
			raw = raw || blocks != nil
			if blocks == nil {
				blocks = rebuilt(t.reply)
			}
			p.Messages = append(p.Messages, anthropic.NewAssistantMessage(blocks...))
		}
		var next []anthropic.ContentBlockParamUnion
		for _, res := range t.results {
			b := anthropic.ToolResultBlockParam{ToolUseID: res.CallID, IsError: anthropic.Bool(res.Error != "")}
			if res.Text != "" {
				b.Content = []anthropic.ToolResultBlockParamContentUnion{{OfText: &anthropic.TextBlockParam{Text: res.Text}}}
			}
			for _, i := range res.Images {
				c := anthropic.ToolResultBlockParamContentUnion{OfText: &anthropic.TextBlockParam{Text: i.Missing()}}
				if i.Bytes != nil && res.Error == "" { // a failure may have only text
					c = anthropic.ToolResultBlockParamContentUnion{OfImage: &anthropic.ImageBlockParam{Source: anthropic.ImageBlockParamSourceUnion{
						OfBase64: &anthropic.Base64ImageSourceParam{Data: base64.StdEncoding.EncodeToString(i.Bytes), MediaType: anthropic.Base64ImageSourceMediaType(i.Type)}}}}
				}
				b.Content = append(b.Content, c)
			}
			next = append(next, anthropic.ContentBlockParamUnion{OfToolResult: &b})
		}
		for _, text := range t.texts {
			next = append(next, anthropic.NewTextBlock(text))
		}
		if next != nil {
			p.Messages = append(p.Messages, anthropic.NewUserMessage(next...))
		}
	}
	return p, raw
}

func rawBlocks(raw json.RawMessage) (blocks []anthropic.ContentBlockParamUnion) {
	var each []json.RawMessage
	if json.Unmarshal(raw, &each) != nil {
		return nil
	}
	for _, b := range each {
		blocks = append(blocks, param.Override[anthropic.ContentBlockParamUnion](b))
	}
	return blocks
}

func rebuilt(m *model.Message) (blocks []anthropic.ContentBlockParamUnion) {
	if m.Text != "" {
		blocks = append(blocks, anthropic.NewTextBlock(m.Text))
	}
	for _, c := range m.ToolCalls {
		blocks = append(blocks, anthropic.NewToolUseBlock(wireID(c), object(c.Args), toolName(c.Name)))
	}
	if blocks == nil {
		blocks = append(blocks, anthropic.NewTextBlock(noText))
	}
	return blocks
}
