// Package spec holds the resource types, and turns YAML or JSON into checked
// objects. A field that this version cannot act on is refused, never ignored.
package spec

import (
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"specter.dev/specter/internal/model"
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

// Object is one resource. Spec is *Role, *RuleSet, *ModelEndpoint, *Team,
// *TeamRun, *Workspace, *Secret, *ToolServer or *SandboxProfile, according to Kind.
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
	Description        string     `json:"description"`
	Prompt             Prompt     `json:"prompt"`
	Model              ModelRef   `json:"model"`
	RuleSets           []string   `json:"ruleSets,omitempty"`
	Tools              []UseTools `json:"tools,omitempty"`
	ToolRules          []ToolRule `json:"toolRules,omitempty"` // the first that matches decides
	Sandbox            Later      `json:"sandbox,omitempty"`
	Secrets            Later      `json:"secrets,omitempty"`
	Budget             Budget     `json:"budget,omitzero"`
	MaxConcurrentTasks int        `json:"maxConcurrentTasks"`
	Context            RoleCtx    `json:"context"`
	Restart            Restart    `json:"restart"`
	Placement          Later      `json:"placement,omitempty"`
	Runtime            string     `json:"runtime"`
	External           Later      `json:"external,omitempty"`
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
	Auth     *Auth           `json:"auth,omitempty"`
	Models   []EndpointModel `json:"models"`
	Limits   Later           `json:"limits,omitempty"`
}

type EndpointModel struct {
	Name          string `json:"name"`
	ContextWindow int64  `json:"contextWindow,omitempty"`
	Images        bool   `json:"images,omitempty"` // it can see images; known for Claude
}

// Window returns a model's context window, or 0 if it is not known.
func (e *ModelEndpoint) Window(name string) int64 {
	for _, m := range e.Models {
		if m.Name == name && m.ContextWindow > 0 {
			return m.ContextWindow
		}
	}
	k, _ := model.Lookup(e.Provider, name)
	return k.ContextWindow
}

// SeesImages reports whether a model accepts images.
func (e *ModelEndpoint) SeesImages(name string) bool {
	k, _ := model.Lookup(e.Provider, name)
	return k.Images || slices.ContainsFunc(e.Models, func(m EndpointModel) bool { return m.Name == name && m.Images })
}

type Team struct {
	Interactive       bool           `json:"interactive,omitempty"` // a run may wait for a person
	Entrypoint        string         `json:"entrypoint,omitempty"`
	Plan              []Planned      `json:"plan,omitempty"`
	Members           []Member       `json:"members"`
	Groups            []Group        `json:"groups,omitempty"`
	Hierarchy         []Authority    `json:"hierarchy,omitempty"`
	MessageTypes      []MessageType  `json:"messageTypes,omitempty"`
	Topics            Later          `json:"topics,omitempty"`
	Communication     Communication  `json:"communication,omitzero"`
	NoDirectPath      Later          `json:"noDirectPath,omitempty"`
	Exports           Later          `json:"exports,omitempty"`
	Workspaces        []WorkspaceUse `json:"workspaces,omitempty"`
	Parameters        []Parameter    `json:"parameters,omitempty"`
	RunBudget         Budget         `json:"runBudget,omitzero"`
	MaxConcurrentRuns Later          `json:"maxConcurrentRuns,omitempty"`
}

// RootTask is the name of a run's own task.
const RootTask = "root"

// Planned is a task that every run of the team starts with.
type Planned struct {
	Name                string          `json:"name"`
	Assignee            string          `json:"assignee"`
	Input               string          `json:"input"`
	DependsOn           []string        `json:"dependsOn,omitempty"`
	OnDependencyFailure string          `json:"onDependencyFailure"` // fail or run
	Review              *Review         `json:"review,omitempty"`
	ResultSchema        json.RawMessage `json:"resultSchema,omitempty"`
	Deadline            Duration        `json:"deadline,omitempty"` // default: the run's
	Budget              Budget          `json:"budget,omitzero"`
}

type Review struct {
	By        string `json:"by"`
	MaxRounds int    `json:"maxRounds"`
}

const DefaultMaxRounds = 3

type Group struct {
	Name    string   `json:"name"`
	Members []string `json:"members"`
}

// Authority gives a supervisor powers over members or groups.
type Authority struct {
	Supervisor string   `json:"supervisor"`
	Over       []string `json:"over"`
	Powers     []string `json:"powers"`
}

type MessageType struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
}

// TextType is the message type that every team has.
const TextType = "text"

// MessageKinds are the kinds this version sends, in alphabetical order.
var MessageKinds = []string{"ask", "tell"}

type Communication struct {
	Allow     []Rule          `json:"allow,omitempty"`
	Deny      []Rule          `json:"deny,omitempty"`
	Limits    MessageLimits   `json:"limits"`
	OnFailure FailurePolicies `json:"onFailure,omitzero"`
}

// IsZero leaves out rules that say nothing, so that teams stored before there
// were any still compare as unchanged.
func (c Communication) IsZero() bool {
	return c.Allow == nil && c.Deny == nil && c.Limits == defaultLimits && c.OnFailure == (FailurePolicies{})
}

// FailurePolicies says what follows when an agent's messages fail, for each
// class of failure. Without one, the sender gets the error and decides.
type FailurePolicies struct {
	Denied        *FailurePolicy `json:"denied,omitempty"`
	Invalid       *FailurePolicy `json:"invalid,omitempty"`
	Limited       *FailurePolicy `json:"limited,omitempty"`
	Undeliverable *FailurePolicy `json:"undeliverable,omitempty"`
	Timeout       *FailurePolicy `json:"timeout,omitempty"`
	Refused       *FailurePolicy `json:"refused,omitempty"`
}

type FailurePolicy struct {
	Action        string `json:"action"`                  // return, escalate or pause
	EscalateAfter int    `json:"escalateAfter,omitempty"` // failures within an hour; 0 is for the action's default
}

// ByClass gives the policies that are set.
func (f FailurePolicies) ByClass() map[string]FailurePolicy {
	set := map[string]FailurePolicy{}
	for class, p := range map[string]*FailurePolicy{"denied": f.Denied, "invalid": f.Invalid, "limited": f.Limited, "undeliverable": f.Undeliverable, "timeout": f.Timeout, "refused": f.Refused} {
		if p != nil {
			set[class] = *p
		}
	}
	return set
}

// After is how many failures it takes for the policy to act, or 0 if it never does.
func (p FailurePolicy) After() int {
	if p.EscalateAfter == 0 && (p.Action == "escalate" || p.Action == "pause") {
		return 1
	}
	return p.EscalateAfter
}

type Rule struct {
	From       []string `json:"from,omitempty"`
	To         []string `json:"to,omitempty"`
	Kinds      []string `json:"kinds,omitempty"`
	Types      []string `json:"types,omitempty"`
	Durability string   `json:"durability,omitempty"`
	Rate       string   `json:"rate,omitempty"`
}

type MessageLimits struct {
	Depth          int `json:"depth"`
	ThreadMessages int `json:"threadMessages"`
	Inbox          int `json:"inbox"`
}

var defaultLimits = MessageLimits{Depth: 16, ThreadMessages: 200, Inbox: 1000}

type Parameter struct {
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Default     *string `json:"default,omitempty"` // without one, each run must set it
}

// Expand gives the members that a member or group name stands for.
func (t *Team) Expand(name string) []string {
	for _, g := range t.Groups {
		if g.Name == name {
			return g.Members
		}
	}
	return []string{name}
}

// HasPower reports whether a member was given a power over another. Powers are
// never inherited, and none implies another.
func (t *Team) HasPower(supervisor, member, power string) bool {
	return slices.Contains(t.Supervisors(member, power), supervisor)
}

// Supervisors lists who holds a power over a member, or any power if none is
// given, in the order of the hierarchy.
func (t *Team) Supervisors(member, power string) (all []string) {
	for _, h := range t.Hierarchy {
		if power != "" && !slices.Contains(h.Powers, power) {
			continue
		}
		if slices.ContainsFunc(h.Over, func(o string) bool { return slices.Contains(t.Expand(o), member) }) {
			all = append(all, h.Supervisor)
		}
	}
	return all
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
	TeamRef    string            `json:"teamRef"`
	Mode       string            `json:"mode"`
	Task       *RunTask          `json:"task,omitempty"`
	Parameters map[string]string `json:"parameters,omitempty"`
	Budget     Budget            `json:"budget,omitzero"`
	Workspaces Later             `json:"workspaces,omitempty"`
	OnSuccess  string            `json:"onSuccess"`
	Paused     bool              `json:"paused,omitempty"`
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

// ToolRule decides about calls of a tool that the role has.
type ToolRule struct {
	Tool   string `json:"tool"`           // a built-in one, server/tool or server/*
	When   string `json:"when,omitempty"` // a condition in CEL; empty for every call
	Action string `json:"action"`         // allow or deny
	Reason string `json:"reason,omitempty"`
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
	"Secret":        func() any { return &Secret{} },
	"SandboxProfile": func() any {
		return &SandboxProfile{Driver: "container", Network: Network{Default: "deny"}, Limits: SandboxLimits{IdleStop: Duration(15 * time.Minute)}}
	},
	"ToolServer": func() any { return &ToolServer{StartTimeout: Duration(time.Minute)} },
	"Team":       func() any { return &Team{Communication: Communication{Limits: defaultLimits}} },
	"TeamRun":    func() any { return &TeamRun{Mode: "task", OnSuccess: "keep"} },
	"Workspace": func() any {
		return &Workspace{Files: Files{MaxSize: 5 << 30, MaxFileSize: 50 << 20, MergeOn: "commit"},
			Retention: Retention{Runs: Duration(30 * units['d']), Artifacts: Duration(90 * units['d'])}}
	},
}

var laterKinds = map[string]bool{"Task": true,
	"Project": true, "Host": true, "User": true, "AccessGrant": true, "Token": true,
	"PolicyHook": true, "EventSink": true, "Agent": true}

// Kinds lists the kinds this version accepts.
func Kinds() []string {
	return []string{"ModelEndpoint", "Role", "RuleSet", "SandboxProfile", "Secret", "Team", "TeamRun", "ToolServer", "Workspace"}
}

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

// ParseRate reads a rate such as 30/m: a number a second, minute or hour.
func ParseRate(s string) (n int, per time.Duration, err error) {
	count, unit, _ := strings.Cut(s, "/")
	per = map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour}[unit]
	n, err = strconv.Atoi(count)
	if err != nil || strconv.Itoa(n) != count || n < 1 || n > maxRate || per == 0 {
		return 0, 0, fmt.Errorf("%q is not a rate such as 1/s, 30/m or 100/h, with a number from 1 to %d", s, maxRate)
	}
	return n, per, nil
}

const maxRate = 100_000
