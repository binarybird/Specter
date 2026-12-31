// Package toolrule evaluates the conditions of a role's tool rules, which are
// written in CEL. Nothing else uses the CEL library.
package toolrule

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/cel-go/cel"
)

// Input is what a condition may look at.
type Input struct {
	Args                           json.RawMessage
	Task, Agent, Member, Run, Team string
}

// Condition is a compiled condition. It may be used by several goroutines.
type Condition struct{ program cel.Program }

const (
	maxLength = 4 << 10
	costLimit = 1_000_000 // of CEL's own units: a megabyte of text, or a second of nested loops
)

var environment = sync.OnceValues(func() (*cel.Env, error) {
	words := cel.MapType(cel.StringType, cel.StringType)
	return cel.NewEnv(cel.Variable("args", cel.DynType), cel.Variable("task", words), cel.Variable("agent", words), cel.Variable("run", words))
})

// Compile checks a condition. An empty one always holds.
func Compile(when string) (*Condition, error) { return compile(when, costLimit) }

func compile(when string, limit uint64) (*Condition, error) {
	if when == "" {
		return &Condition{}, nil
	}
	if len(when) > maxLength {
		return nil, fmt.Errorf("a condition has at most %d characters", maxLength)
	}
	env, err := environment()
	if err != nil {
		return nil, err
	}
	ast, issues := env.Compile(when)
	if issues.Err() != nil {
		return nil, errors.New(strings.TrimSpace(issues.String()))
	}
	if t := ast.OutputType(); !t.IsExactType(cel.BoolType) && !t.IsExactType(cel.DynType) {
		return nil, fmt.Errorf("a condition must be true or false, not a %s", t)
	}
	p, err := env.Program(ast, cel.CostLimit(limit), cel.InterruptCheckFrequency(1000))
	if err != nil {
		return nil, err
	}
	return &Condition{p}, nil
}

// Holds evaluates the condition. An error means that nobody can tell.
func (c *Condition) Holds(ctx context.Context, in Input) (bool, error) {
	if c.program == nil {
		return true, nil
	}
	args := any(map[string]any{})
	if len(in.Args) > 0 {
		if err := json.Unmarshal(in.Args, &args); err != nil {
			return false, err
		}
		if name, twice := repeated(in.Args); twice {
			return false, fmt.Errorf("the arguments contain %q twice", name)
		}
	}
	v, _, err := c.program.ContextEval(ctx, map[string]any{"args": args, "task": map[string]string{"name": in.Task},
		"agent": map[string]string{"address": in.Agent, "member": in.Member}, "run": map[string]string{"name": in.Run, "team": in.Team}})
	if err != nil {
		return false, err
	}
	yes, ok := v.Value().(bool)
	if !ok {
		return false, errors.New("the condition is neither true nor false")
	}
	return yes, nil
}

// repeated finds a name that valid JSON has twice in one object. A rule would
// see one of the values, and the tool perhaps the other.
func repeated(doc json.RawMessage) (string, bool) {
	d := json.NewDecoder(bytes.NewReader(doc))
	type level struct {
		names map[string]bool // nil in an array
		value bool            // a name's value is next
	}
	var in []level
	for {
		tok, err := d.Token()
		if err != nil {
			return "", false
		}
		if end := tok == json.Delim('}') || tok == json.Delim(']'); end {
			in = in[:len(in)-1]
			continue
		}
		if n := len(in); n > 0 && in[n-1].names != nil {
			top := &in[n-1]
			if !top.value {
				name := tok.(string)
				same := strings.ToLower(strings.ToUpper(name)) // many decoders ignore case
				if top.names[same] {
					return name, true
				}
				top.names[same], top.value = true, true
				continue
			}
			top.value = false
		}
		switch tok {
		case json.Delim('{'):
			in = append(in, level{names: map[string]bool{}})
		case json.Delim('['):
			in = append(in, level{})
		}
	}
}

// Matches reports whether a rule for pattern is about a tool: a built-in one,
// or server/tool. A rule for server/* is about all tools of a server.
func Matches(pattern, tool string) bool {
	if server, ok := strings.CutSuffix(pattern, "/*"); ok {
		return strings.HasPrefix(tool, server+"/")
	}
	return pattern == tool
}
