package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// The subset of the Specter spec that the prototype understands. Fields it does
// not list are ignored, and loadSpec reports the ones that matter.

type object struct {
	Kind     string
	Metadata struct{ Name string }
	Spec     yaml.Node
}

type RuleSet struct{ Text string }

type Endpoint struct {
	Provider string
	URL      string
	Models   []struct{ Name string }
}

type Budget struct {
	Tokens int64
	Turns  int
}

type Role struct {
	Description string
	Prompt      struct{ Text string }
	Model       struct {
		EndpointRef  string `yaml:"endpointRef"`
		Name, Effort string
	}
	RuleSets []string `yaml:"ruleSets"`
	Tools    []struct {
		ServerRef string `yaml:"serverRef"`
		Allow     []string
	}
	ToolRules []yaml.Node `yaml:"toolRules"`
	Sandbox   *yaml.Node
	Budget    Budget
}

type ToolServer struct {
	Local *struct {
		ProfileRef string `yaml:"profileRef"`
		Command    []string
		Args       []string
		Artifacts  string
	}
	Remote *yaml.Node
}

type Profile struct {
	Image     string
	Resources struct {
		CPU, Memory, Shm string
		Pids             int
	}
	Network struct {
		Default string
		Allow   []struct {
			Host string
			Port int
		}
	}
}

type Workspace struct {
	Collections []struct {
		Name    string
		Guarded []string
		Schema  map[string]any
	}
}

type PlanTask struct {
	Name, Assignee, Input string
	DependsOn             []string `yaml:"dependsOn"`
}

type Access struct {
	Members                       []string
	Files, Collections, Artifacts string
	WorkLog                       string `yaml:"workLog"`
}

type Team struct {
	Entrypoint string
	RunBudget  Budget `yaml:"runBudget"`
	Parameters []struct{ Name, Default string }
	Members    []struct {
		Name    string
		RoleRef string `yaml:"roleRef"`
	}
	Groups []struct {
		Name    string
		Members []string
	}
	Plan          []PlanTask
	Communication *yaml.Node
	Workspaces    []struct {
		WorkspaceRef string `yaml:"workspaceRef"`
		Access       []Access
	}
}

type TeamRun struct {
	TeamRef    string `yaml:"teamRef"`
	Parameters map[string]string
	Task       struct{ Input struct{ Text string } }
	Budget     Budget
}

type Spec struct {
	Rules      map[string]RuleSet
	Endpoints  map[string]Endpoint
	Roles      map[string]Role
	Servers    map[string]ToolServer
	Profiles   map[string]Profile
	Workspaces map[string]Workspace
	Teams      map[string]Team
	Run        TeamRun
	RunName    string
	Notes      []string // spec features this prototype does not enforce
}

func loadSpec(path string) (*Spec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s := &Spec{Rules: map[string]RuleSet{}, Endpoints: map[string]Endpoint{}, Roles: map[string]Role{},
		Servers: map[string]ToolServer{}, Profiles: map[string]Profile{}, Workspaces: map[string]Workspace{}, Teams: map[string]Team{}}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	for {
		var o object
		if err := dec.Decode(&o); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		n := o.Metadata.Name
		var e error
		switch o.Kind {
		case "RuleSet":
			e = put(s.Rules, n, &o)
		case "ModelEndpoint":
			e = put(s.Endpoints, n, &o)
		case "Role":
			e = put(s.Roles, n, &o)
		case "ToolServer":
			e = put(s.Servers, n, &o)
		case "SandboxProfile":
			e = put(s.Profiles, n, &o)
		case "Workspace":
			e = put(s.Workspaces, n, &o)
		case "Team":
			e = put(s.Teams, n, &o)
		case "TeamRun":
			if s.RunName != "" {
				return nil, errors.New("the prototype takes one TeamRun per file")
			}
			s.RunName, e = n, o.Spec.Decode(&s.Run)
		case "Secret": // credentials come from the environment
		default:
			s.Notes = append(s.Notes, o.Kind+" objects are ignored")
		}
		if e != nil {
			return nil, fmt.Errorf("%s %s: %w", o.Kind, n, e)
		}
	}
	return s, s.check()
}

// useEndpoint moves every role to the first model of the ModelEndpoint in a file.
func (s *Spec) useEndpoint(path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var o object
	var ep Endpoint
	if err := yaml.Unmarshal(raw, &o); err != nil {
		return err
	}
	if err := o.Spec.Decode(&ep); err != nil {
		return err
	}
	if o.Kind != "ModelEndpoint" || ep.Provider != "anthropic" || len(ep.Models) == 0 {
		return fmt.Errorf("%s must hold an anthropic ModelEndpoint with a model", path)
	}
	s.Endpoints = map[string]Endpoint{o.Metadata.Name: ep}
	for n, r := range s.Roles {
		r.Model.EndpointRef, r.Model.Name = o.Metadata.Name, ep.Models[0].Name
		s.Roles[n] = r
	}
	return nil
}

func (s *Spec) useEffort(effort string) {
	for n, r := range s.Roles {
		r.Model.Effort = effort
		s.Roles[n] = r
	}
}

// url is the one address that all roles' endpoints use.
func (s *Spec) url() (string, error) {
	url, first := "", true
	for _, r := range s.Roles {
		u := s.Endpoints[r.Model.EndpointRef].URL
		if !first && u != url {
			return "", errors.New("the prototype supports one endpoint address per run")
		}
		url, first = u, false
	}
	return url, nil
}

func put[T any](m map[string]T, name string, o *object) error {
	var v T
	if err := o.Spec.Decode(&v); err != nil {
		return err
	}
	m[name] = v
	return nil
}

func (s *Spec) check() error {
	t, ok := s.Teams[s.Run.TeamRef]
	if !ok {
		return fmt.Errorf("the file needs a TeamRun that names a Team in it (got %q)", s.Run.TeamRef)
	}
	if t.Entrypoint == "" && len(t.Plan) == 0 {
		return errors.New("the team needs an entrypoint or a plan")
	}
	members := map[string]bool{}
	for _, m := range t.Members {
		members[m.Name] = true
		r, ok := s.Roles[m.RoleRef]
		if !ok {
			return fmt.Errorf("member %s: no role %q", m.Name, m.RoleRef)
		}
		if ep, ok := s.Endpoints[r.Model.EndpointRef]; !ok || ep.Provider != "anthropic" {
			return fmt.Errorf("role %s: the prototype needs an anthropic ModelEndpoint", m.RoleRef)
		}
		for _, rs := range r.RuleSets {
			if _, ok := s.Rules[rs]; !ok {
				return fmt.Errorf("role %s: no rule set %q", m.RoleRef, rs)
			}
		}
		for _, tl := range r.Tools {
			sv, ok := s.Servers[tl.ServerRef]
			if !ok || sv.Local == nil {
				return fmt.Errorf("role %s: %q must be a local ToolServer", m.RoleRef, tl.ServerRef)
			}
			if _, ok := s.Profiles[sv.Local.ProfileRef]; !ok {
				return fmt.Errorf("tool server %s: no profile %q", tl.ServerRef, sv.Local.ProfileRef)
			}
		}
		if r.Sandbox != nil {
			return fmt.Errorf("role %s: agent sandboxes are not in the prototype", m.RoleRef)
		}
		if len(r.ToolRules) > 0 {
			s.Notes = append(s.Notes, "toolRules on role "+m.RoleRef+" are not enforced")
		}
	}
	if t.Entrypoint != "" && !members[t.Entrypoint] {
		return fmt.Errorf("no member %q for the entrypoint", t.Entrypoint)
	}
	// Dependencies must name earlier tasks, which also rules out cycles.
	seen := map[string]bool{}
	for _, p := range t.Plan {
		if !members[p.Assignee] {
			return fmt.Errorf("plan task %s: no member %q", p.Name, p.Assignee)
		}
		for _, d := range p.DependsOn {
			if !seen[d] {
				return fmt.Errorf("plan task %s: %q must be an earlier task", p.Name, d)
			}
		}
		if p.Name == "" || p.Name == rootTask || seen[p.Name] {
			return fmt.Errorf("plan task name %q is empty, reserved or repeated", p.Name)
		}
		seen[p.Name] = true
	}
	if len(t.Workspaces) > 1 {
		return errors.New("the prototype supports one workspace per team")
	}
	for _, w := range t.Workspaces {
		if _, ok := s.Workspaces[w.WorkspaceRef]; !ok {
			return fmt.Errorf("no workspace %q", w.WorkspaceRef)
		}
	}
	if t.Communication != nil {
		s.Notes = append(s.Notes, "messages between agents are not available")
	}
	s.Notes = append(s.Notes, "network rules are only checked on addresses in tool arguments")
	return nil
}

var placeholder = regexp.MustCompile(`\{\{\s*([a-zA-Z.]+[a-zA-Z0-9_]*)\s*\}\}`)

// expand fills in {{param.X}} and {{run.input}}. Inserted text is not re-expanded.
func expand(text string, params map[string]string, runInput string) (string, error) {
	var bad error
	out := placeholder.ReplaceAllStringFunc(text, func(m string) string {
		name := placeholder.FindStringSubmatch(m)[1]
		if name == "run.input" && runInput != "" {
			return runInput
		}
		if p, ok := strings.CutPrefix(name, "param."); ok {
			if v, ok := params[p]; ok {
				return v
			}
		}
		bad = fmt.Errorf("nothing to fill in for %s", m)
		return m
	})
	return out, bad
}

// access returns the strongest access any of the members has.
func (t Team) access(members ...string) (a Access) {
	in := map[string]bool{}
	for _, m := range members {
		in[m] = true
		for _, g := range t.Groups {
			for _, gm := range g.Members {
				in[g.Name] = in[g.Name] || gm == m
			}
		}
	}
	rank := map[string]int{"none": 1, "read": 2, "append": 3, "claim": 3, "write": 4, "merge": 5, "publish": 6}
	best := func(old, v string) string {
		if v != "" && (old == "" || rank[v] > rank[old]) {
			return v
		}
		return old
	}
	for _, w := range t.Workspaces {
		for _, e := range w.Access {
			for _, m := range e.Members {
				if in[m] {
					a.Files, a.Collections, a.Artifacts = best(a.Files, e.Files), best(a.Collections, e.Collections), best(a.Artifacts, e.Artifacts)
					a.WorkLog = best(a.WorkLog, e.WorkLog)
					break
				}
			}
		}
	}
	return a
}
