package host

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/mcp"
	"specter.dev/specter/internal/spec"
)

func (r *rig) denials() []audit.Entry {
	r.Helper()
	all, err := audit.List(ctx, r.pool, audit.Filter{Stream: "default", Action: "tool.denied"})
	if err != nil {
		r.Fatal(err)
	}
	return all
}

// ruled gives the role of serverTeam tool rules.
func ruled(rules string) []string {
	return []string{"  description: Uses tools.\n", "  description: Uses tools.\n  toolRules: [" + rules + "]\n"}
}

func TestRuleOnServerTool(t *testing.T) {
	for name, tt := range map[string]struct {
		rules, code, text string
		rule              int // which denied; 0 for none
	}{
		"denied":            {`{tool: srv/change, when: args.n == 1, action: deny, reason: Stay out.}`, "ToolDenied", "Stay out.", 1},
		"denied by server":  {`{tool: srv/look, action: deny}, {tool: srv/*, action: deny}`, "ToolDenied", "does not allow", 2},
		"other arguments":   {`{tool: srv/change, when: args.n == 2, action: deny}`, "", "did change", 0},
		"first rule wins":   {`{tool: srv/change, when: args.n == 1, action: allow}, {tool: srv/*, action: deny}`, "", "did change", 0},
		"cannot be checked": {`{tool: srv/change, when: args.path == "/x", action: allow}`, "ToolDenied", "path", 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := &stand{}
			r := startTools(t, s, use1("change")+done, nil, ruled(tt.rules)...)
			r.one(tt.code, tt.text)
			_, _, calls := s.count()
			denied := r.denials()
			if tt.rule == 0 {
				if calls != 1 || len(denied) != 0 {
					t.Errorf("%d calls, %+v", calls, denied)
				}
				return
			}
			if calls != 0 || len(denied) != 1 || denied[0].Details["rule"] != float64(tt.rule) || r.count("tool.started") != 0 {
				t.Errorf("%d calls, %+v", calls, denied)
			}
		})
	}
}

func TestRuleOnBuiltin(t *testing.T) {
	s := &stand{}
	r := startTools(t, s, "  - {toolCalls: [{name: contacts}], usage: {tokens: 10}}\n"+done, nil,
		ruled(`{tool: contacts, when: 'run.team == "tools" && agent.member == "user" && task.name == "root"', action: deny}`)...)
	r.succeeds()
	if d := r.denials(); len(d) != 1 || d[0].Target.Name != "contacts" || d[0].Details["rule"] != 1.0 {
		t.Errorf("%+v", d)
	}
}

// A call that had started when its host was killed is judged the same again,
// because the arguments a rule sees are the stored ones. So it is settled.
func TestStartedCallIsNotDenied(t *testing.T) {
	first := make(chan struct{})
	var once sync.Once
	s := &stand{call: func(ctx context.Context, _ *stood, _, _ string) (mcp.Result, error) {
		once.Do(func() { close(first) })
		<-ctx.Done()
		return mcp.Result{}, &mcp.Error{Sent: true, Err: ctx.Err()}
	}}
	rules := ruled(`{tool: srv/change, when: 'args.key != "sent-in-clear"', action: deny}`)
	r := startTools(t, s, "  - {toolCalls: [{name: srv__change, args: {n: 1, key: sent-in-clear}}], usage: {tokens: 10}}\n"+done, nil,
		append(rules, "timeout: 1s", "timeout: 1m")...)
	select {
	case <-first:
	case <-time.After(20 * time.Second):
		t.Fatalf("no call began: %+v", r.denials())
	}
	r.setToken("sent-in-clear") // a new secret does not change what is stored
	r.host.kill(r.status().Agents[0].UID)
	r.one("ToolOutcomeUnknown", "may or may not")
	if d := r.denials(); len(d) != 0 {
		t.Errorf("%+v", d)
	}
}

// Validation knows exactly the tools that agents can have.
func TestBuiltinToolNames(t *testing.T) {
	var names []string
	for _, b := range allTools {
		names = append(names, b.Name)
	}
	slices.Sort(names)
	want := slices.Sorted(slices.Values(spec.BuiltinTools))
	if !slices.Equal(names, want) {
		t.Errorf("tools:\n%s\nin spec:\n%s", strings.Join(names, " "), strings.Join(want, " "))
	}
}

// A rule that cannot be compiled, which validation prevents, denies.
func TestBrokenRule(t *testing.T) {
	x := &talk{a: &agent{Assignment: control.Assignment{}, rules: conditions([]spec.ToolRule{{Tool: "srv/*", When: "args.", Action: "allow"}})}}
	if v := x.judge(t.Context(), builtinTool{server: "srv", tool: "look"}, `{}`); !v.denied || v.rule != 1 {
		t.Errorf("%+v", v)
	}
}
