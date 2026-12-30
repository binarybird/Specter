package host

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/spec"
)

// peek is a step that goes on: a reply without a tool call soon rests.
const peek = "  - {toolCalls: [{name: contacts}], delay: 300ms}\n"

var anthropicKey = spec.Key{Project: "default", Kind: "Secret", Name: "anthropic-key"}

// startKeyed runs the one-agent team with an endpoint that needs the named key.
func startKeyed(t *testing.T, script, key string) *rig {
	t.Helper()
	b, err := os.ReadFile("../spec/testdata/one-agent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defs := "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: anthropic-key}\nspec: {keys: [apiKey], derived: {long: 'v1-{{apiKey}}'}}\n---\n" +
		strings.Replace(string(b), "provider: anthropic\n", "provider: anthropic\n  auth: {secretRef: {name: anthropic-key, key: "+key+"}}\n", 1)
	return startDefs(t, script, defs+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: solo, task: {input: {text: Say hello}}, budget: {tokens: 1000000}}\n", func(o *Options) {
		if err := o.Control.(*control.Control).Open(ctx); err != nil {
			t.Fatal(err)
		}
	})
}

func (r *rig) set(value string) {
	r.Helper()
	r.n++
	if err := r.SetSecret(ctx, by(fmt.Sprint("set", r.n)), anthropicKey, "apiKey", []byte(value), false); err != nil {
		r.Fatal(err)
	}
}

// keys lists what the provider was given, call by call.
func (r *rig) keys() (all []string) {
	for _, q := range r.model.requests() {
		all = append(all, q.Key.Value())
	}
	return all
}

func TestReplyLimit(t *testing.T) {
	a := control.Assignment{Endpoint: spec.ModelEndpoint{Provider: "anthropic"}}
	for _, tt := range []struct {
		model, parameters string
		want              int64
	}{{"test-model", "", 32000}, {"claude-haiku-5-5", `{"max_tokens": 64000}`, 64000}, {"claude-haiku-5-5", `{"max_tokens": 900000}`, 128000}, {"test-model", `{"max_tokens": 5}`, 5}} {
		a.Role.Model.Name, a.Role.Model.Parameters = tt.model, []byte(tt.parameters)
		if got := replyLimit(a); got != tt.want {
			t.Errorf("%s %s: %d", tt.model, tt.parameters, got)
		}
	}
}

func TestKeyReachesProvider(t *testing.T) {
	for key, want := range map[string]string{"apiKey": "the first key", "long": "v1-the first key"} {
		t.Run(key, func(t *testing.T) {
			r := startKeyed(t, strings.Repeat("  - {toolCalls: [{name: contacts}]}\n", 9)+done, key)
			r.until("waiting for its key", func(s *control.RunStatus) bool {
				return s.Phase == "Pending" && s.Reason == "SecretNotSet: anthropic-key.apiKey"
			})
			r.set("the first key")
			r.succeeds()
			if got := r.keys(); len(got) != 10 || strings.Count(strings.Join(got, "|")+"|", want+"|") != 10 {
				t.Errorf("%q", got)
			}
			if n := r.count("secret.fetched"); n != 1 {
				t.Errorf("fetched %d times", n)
			}
		})
	}
}

func TestRotation(t *testing.T) {
	r := startKeyed(t, peek+peek+done, "apiKey")
	r.set("the first key")
	r.calls(1)
	r.set("the second key")
	r.succeeds()
	if got := strings.Join(r.keys(), ", "); got != "the first key, the second key, the second key" {
		t.Error(got)
	}
	if n := r.count("secret.fetched"); n != 2 {
		t.Errorf("fetched %d times", n)
	}
}

func TestUsableByIsLive(t *testing.T) {
	r := startKeyed(t, peek+done, "apiKey")
	r.set("the first key")
	r.calls(1)
	allow := func(name string) {
		r.apply("apiVersion: specter/v1alpha1\nkind: ModelEndpoint\nmetadata: {name: scripted}\nspec: {provider: anthropic, models: [{name: test-model, contextWindow: 200000}]}\n---\n" +
			"apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: anthropic-key}\nspec: {keys: [apiKey], usableBy: [{kind: ModelEndpoint, name: " + name + "}]}\n")
	}
	allow("other")
	s := r.agentIs("Paused", "SecretNotAllowed")
	if len(r.keys()) != 1 || !strings.Contains(s.Agents[0].Message, "usableBy") || s.Used.Turns != 1 {
		t.Errorf("%d calls, %+v", len(r.keys()), s)
	}
	allow("scripted")
	if err := r.ResumeRun(ctx, by("resume"), run1); err != nil {
		t.Fatal(err)
	}
	if s := r.succeeds(); s.Agents[0].Message != "" {
		t.Errorf("%+v", s.Agents[0])
	}
}
