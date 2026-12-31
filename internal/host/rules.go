package host

import (
	"context"
	"encoding/json"
	"fmt"

	"specter.dev/specter/internal/spec"
	"specter.dev/specter/internal/toolrule"
)

// verdict is what a role's tool rules say about a call.
type verdict struct {
	denied bool
	rule   int    // the one that decided, from 1, or 0
	text   string // for the model
}

// condition is a rule that is ready to be used. One that cannot be compiled
// denies what it is about.
type condition struct {
	spec.ToolRule
	holds *toolrule.Condition
	err   error
}

func conditions(rules []spec.ToolRule) (all []condition) {
	for _, r := range rules {
		c, err := toolrule.Compile(r.When)
		all = append(all, condition{r, c, err})
	}
	return all
}

// judge finds the first rule about a call. A tool without one may run.
func (t *talk) judge(ctx context.Context, b builtinTool, args string) verdict {
	name := b.Name
	if b.server != "" {
		name = b.server + "/" + b.tool
	}
	a := t.a
	in := toolrule.Input{Args: json.RawMessage(args), Agent: a.Address, Member: a.Member, Run: a.Run.Name, Team: a.TeamName}
	if t.Task != nil {
		in.Task = t.Task.Name
	}
	for i, r := range a.rules {
		if !toolrule.Matches(r.Tool, name) {
			continue
		}
		yes, err := false, r.err
		if err == nil {
			yes, err = r.holds.Holds(ctx, in)
		}
		switch {
		case err != nil:
			return verdict{true, i + 1, fmt.Sprintf("A rule about this tool could not be checked, so the call was refused: %v", err)}
		case !yes:
		case r.Action == "allow":
			return verdict{}
		case r.Reason != "":
			return verdict{true, i + 1, "This call is not allowed: " + r.Reason}
		default:
			return verdict{true, i + 1, "A rule of your role does not allow this call."}
		}
	}
	return verdict{}
}
