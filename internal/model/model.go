// Package model calls language models.
package model

import (
	"context"
	"encoding/json"
	"time"
)

type ToolCall struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Args string `json:"args"` // as the model wrote it, so possibly not valid JSON

	Redacted bool `json:"redacted,omitempty"` // a secret's value in Args was replaced
}

type ToolResult struct {
	CallID string `json:"callId"`
	Text   string `json:"text"`
	Error  string `json:"error,omitempty"` // a stable code, or empty on success
}

// Message is one step of a conversation. Role is user, assistant or tool.
type Message struct {
	Role        string       `json:"role"`
	Text        string       `json:"text,omitempty"`
	ToolCalls   []ToolCall   `json:"toolCalls,omitempty"`
	ToolResults []ToolResult `json:"toolResults,omitempty"`

	Raw       json.RawMessage `json:"raw,omitempty"`       // the provider's own form of a reply, sent back as it is
	Reasoning string          `json:"reasoning,omitempty"` // reasoning that the provider wants back as text
}

type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Schema      json.RawMessage `json:"schema"`
}

type Request struct {
	Model    string    `json:"model"`
	Effort   string    `json:"effort,omitempty"`
	System   string    `json:"system"`
	Messages []Message `json:"messages"`
	Tools    []Tool    `json:"tools,omitempty"`

	MaxOutput  int64           `json:"maxOutput,omitempty"`  // tokens in the reply, or 0 for the provider's default
	Parameters json.RawMessage `json:"parameters,omitempty"` // of the provider, from the role
	Key        Key             `json:"-"`
}

// Usage counts one call. Tokens is uncached input, cache writes and output.
type Usage struct {
	Tokens       int64 `json:"tokens"`
	CachedTokens int64 `json:"cachedTokens"`
}

// Provider calls a model. Usage is nil if the provider did not report it.
type Provider interface {
	Call(ctx context.Context, r Request) (Message, *Usage, error)
}

// TemporaryError may succeed if tried again.
type TemporaryError struct {
	After time.Duration // zero if the provider did not say
	Err   error
}

func (e *TemporaryError) Error() string { return e.Err.Error() }
func (e *TemporaryError) Unwrap() error { return e.Err }
