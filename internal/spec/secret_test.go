package spec

import (
	"slices"
	"strings"
	"testing"
)

const secretTeam = `apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: orders-db}
spec:
  keys: [user, password]
  values: {host: db.internal}
  derived:
    url: "https://{{user | urlencode}}:{{password | urlencode}}@{{host}}/orders"
    fixed: "{{host}}"
  usableBy:
    - {kind: ModelEndpoint, name: claude}
---
apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: claude}
spec:
  provider: anthropic
  auth: {secretRef: {name: orders-db, key: url}}
  models:
    - {name: claude-opus-5-6}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: writer}
spec:
  description: Writes.
  prompt: {text: Write.}
  model: {endpointRef: claude, name: claude-opus-5-6, effort: high}
`

func TestDecodeSecret(t *testing.T) {
	objs, problems := Decode("x.yaml", strings.NewReader(secretTeam))
	problems = append(problems, Validate(objs, none)...)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	s := objs[0].Spec.(*Secret)
	if got := s.Needs("url"); !slices.Equal(got, []string{"password", "user"}) {
		t.Errorf("url needs %v", got)
	}
	if got := s.Needs("user"); !slices.Equal(got, []string{"user"}) {
		t.Errorf("user needs %v", got)
	}
	if len(s.Needs("fixed")) != 0 || !s.Has("fixed") || !s.Has("user") || s.Has("host") {
		t.Error("wrong keys")
	}
	if !s.AllowsUser(Key{Project: "default", Kind: "ModelEndpoint", Name: "claude"}) || s.AllowsUser(Key{Project: "default", Kind: "ModelEndpoint", Name: "other"}) {
		t.Error("wrong users")
	}
	if !slices.Contains(objs[1].Refs(), objs[0].Key()) {
		t.Error("the endpoint does not refer to the secret")
	}
}

func TestSecretProblems(t *testing.T) {
	other := "---\napiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: other}\nspec: {keys: [token]}\n"
	url := `"https://{{user | urlencode}}:{{password | urlencode}}@{{host}}/orders"`
	auth := "auth: {secretRef: {name: orders-db, key: url}}"
	tests := []struct{ name, old, new, code, field string }{
		{"no keys", "keys: [user, password]", "keys: []", "Required", "spec.keys"},
		{"digit first", "[user, password]", "[user, password, 1a]", "InvalidName", "spec.keys[2]"},
		{"hyphen", "[user, password]", "[user, password, a-b]", "InvalidName", "spec.keys[2]"},
		{"value name", "{host: db.internal}", "{host: db.internal, a-b: x}", "InvalidName", "spec.values.a-b"},
		{"key and value", "{host: db.internal}", "{host: db.internal, user: x}", "DuplicateName", "spec.values.user"},
		{"key twice", "[user, password]", "[user, password, user]", "DuplicateName", "spec.keys[2]"},
		{"derived and key", "fixed:", "user:", "DuplicateName", "spec.derived.user"},
		{"not a template", url, `"{{user"`, "InvalidTemplate", "spec.derived.url"},
		{"unknown key", url, `"{{token}}"`, "NotFound", "spec.derived.url"},
		{"derived of derived", url, `"{{fixed}}"`, "InvalidValue", "spec.derived.url"},
		{"unknown user kind", "kind: ModelEndpoint, name: claude", "kind: Endpoint, name: claude", "InvalidValue", "spec.usableBy[0].kind"},
		{"later user kind", "kind: ModelEndpoint, name: claude", "kind: PolicyHook, name: claude", "NotYetSupported", "spec.usableBy[0].kind"},
		{"user that uses none", "kind: ModelEndpoint, name: claude", "kind: Team, name: claude", "InvalidValue", "spec.usableBy[0].kind"},
		{"unknown secret", auth, "auth: {secretRef: {name: nope, key: url}}", "NotFound", "spec.auth.secretRef.name"},
		{"undeclared key", auth, "auth: {secretRef: {name: orders-db, key: nope}}", "NotFound", "spec.auth.secretRef.key"},
		{"plain value", auth, "auth: {secretRef: {name: orders-db, key: host}}", "NotFound", "spec.auth.secretRef.key"},
		{"empty auth", auth, "auth: {}", "Required", "spec.auth.secretRef"},
		{"not usable", "name: claude}\n---", "name: another}\n---", "NotAllowed", "spec.auth.secretRef"},
		{"http with key", auth, auth + "\n  url: http://10.0.0.1/v1", "InvalidValue", "spec.url"},
		{"not a url", auth, auth + "\n  url: api.example.com", "InvalidValue", "spec.url"},
		{"password in url", auth, auth + "\n  url: https://a:b@example.com", "InvalidValue", "spec.url"},
		{"no url", "provider: anthropic", "provider: openai-compatible", "Required", "spec.url"},
		{"unknown window", "- {name: claude-opus-5-6}", "- {name: claude-opus-5-6}\n    - {name: other}", "Required", "spec.models[1].contextWindow"},
		{"negative window", "- {name: claude-opus-5-6}", "- {name: claude-opus-5-6, contextWindow: -1}", "InvalidValue", "spec.models[0].contextWindow"},
		{"parameters", "effort: high", "parameters: {temperature: 1}", "InvalidValue", "spec.model.parameters"},
		{"effort", "effort: high", "effort: extreme", "InvalidValue", "spec.model.effort"},
		{"limits", auth, auth + "\n  limits: {requestsPerMinute: 5}", "NotYetSupported", "spec.limits"},
		{"role secrets", "prompt: {text: Write.}", "prompt: {text: Write.}\n  secrets: []", "NotYetSupported", "spec.secrets"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(secretTeam, tt.old) {
				t.Fatalf("nothing to replace: %q", tt.old)
			}
			objs, problems := Decode("x.yaml", strings.NewReader(strings.Replace(secretTeam, tt.old, tt.new, 1)+other))
			problems = append(problems, Validate(objs, none)...)
			for _, p := range problems {
				if p.Code == tt.code && p.Field == tt.field {
					return
				}
			}
			t.Errorf("want %s %s, got %+v", tt.code, tt.field, problems)
		})
	}
	ok := strings.Replace(secretTeam, auth, auth+"\n  url: http://127.0.0.1:8080/v1", 1)
	objs, problems := Decode("x.yaml", strings.NewReader(ok))
	if problems = append(problems, Validate(objs, none)...); len(problems) != 0 {
		t.Errorf("a server on this machine: %v", problems)
	}
}
