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

	WireID   string `json:"wireId,omitempty"`   // the provider's ID for it, if that is not ID
	Redacted bool   `json:"redacted,omitempty"` // a secret's value in Args was replaced
}

type ToolResult struct {
	CallID string `json:"callId"`
	Text   string `json:"text"`
	Error  string `json:"error,omitempty"` // a stable code, or empty on success

	Images []Image `json:"images,omitempty"`
}

// CutOff is the text of a reply that was cut off before it said anything.
const CutOff = "(cut off)"

// Message is one step of a conversation. Role is user, assistant or tool.
type Message struct {
	Role        string       `json:"role"`
	Text        string       `json:"text,omitempty"`
	ToolCalls   []ToolCall   `json:"toolCalls,omitempty"`
	ToolResults []ToolResult `json:"toolResults,omitempty"`

	Raw       json.RawMessage `json:"raw,omitempty"`       // the provider's own form of a reply, sent back as it is
	Reasoning string          `json:"reasoning,omitempty"` // reasoning that the provider wants back as text
	Summary   bool            `json:"summary,omitempty"`   // it replaces all turns before it, which stay stored
	Cut       bool            `json:"cut,omitempty"`       // the reply reached its size limit, and so has no tool calls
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

// Provider calls a model. Usage is nil if the provider did not report it. An
// error is a *Failure, unless ctx ended the call.
type Provider interface {
	Call(ctx context.Context, r Request) (Message, *Usage, error)
}

// Failure says why a call gave no reply, and so what to do about it.
type Failure struct {
	Kind    FailureKind
	After   time.Duration // to wait before another try; zero if the provider did not say
	Lost    bool          // tokens were probably used all the same
	Message string        // for people, so it holds nothing from the request; the host shortens it
	Err     error
}

type FailureKind int

const (
	Permanent  FailureKind = iota // a rejected key, no money left, an unknown model, a bad request
	Temporary                     // overload, a server error, a timeout, a lost connection
	Refused                       // the model declined
	TooLong                       // the input does not fit
	BadHistory                    // the provider rejects Raw parts that were sent back to it
)

func (e *Failure) Error() string {
	if e.Err == nil {
		return e.Message
	}
	return e.Message + ": " + e.Err.Error()
}
func (e *Failure) Unwrap() error { return e.Err }
