package secret

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
)

var orders = map[string]string{"user": "bob", "password": `p@s:s/w"rd`, "host": "db.internal", "a": "a?b>c~", "b": "2"}

func build(t *testing.T, text string) string {
	t.Helper()
	p, err := Parse(text)
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	s, err := p.Build(func(n string) string { return orders[n] })
	if err != nil {
		t.Fatalf("%s: %v", text, err)
	}
	return s
}

func TestTemplate(t *testing.T) {
	for text, want := range map[string]string{
		"postgres://{{user | urlencode}}:{{password | urlencode}}@{{host}}/orders": "postgres://bob:p%40s%3As%2Fw%22rd@db.internal/orders",
		"{{'{{'}}x}}":                   "{{x}}",
		"{{ '}}' }}":                    "}}",
		"{{a | base64 | urlencode}}":    "YT9iPmN%2B",
		"{{a|base64url}}":               "YT9iPmN-",
		"{{concat(a,'|', b)}}":          "a?b>c~|2",
		"plain }} { text":               "plain }} { text",
		"{{a}}{{b}}":                    "a?b>c~2",
		"{{a | urlencode | urlencode}}": "a%253Fb%253Ec~",
	} {
		if got := build(t, text); got != want {
			t.Errorf("%s: got %q, want %q", text, got, want)
		}
	}
	basic, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(build(t, "Basic {{concat(user, ':', password) | base64}}"), "Basic "))
	if err != nil || string(basic) != `bob:p@s:s/w"rd` {
		t.Errorf("basic: %q %v", basic, err)
	}
	var v struct{ Password string }
	if err := json.Unmarshal([]byte(build(t, `{"password": {{password | json}}}`)), &v); err != nil || v.Password != orders["password"] {
		t.Errorf("json: %+v %v", v, err)
	}
	p, _ := Parse("{{b}}{{concat(a, 'x', b)}}{{a}}")
	if got := p.Names(); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("names: %v", got)
	}
}

func TestTemplateProblems(t *testing.T) {
	for text, at := range map[string]string{
		"{{": "character 3", "{{a": "character 4", "{{}}": "character 3", "{{a |}}": "character 6", "{{a | upper}}": "character 7",
		"{{a b}}": "character 5", "{{concat()}}": "character 10", "{{concat(concat(a, b), c)}}": "character 16",
		"{{'x}}": "character 3", "é{{env.HOME}}": "character 7", "{{concat(a b)}}": "character 12", "{{concat(a,)}}": "character 12", "{{1a}}": "character 3",
	} {
		if _, err := Parse(text); err == nil || !strings.Contains(err.Error(), at+":") {
			t.Errorf("%s: %v, want %s", text, err, at)
		}
	}
}

func TestTemplateSize(t *testing.T) {
	p, _ := Parse("x{{a}}")
	size := func(n int) error {
		_, err := p.Build(func(string) string { return strings.Repeat("a", n) })
		return err
	}
	if err := size(64<<10 - 1); err != nil {
		t.Error(err)
	}
	if err := size(64 << 10); !errors.Is(err, ErrTooLarge) {
		t.Error(err)
	}
	p, _ = Parse("{{a" + strings.Repeat(" | base64", 200) + "}}") // must not use up the memory
	if err := size(100); !errors.Is(err, ErrTooLarge) {
		t.Error(err)
	}
}
