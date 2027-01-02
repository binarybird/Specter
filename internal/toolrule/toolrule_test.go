package toolrule

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestHolds(t *testing.T) {
	for _, tt := range []struct{ when, args, want string }{
		{``, `{}`, "true"},
		{`args.n == 7`, `{"n":7}`, "true"},
		{`args.n > 5`, `{"n":7.5}`, "true"},
		{`args.n > 5`, `{"n":3}`, "false"},
		{`args.path.startsWith("/docs/")`, `{"path":"/docs/a.md"}`, "true"},
		{`args.element.matches("(?i)buy|delete")`, `{"element":"Buy now"}`, "true"},
		{`run.team == "t" && run.name == "r1" && agent.member == "coder" && agent.address == "r1/coder-0" && task.name == "build"`, `{}`, "true"},
		{`args.missing == "x"`, `{}`, "error"},
		{`has(args.missing) && args.missing == "x"`, `{}`, "false"},
		{`has(args.missing)`, ``, "false"},
		{`args.s`, `{"s":"yes"}`, "error"},
		{`args.b`, `{"b":true}`, "true"},
		{`args.n > 5`, `{"n":"seven"}`, "error"},
		{`args == 1`, `not JSON`, "error"},
		{`args.path == "/ok"`, `{"path":"/etc","path":"/ok"}`, "error"},
		{`args.path == "/etc"`, `{"path":"/ok","Path":"/etc"}`, "error"},
		{`args.path == "/ok"`, `{"l":[{"a":{"x":1,"x":2}}],"path":"/ok"}`, "error"},
		{`args.path == "/ok"`, `{"l":[{"path":1},{"path":["path","path"]}],"path":"/ok"}`, "true"},
	} {
		c, err := Compile(tt.when)
		if err != nil {
			t.Fatalf("%s: %v", tt.when, err)
		}
		yes, err := c.Holds(t.Context(), Input{Args: json.RawMessage(tt.args), Task: "build", Agent: "r1/coder-0", Member: "coder", Run: "r1", Team: "t"})
		got := map[bool]string{true: "true", false: "false"}[yes]
		if err != nil {
			got = "error"
		}
		if got != tt.want || err != nil && yes {
			t.Errorf("%s with %s: %s, %v", tt.when, tt.args, got, err)
		}
	}
}

func TestCompileRefuses(t *testing.T) {
	for _, when := range []string{`args.n ==`, `secret.value == "x"`, `"text"`, `1 + 1`, `"` + strings.Repeat("x", 5000) + `" == ""`} {
		if _, err := Compile(when); err == nil {
			t.Errorf("accepted %.40s", when)
		}
	}
}

// Loops cannot keep a host busy. The real limit takes the race detector too long.
func TestCostLimit(t *testing.T) {
	c, err := compile(`args.l.all(a, args.l.all(b, args.l.all(c, a + b + c > 0)))`, costLimit/50)
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	list := "[" + strings.Repeat("1,", 2000) + "1]"
	if yes, err := c.Holds(t.Context(), Input{Args: json.RawMessage(`{"l":` + list + `}`)}); yes || err == nil {
		t.Errorf("%v, %v", yes, err)
	}
	if took := time.Since(began); took > 10*time.Second { // without the limit it takes hours; a busy machine may need a second
		t.Errorf("took %s", took)
	}
}

func TestMatches(t *testing.T) {
	for _, tt := range []struct {
		pattern, tool string
		want          bool
	}{{"send", "send", true}, {"send", "ask", false}, {"b/click", "b/click", true}, {"b/*", "b/click", true}, {"b/*", "bb/click", false}, {"b/*", "b", false}, {"b/click", "b/clicks", false}} {
		if got := Matches(tt.pattern, tt.tool); got != tt.want {
			t.Errorf("%s about %s: %v", tt.pattern, tt.tool, got)
		}
	}
}

// Files of ordinary size can be checked.
func TestLongText(t *testing.T) {
	text := strings.Repeat("some words ", 1<<20/11)
	args, _ := json.Marshal(map[string]string{"content": text})
	for _, when := range []string{`args.content.contains("BEGIN PRIVATE KEY")`, `args.content.matches("(?i)(password|secret|api[_-]?key)")`} {
		c, err := Compile(when)
		if err != nil {
			t.Fatal(err)
		}
		if yes, err := c.Holds(t.Context(), Input{Args: args}); yes || err != nil {
			t.Errorf("%s: %v, %v", when, yes, err)
		}
	}
}
