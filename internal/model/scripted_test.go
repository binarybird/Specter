package model

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const script = `
replies:
  - {text: "Thinking about it.", usage: {tokens: 100}}
  - toolCalls: [{name: task_complete, args: {text: "Done."}}]
    usage: {tokens: 50, cachedTokens: 80}
    delay: 1ms
`

func load(t *testing.T, s string) *Scripted {
	t.Helper()
	p, err := LoadScript(strings.NewReader(s))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func after(n int) Request {
	r := Request{System: "sys", Messages: []Message{{Role: "user", Text: "go"}}}
	for range n {
		r.Messages = append(r.Messages, Message{Role: "assistant", Text: "x"})
	}
	return r
}

func TestScriptChoosesByHistory(t *testing.T) {
	ctx := context.Background()
	for range 2 { // a fresh provider continues at the same place
		m, u, err := load(t, script).Call(ctx, after(1))
		if err != nil || len(m.ToolCalls) != 1 || m.ToolCalls[0].Name != "task_complete" || m.ToolCalls[0].Args != `{"text":"Done."}` ||
			m.ToolCalls[0].ID == "" || *u != (Usage{Tokens: 50, CachedTokens: 80}) || m.Role != "assistant" {
			t.Errorf("%+v %+v %v", m, u, err)
		}
	}
	m, u, err := load(t, script).Call(ctx, after(0))
	if err != nil || m.Text != "Thinking about it." || u.Tokens != 100 {
		t.Errorf("%+v %+v %v", m, u, err)
	}
}

func TestScriptExhausted(t *testing.T) {
	_, _, err := load(t, script).Call(context.Background(), after(2))
	var f *Failure
	if !errors.As(err, &f) || f.Kind != Permanent || !strings.Contains(f.Message, "reply 3") {
		t.Errorf("got %v", err)
	}
}

func TestScriptErrorsHappenOnce(t *testing.T) {
	p := load(t, "replies:\n  - {error: temporary}\n  - {text: ok}\n  - {error: permanent}\n  - {text: later}\n")
	ctx := context.Background()
	_, _, err := p.Call(ctx, after(0))
	var f *Failure
	if !errors.As(err, &f) || f.Kind != Temporary {
		t.Fatalf("got %v", err)
	}
	if m, u, err := p.Call(ctx, after(0)); err != nil || m.Text != "ok" || u != nil {
		t.Errorf("%+v %v %v", m, u, err)
	}
	if _, _, err := p.Call(ctx, after(1)); !errors.As(err, &f) || f.Kind != Permanent {
		t.Errorf("got %v", err)
	}
	if m, _, err := p.Call(ctx, after(1)); err != nil || m.Text != "later" {
		t.Errorf("%+v %v", m, err)
	}
}

func TestScriptMatch(t *testing.T) {
	p := load(t, "replies:\n  - {match: apples, text: about apples}\n  - {match: pears, text: about pears}\n  - {text: end}\n")
	r := Request{Messages: []Message{{Role: "user", Text: "tell me of pears"}}}
	if m, _, err := p.Call(context.Background(), r); err != nil || m.Text != "about pears" {
		t.Errorf("%+v %v", m, err)
	}
	r.Messages = append(r.Messages, Message{Role: "assistant"})
	if m, _, err := p.Call(context.Background(), r); err != nil || m.Text != "end" {
		t.Errorf("%+v %v", m, err)
	}
}

func TestScriptCancel(t *testing.T) {
	p := load(t, "replies:\n  - {text: slow, delay: 1h}\n")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, _, err := p.Call(ctx, after(0)); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}
}

func TestScriptChecked(t *testing.T) {
	for _, s := range []string{"replies: []", "replys: [{text: a}]", "replies: [{error: odd}]", "replies: [{delay: soon, text: a}]", ""} {
		if _, err := LoadScript(strings.NewReader(s)); err == nil {
			t.Errorf("%q accepted", s)
		}
	}
}

func TestScriptMatchesAll(t *testing.T) {
	s, err := LoadScript(strings.NewReader("replies:\n  - {match: [one, two], text: both}\n  - {match: one, toolCalls: [{name: reply, args: {message: $message, deep: [see $message]}}]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	ask := func(texts ...string) Message {
		var ms []Message
		for _, x := range texts {
			ms = append(ms, Message{Role: "user", Text: x})
		}
		m, _, err := s.Call(context.Background(), Request{Messages: ms})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := ask("one", "two"); m.Text != "both" {
		t.Errorf("%+v", m)
	}
	if m := ask("one", "Message m3 from a", "Message m12 from b"); m.ToolCalls[0].Args != `{"deep":["see m12"],"message":"m12"}` {
		t.Errorf("%+v", m)
	}
	if _, err := LoadScript(strings.NewReader("replies:\n  - {match: {a: b}}\n")); err == nil {
		t.Error("a map was accepted")
	}
}

func TestScriptPattern(t *testing.T) {
	s := load(t, `replies:
  - {pattern: '"name":"x"[^}]*"yours":true', text: mine}
  - {match: put, toolCalls: [{name: note, args: {see: "artifact:$artifact"}}]}
`)
	ask := func(results ...ToolResult) Message {
		m, _, err := s.Call(context.Background(), Request{Messages: []Message{{Role: "user", Text: "put"}, {Role: "tool", ToolResults: results}}})
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	if m := ask(ToolResult{Text: `{"items":[{"name":"x","holder":"a","yours":true}]}`}); m.Text != "mine" {
		t.Errorf("%+v", m)
	}
	if m := ask(ToolResult{Text: `[{"name":"x","holder":"a"},{"name":"y","yours":true}]`}, ToolResult{Text: `{"id":"a3"}`}, ToolResult{Text: `{"id":"a12"}`}, ToolResult{Text: `{"id":"r7"}`}); m.ToolCalls == nil ||
		m.ToolCalls[0].Args != `{"see":"artifact:a12"}` {
		t.Errorf("%+v", m)
	}
	if _, err := LoadScript(strings.NewReader("replies:\n  - {pattern: '(', text: a}\n")); err == nil {
		t.Error("a broken pattern was accepted")
	}
}

func TestScriptOutcomes(t *testing.T) {
	ctx := context.Background()
	p := load(t, "replies:\n  - {error: refused}\n  - {error: tooLong}\n  - {error: badHistory}\n  - {text: half, cut: true, reasoning: why, toolCalls: [{name: x, id: mine}]}\n")
	for _, kind := range []FailureKind{Refused, TooLong, BadHistory} {
		_, _, err := p.Call(ctx, after(0))
		var f *Failure
		if !errors.As(err, &f) || f.Kind != kind || f.Message == "" {
			t.Errorf("%v, want kind %d", err, kind)
		}
	}
	m, _, err := p.Call(ctx, after(0))
	if err != nil || !m.Cut || m.Reasoning != "why" || m.ToolCalls[0].ID != "mine" {
		t.Errorf("%+v %v", m, err)
	}
}
