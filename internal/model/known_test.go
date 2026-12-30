package model

import (
	"encoding/json"
	"testing"
)

func TestCheckParameters(t *testing.T) {
	for _, tt := range []struct {
		provider, parameters string
		ok                   bool
		output               int64
	}{
		{"anthropic", ``, true, 0},
		{"anthropic", `{}`, true, 0},
		{"anthropic", `{"max_tokens": 64000}`, true, 64000},
		{"anthropic", `{"max_tokens": 0}`, false, 0},
		{"anthropic", `{"max_tokens": 1.5}`, false, 0},
		{"anthropic", `{"max_tokens": "many"}`, false, 0},
		{"anthropic", `{"temperature": 1}`, false, 0},
		{"anthropic", `[1]`, false, 0},
		{"anthropic", `null`, true, 0},
		{"openai-compatible", `{"temperature": 0.5, "top_p": 1, "max_tokens": 9}`, true, 9},
		{"openai-compatible", `{"max_completion_tokens": 9}`, true, 9},
		{"openai-compatible", `{"max_completion_tokens": 9, "max_tokens": 9}`, false, 0},
		{"openai-compatible", `{"max_completion_tokens": -1}`, false, 0},
		{"openai-compatible", `{"model": "x"}`, false, 0},
		{"openai-compatible", `{"messages": []}`, false, 0},
		{"openai-compatible", `{"tools": []}`, false, 0},
		{"openai-compatible", `{"tool_choice": "none"}`, false, 0},
		{"openai-compatible", `{"stream": false}`, false, 0},
		{"openai-compatible", `{"stream_options": {}}`, false, 0},
		{"openai-compatible", `{"n": 2}`, false, 0},
	} {
		p := json.RawMessage(tt.parameters)
		if err := CheckParameters(tt.provider, p); (err == nil) != tt.ok {
			t.Errorf("%s %s: %v", tt.provider, tt.parameters, err)
		} else if n := OutputLimit(p); err == nil && n != tt.output {
			t.Errorf("%s: limit %d", tt.parameters, n)
		}
	}
}
