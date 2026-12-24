// Package spec holds the resource types, and turns YAML or JSON into checked
// objects. A field that this version cannot act on is refused, never ignored.
package spec

import (
	"encoding/json"
	"fmt"
	"time"
)

const (
	APIVersion     = "specter/v1alpha1"
	DefaultProject = "default"
)

type Meta struct {
	Name    string            `json:"name"`
	Project string            `json:"project"`
	Labels  map[string]string `json:"labels,omitempty"`
}

// Object is one resource. Spec is *Role, *RuleSet, *ModelEndpoint, *Team or
// *TeamRun, according to Kind.
type Object struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Metadata   Meta   `json:"metadata"`
	Spec       any    `json:"spec"`
	Pos        string `json:"-"` // "file:line" of the object, when read from a file

	file  string
	lines map[string]int
}

type Key struct{ Project, Kind, Name string }

func (o *Object) Key() Key { return Key{o.Metadata.Project, o.Kind, o.Metadata.Name} }

func (k Key) String() string { return k.Kind + " " + k.Name }

type Problem struct {
	Object  Key    `json:"object"`
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Pos     string `json:"pos,omitempty"`
}

func (p Problem) String() string {
	s := p.Field + ": " + p.Message
	if p.Pos != "" {
		s = p.Pos + ": " + s
	}
	return s
}

// Budget limits work. Zero means no limit.
type Budget struct {
	Tokens       int64    `json:"tokens,omitempty"`
	CachedTokens int64    `json:"cachedTokens,omitempty"`
	Turns        int64    `json:"turns,omitempty"`
	ActiveTime   Duration `json:"activeTime,omitempty"`
}

type Role struct {
	Description        string   `json:"description"`
	Prompt             Prompt   `json:"prompt"`
	Model              ModelRef `json:"model"`
	RuleSets           []string `json:"ruleSets,omitempty"`
	Tools              Later    `json:"tools,omitempty"`
	ToolRules          Later    `json:"toolRules,omitempty"`
	Sandbox            Later    `json:"sandbox,omitempty"`
	Secrets            Later    `json:"secrets,omitempty"`
	Budget             Budget   `json:"budget,omitzero"`
	MaxConcurrentTasks int      `json:"maxConcurrentTasks"`
	Context            RoleCtx  `json:"context"`
	Restart            Restart  `json:"restart"`
	Placement          Later    `json:"placement,omitempty"`
	Runtime            string   `json:"runtime"`
	External           Later    `json:"external,omitempty"`
}

type Prompt struct {
	Text          string `json:"text,omitempty"`
	FromWorkspace Later  `json:"fromWorkspace,omitempty"`
}

type ModelRef struct {
	EndpointRef string          `json:"endpointRef"`
	Name        string          `json:"name"`
	Effort      string          `json:"effort,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type RoleCtx struct {
	CompactAt float64 `json:"compactAt"`
}

type Restart struct {
	MaxRestarts int      `json:"maxRestarts"`
	Window      Duration `json:"window"`
}

type RuleSet struct {
	Text  string `json:"text"`
	Order int    `json:"order"`
}

type ModelEndpoint struct {
	Provider string          `json:"provider"`
	URL      string          `json:"url,omitempty"`
	Auth     Later           `json:"auth,omitempty"`
	Models   []EndpointModel `json:"models"`
	Limits   Later           `json:"limits,omitempty"`
}

type EndpointModel struct {
	Name          string `json:"name"`
	ContextWindow int64  `json:"contextWindow,omitempty"`
}

type Team struct {
	Entrypoint        string   `json:"entrypoint,omitempty"`
	Plan              Later    `json:"plan,omitempty"`
	Members           []Member `json:"members"`
	Groups            Later    `json:"groups,omitempty"`
	Hierarchy         Later    `json:"hierarchy,omitempty"`
	MessageTypes      Later    `json:"messageTypes,omitempty"`
	Topics            Later    `json:"topics,omitempty"`
	Communication     Later    `json:"communication,omitempty"`
	NoDirectPath      Later    `json:"noDirectPath,omitempty"`
	Exports           Later    `json:"exports,omitempty"`
	Workspaces        Later    `json:"workspaces,omitempty"`
	Parameters        Later    `json:"parameters,omitempty"`
	RunBudget         Budget   `json:"runBudget,omitzero"`
	MaxConcurrentRuns Later    `json:"maxConcurrentRuns,omitempty"`
}

type Member struct {
	Name      string `json:"name"`
	RoleRef   string `json:"roleRef"`
	Count     Count  `json:"count"`
	Overrides Later  `json:"overrides,omitempty"`
}

// Count is written as a number, or as {initial, max} when agents may be spawned.
type Count struct{ Initial, Max int }

func (c Count) MarshalJSON() ([]byte, error) {
	if c.Initial == c.Max {
		return json.Marshal(c.Initial)
	}
	return json.Marshal(map[string]int{"initial": c.Initial, "max": c.Max})
}

func (c *Count) UnmarshalJSON(b []byte) error {
	var n int
	if json.Unmarshal(b, &n) == nil {
		if n < 1 {
			return fmt.Errorf("must be at least 1")
		}
		*c = Count{n, n}
		return nil
	}
	var m map[string]int
	if err := json.Unmarshal(b, &m); err != nil || len(m) != 2 {
		return fmt.Errorf("must be a number, or {initial, max}")
	}
	initial, ok1 := m["initial"]
	max, ok2 := m["max"]
	if !ok1 || !ok2 {
		return fmt.Errorf("must be a number, or {initial, max}")
	}
	if initial < 0 || max < 1 || initial > max {
		return fmt.Errorf("initial must be between 0 and max, and max at least 1")
	}
	*c = Count{initial, max}
	return nil
}

type TeamRun struct {
	TeamRef    string   `json:"teamRef"`
	Mode       string   `json:"mode"`
	Task       *RunTask `json:"task,omitempty"`
	Parameters Later    `json:"parameters,omitempty"`
	Budget     Budget   `json:"budget,omitzero"`
	Workspaces Later    `json:"workspaces,omitempty"`
	OnSuccess  string   `json:"onSuccess"`
	Paused     bool     `json:"paused,omitempty"`
}

type RunTask struct {
	Input        *TaskInput      `json:"input,omitempty"`
	ResultSchema json.RawMessage `json:"resultSchema,omitempty"`
	Deadline     Duration        `json:"deadline"`
}

type TaskInput struct {
	Text  string          `json:"text,omitempty"`
	Data  json.RawMessage `json:"data,omitempty"`
	Files Later           `json:"files,omitempty"`
}

// Later marks a field that the specification defines and this version refuses.
type Later []json.RawMessage

var kinds = map[string]func() any{
	"Role": func() any {
		return &Role{MaxConcurrentTasks: 1, Context: RoleCtx{0.8}, Runtime: "builtin",
			Restart: Restart{MaxRestarts: 5, Window: Duration(10 * time.Minute)}}
	},
	"RuleSet":       func() any { return &RuleSet{Order: 100} },
	"ModelEndpoint": func() any { return &ModelEndpoint{} },
	"Team":          func() any { return &Team{} },
	"TeamRun":       func() any { return &TeamRun{Mode: "task", OnSuccess: "keep"} },
}

var laterKinds = map[string]bool{"Task": true, "ToolServer": true, "SandboxProfile": true, "Workspace": true,
	"Secret": true, "Project": true, "Host": true, "User": true, "AccessGrant": true, "Token": true,
	"PolicyHook": true, "EventSink": true, "Agent": true}

// Kinds lists the kinds this version accepts.
func Kinds() []string { return []string{"ModelEndpoint", "Role", "RuleSet", "Team", "TeamRun"} }

// UnmarshalJSON reads an object that was checked before it was stored.
func (o *Object) UnmarshalJSON(b []byte) error {
	var raw struct {
		APIVersion string          `json:"apiVersion"`
		Kind       string          `json:"kind"`
		Metadata   Meta            `json:"metadata"`
		Spec       json.RawMessage `json:"spec"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	s, err := DecodeSpec(raw.Kind, raw.Spec)
	*o = Object{APIVersion: raw.APIVersion, Kind: raw.Kind, Metadata: raw.Metadata, Spec: s}
	return err
}

// DecodeSpec reads the stored spec of a kind.
func DecodeSpec(kind string, b []byte) (any, error) {
	create, ok := kinds[kind]
	if !ok {
		return nil, fmt.Errorf("unknown kind %q", kind)
	}
	s := create()
	return s, json.Unmarshal(b, s)
}
