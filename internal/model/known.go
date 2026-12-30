package model

// Known holds facts about a model that its provider publishes.
type Known struct {
	ContextWindow, MaxOutput int64
	Efforts                  []string
}

var claude = Known{ContextWindow: 1_000_000, MaxOutput: 128_000, Efforts: []string{"low", "medium", "high", "xhigh", "max"}}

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
