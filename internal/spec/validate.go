package spec

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"specter/internal/model"
)

// Resolver finds an object that is already stored.
type Resolver func(Key) (*Object, bool)

var validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

var validParameter = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]{0,62}$`)

// ValidName reports whether s may name an object, project or member.
func ValidName(s string) bool { return validName.MatchString(s) }

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

type validator struct {
	o        *Object
	find     Resolver
	problems []Problem
}

func (v *validator) add(field, code, format string, args ...any) {
	v.problems = append(v.problems, Problem{Object: v.o.Key(), Field: field, Code: code,
		Message: fmt.Sprintf(format, args...), Pos: position(v.o.file, v.o.lines, field)})
}

// Duplicates finds objects with the same kind and name.
func Duplicates(objs []*Object) []Problem {
	first := map[Key]*Object{}
	v := &validator{}
	for _, o := range objs {
		v.o = o
		f, dup := first[o.Key()]
		switch {
		case !dup:
			first[o.Key()] = o
		case o.Pos == "":
			v.add("metadata.name", "DuplicateObject", "%s is defined twice", o.Key())
		default:
			v.add("metadata.name", "DuplicateObject", "%s is defined twice: at %s and %s", o.Key(), f.Pos, o.Pos)
		}
	}
	return v.problems
}

// Validate checks objects against each other and against those stored.
func Validate(objs []*Object, stored Resolver) []Problem {
	batch := map[Key]*Object{}
	v := &validator{problems: Duplicates(objs)}
	for _, o := range objs {
		if _, dup := batch[o.Key()]; !dup {
			batch[o.Key()] = o
		}
	}
	v.find = func(k Key) (*Object, bool) {
		if o, ok := batch[k]; ok {
			return o, true
		}
		return stored(k)
	}
	for _, o := range objs {
		v.o = o
		v.object()
	}
	return v.problems
}

func (v *validator) object() {
	if !ValidName(v.o.Metadata.Name) {
		v.add("metadata.name", "InvalidName", "use lowercase letters, digits and hyphens, 63 characters at most")
	}
	if !ValidName(v.o.Metadata.Project) {
		v.add("metadata.project", "InvalidName", "use lowercase letters, digits and hyphens, 63 characters at most")
	}
	if v.o.Metadata.Project == "cluster" {
		v.add("metadata.project", "ReservedName", "cluster is reserved")
	}
	switch s := v.o.Spec.(type) {
	case *Role:
		v.role(s)
	case *RuleSet:
		v.required("spec.text", s.Text)
	case *ModelEndpoint:
		v.endpoint(s)
	case *Team:
		v.team(s)
	case *TeamRun:
		v.run(s)
	case *Workspace:
		v.workspace(s)
	case *Secret:
		v.secret(s)
	case *SandboxProfile:
		v.profile(s)
	case *ToolServer:
		v.toolServer(s)
	}
}

func (v *validator) required(field, value string) bool {
	if strings.TrimSpace(value) == "" {
		v.add(field, "Required", "must be set")
		return false
	}
	return true
}

// ref checks a reference within the project and returns its spec. It returns
// nil if the target is missing, or had problems of its own.
func (v *validator) ref(field, kind, name string) any {
	if !v.required(field, name) {
		return nil
	}
	o, ok := v.find(Key{Project: v.o.Metadata.Project, Kind: kind, Name: name})
	if !ok {
		v.add(field, "NotFound", "there is no %s named %s in project %s", kind, name, v.o.Metadata.Project)
		return nil
	}
	return o.Spec
}

func (v *validator) role(r *Role) {
	v.required("spec.description", r.Description)
	v.required("spec.prompt.text", r.Prompt.Text)
	if v.required("spec.model.name", r.Model.Name) {
		if e, _ := v.ref("spec.model.endpointRef", "ModelEndpoint", r.Model.EndpointRef).(*ModelEndpoint); e != nil {
			if !slices.ContainsFunc(e.Models, func(m EndpointModel) bool { return m.Name == r.Model.Name }) {
				v.add("spec.model.name", "NotFound", "ModelEndpoint %s does not list model %s", r.Model.EndpointRef, r.Model.Name)
			}
			if k, ok := model.Lookup(e.Provider, r.Model.Name); ok && r.Model.Effort != "" && !slices.Contains(k.Efforts, r.Model.Effort) {
				v.add("spec.model.effort", "InvalidValue", "%s accepts %s", r.Model.Name, strings.Join(k.Efforts, ", "))
			}
			if err := model.CheckParameters(e.Provider, r.Model.Parameters); err != nil {
				v.add("spec.model.parameters", "InvalidValue", "%v", err)
			}
		}
	}
	for i, name := range r.RuleSets {
		v.ref(fmt.Sprintf("spec.ruleSets[%d]", i), "RuleSet", name)
	}
	v.useTools(r.Tools)
	v.toolRules(r)
	if r.MaxConcurrentTasks < 1 {
		v.add("spec.maxConcurrentTasks", "InvalidValue", "must be at least 1")
	}
	if at := r.Context.CompactAt; !(at >= 0.2 && at <= 0.9) {
		v.add("spec.context.compactAt", "InvalidValue", "must be from 0.2 to 0.9")
	}
	if r.Restart.MaxRestarts < 0 {
		v.add("spec.restart.maxRestarts", "InvalidValue", "must not be negative")
	}
	if r.Runtime != "builtin" {
		v.add("spec.runtime", "NotYetSupported", "only builtin is supported")
	}
}

func (v *validator) endpoint(e *ModelEndpoint) {
	if e.Provider != "anthropic" && e.Provider != "openai-compatible" {
		v.add("spec.provider", "InvalidValue", "must be anthropic or openai-compatible")
	}
	if len(e.Models) == 0 {
		v.add("spec.models", "Required", "list at least one model")
	}
	for i, m := range e.Models {
		field := fmt.Sprintf("spec.models[%d]", i)
		if m.ContextWindow < 0 {
			v.add(field+".contextWindow", "InvalidValue", "must be at least 1")
		} else if v.required(field+".name", m.Name) && e.Window(m.Name) == 0 {
			v.add(field+".contextWindow", "Required", "must be set, because %s is not a model that Specter knows", m.Name)
		}
	}
	if e.URL != "" {
		v.address("spec.url", e.URL, e.Auth != nil)
	} else if e.Provider == "openai-compatible" {
		v.add("spec.url", "Required", "must be set for this provider")
	}
	if e.Auth != nil {
		v.auth("spec.auth", e.Auth)
	}
}

func (v *validator) run(r *TeamRun) {
	var team *Team
	if strings.Contains(r.TeamRef, "@") {
		v.add("spec.teamRef", "NotYetSupported", "choosing a revision is not supported in this version")
	} else {
		team, _ = v.ref("spec.teamRef", "Team", r.TeamRef).(*Team)
	}
	if r.Mode != "task" {
		v.add("spec.mode", "NotYetSupported", "only task is supported")
	}
	if r.OnSuccess != "keep" {
		v.add("spec.onSuccess", "NotYetSupported", "only keep is supported")
	}
	if r.Task == nil {
		v.add("spec.task", "Required", "a run in task mode needs a task")
		return
	}
	if r.Task.Input == nil || r.Task.Input.Text == "" && r.Task.Input.Data == nil {
		v.add("spec.task.input", "Required", "must have text or data")
	}
	if s := r.Task.ResultSchema; s != nil {
		if _, err := ResolveSchema(s); err != nil {
			v.add("spec.task.resultSchema", "InvalidValue", "%v", err)
		}
	}
	if team != nil {
		v.runOfTeam(r, team)
	}
}

// ResolveSchema prepares a JSON Schema for checking values.
func ResolveSchema(b json.RawMessage) (*jsonschema.Resolved, error) {
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, err
	}
	return s.Resolve(nil)
}

// Refs lists the objects this one names.
func (o *Object) Refs() []Key {
	var refs []Key
	add := func(kind, name string) { refs = append(refs, Key{Project: o.Metadata.Project, Kind: kind, Name: name}) }
	switch s := o.Spec.(type) {
	case *Role:
		add("ModelEndpoint", s.Model.EndpointRef)
		for _, r := range s.RuleSets {
			add("RuleSet", r)
		}
		for _, u := range s.Tools {
			add("ToolServer", u.ServerRef)
		}
	case *Team:
		for _, m := range s.Members {
			add("Role", m.RoleRef)
		}
		for _, u := range s.Workspaces {
			add("Workspace", u.WorkspaceRef)
		}
	case *TeamRun:
		add("Team", s.TeamRef)
	case *ToolServer:
		if s.Local != nil {
			add("SandboxProfile", s.Local.ProfileRef)
		}
	}
	for _, u := range o.SecretUses() {
		add("Secret", u.Ref.Name)
	}
	return refs
}
