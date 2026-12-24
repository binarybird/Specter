package spec

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
)

// Resolver finds an object that is already stored.
type Resolver func(Key) (*Object, bool)

var validName = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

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
	o, ok := v.find(Key{v.o.Metadata.Project, kind, name})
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
		if e, _ := v.ref("spec.model.endpointRef", "ModelEndpoint", r.Model.EndpointRef).(*ModelEndpoint); e != nil &&
			!slices.ContainsFunc(e.Models, func(m EndpointModel) bool { return m.Name == r.Model.Name }) {
			v.add("spec.model.name", "NotFound", "ModelEndpoint %s does not list model %s", r.Model.EndpointRef, r.Model.Name)
		}
	}
	for i, name := range r.RuleSets {
		v.ref(fmt.Sprintf("spec.ruleSets[%d]", i), "RuleSet", name)
	}
	if r.MaxConcurrentTasks < 1 {
		v.add("spec.maxConcurrentTasks", "InvalidValue", "must be at least 1")
	}
	if r.Context.CompactAt != 0.8 {
		v.add("spec.context.compactAt", "NotYetSupported", "conversations are not summarized in this version")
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
		v.required(fmt.Sprintf("spec.models[%d].name", i), m.Name)
	}
}

func (v *validator) team(t *Team) {
	if len(t.Members) == 0 {
		v.add("spec.members", "Required", "list at least one member")
	}
	if len(t.Members) > 1 {
		v.add("spec.members", "NotYetSupported", "this version runs teams of one member")
	}
	names := map[string]bool{}
	for i, m := range t.Members {
		at := fmt.Sprintf("spec.members[%d].", i)
		switch {
		case m.Name == "operator":
			v.add(at+"name", "ReservedName", "operator is reserved")
		case !ValidName(m.Name):
			v.add(at+"name", "InvalidName", "use lowercase letters, digits and hyphens, 63 characters at most")
		case names[m.Name]:
			v.add(at+"name", "DuplicateName", "another member is named %s", m.Name)
		}
		names[m.Name] = true
		v.ref(at+"roleRef", "Role", m.RoleRef)
		if m.Count != (Count{1, 1}) {
			v.add(at+"count", "NotYetSupported", "this version runs one agent for each member")
		}
	}
	if t.Entrypoint == "" {
		v.add("spec", "MissingEntrypoint", "a team needs an entrypoint, a plan, or both")
	} else if !names[t.Entrypoint] {
		v.add("spec.entrypoint", "NotFound", "there is no member named %s", t.Entrypoint)
	}
}

func (v *validator) run(r *TeamRun) {
	if strings.Contains(r.TeamRef, "@") {
		v.add("spec.teamRef", "NotYetSupported", "choosing a revision is not supported in this version")
	} else {
		v.ref("spec.teamRef", "Team", r.TeamRef)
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
	add := func(kind, name string) { refs = append(refs, Key{o.Metadata.Project, kind, name}) }
	switch s := o.Spec.(type) {
	case *Role:
		add("ModelEndpoint", s.Model.EndpointRef)
		for _, r := range s.RuleSets {
			add("RuleSet", r)
		}
	case *Team:
		for _, m := range s.Members {
			add("Role", m.RoleRef)
		}
	case *TeamRun:
		add("Team", s.TeamRef)
	}
	return refs
}
