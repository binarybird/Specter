package model

import (
	"encoding/json"
	"fmt"
	"slices"
)

// Known holds facts about a model that its provider publishes.
type Known struct {
	ContextWindow, MaxOutput int64
	Efforts                  []string
	Images                   bool // it can see them
}

var claude = Known{ContextWindow: 1_000_000, MaxOutput: 128_000, Efforts: []string{"low", "medium", "high", "xhigh", "max"}, Images: true}

var known = map[[2]string]Known{
	{"anthropic", "claude-opus-5-6"}:   claude,
	{"anthropic", "claude-opus-5-5"}:   claude,
	{"anthropic", "claude-opus-5"}:     claude,
	{"anthropic", "claude-opus-4-8"}:   claude,
	{"anthropic", "claude-sonnet-5-6"}: claude,
	{"anthropic", "claude-sonnet-5-5"}: claude,
	{"anthropic", "claude-sonnet-5"}:   claude,
	{"anthropic", "claude-haiku-5-5"}:  claude,
}

// Lookup returns what Specter knows about a model. Others must be described
// in their ModelEndpoint.
func Lookup(provider, name string) (Known, bool) {
	k, ok := known[[2]string{provider, name}]
	return k, ok
}

// theirs lists what a request to an OpenAI-compatible provider sets itself.
var theirs = []string{"model", "messages", "tools", "tool_choice", "stream", "stream_options", "n"}

// CheckParameters says what is wrong with a role's parameters for a provider.
func CheckParameters(provider string, parameters json.RawMessage) error {
	if len(parameters) == 0 {
		return nil
	}
	var all map[string]json.RawMessage
	if json.Unmarshal(parameters, &all) != nil {
		return fmt.Errorf("must be an object")
	}
	limits := 0
	for name, value := range all {
		switch {
		case name == "max_tokens" || name == "max_completion_tokens" && provider != "anthropic":
			limits++
			if n := 0; json.Unmarshal(value, &n) != nil || n < 1 {
				return fmt.Errorf("%s must be a whole number above 0", name)
			}
		case provider == "anthropic":
			return fmt.Errorf("%s is not accepted; only max_tokens is", name)
		case slices.Contains(theirs, name):
			return fmt.Errorf("%s is set by Specter", name)
		}
	}
	if limits > 1 {
		return fmt.Errorf("give max_tokens or max_completion_tokens, not both")
	}
	return nil
}

// OutputLimit returns the reply size that parameters ask for, or 0.
func OutputLimit(parameters json.RawMessage) int64 {
	var p struct {
		MaxTokens           int64 `json:"max_tokens"`
		MaxCompletionTokens int64 `json:"max_completion_tokens"`
	}
	json.Unmarshal(parameters, &p) // it was checked when the role was applied
	return max(p.MaxTokens, p.MaxCompletionTokens)
}
