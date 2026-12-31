package spec

import (
	"fmt"
	"slices"
	"strings"
)

// maxAgents is the default capacity of a host.
const maxAgents = 500

// name checks one entry of a namespace, and adds it.
func (v *validator) name(field, name string, taken map[string]bool, reserved ...string) {
	switch {
	case slices.Contains(reserved, name):
		v.add(field, "ReservedName", "%s is reserved", name)
	case !ValidName(name):
		v.add(field, "InvalidName", "use lowercase letters, digits and hyphens, 63 characters at most")
	case taken[name]:
		v.add(field, "DuplicateName", "the name %s is used twice", name)
	}
	taken[name] = true
}

// known checks a list of names against those that exist.
func (v *validator) known(field, what string, names []string, exists map[string]bool) {
	for i, n := range names {
		if !exists[n] {
			v.add(fmt.Sprintf("%s[%d]", field, i), "NotFound", "there is no %s named %s", what, n)
		}
	}
}

func (v *validator) nonEmpty(field string, list []string) {
	if len(list) == 0 {
		v.add(field, "Required", "list at least one")
	}
}

func (v *validator) team(t *Team) {
	if len(t.Members) == 0 {
		v.add("spec.members", "Required", "list at least one member")
	}
	members, names, agents := map[string]bool{}, map[string]bool{}, 0
	for i, m := range t.Members {
		at := fmt.Sprintf("spec.members[%d].", i)
		v.name(at+"name", m.Name, names, "operator")
		members[m.Name] = true
		v.ref(at+"roleRef", "Role", m.RoleRef)
		switch {
		case m.Name == t.Entrypoint && m.Count.Max > 1:
			v.add(at+"count", "InvalidValue", "the entrypoint must have a count of 1")
		case m.Count.Initial != m.Count.Max:
			v.add(at+"count", "NotYetSupported", "agents cannot be spawned in this version; use a number")
		}
		agents += min(m.Count.Max, maxAgents+1)
	}
	if agents > maxAgents {
		v.add("spec.members", "InvalidValue", "a team may have %d agents at most", maxAgents)
	}
	for i, g := range t.Groups {
		at := fmt.Sprintf("spec.groups[%d].", i)
		v.name(at+"name", g.Name, names, "operator")
		v.nonEmpty(at+"members", g.Members)
		v.known(at+"members", "member", g.Members, members)
	}
	switch {
	case t.Entrypoint == "" && len(t.Plan) == 0:
		v.add("spec", "MissingEntrypoint", "a team needs an entrypoint, a plan, or both")
	case t.Entrypoint != "" && !members[t.Entrypoint]:
		v.add("spec.entrypoint", "NotFound", "there is no member named %s", t.Entrypoint)
	}
	v.hierarchy(t, members, names)
	v.communication(t, names)
	v.workspaces(t, names)
	v.artifactAccess(t)
	params := map[string]bool{}
	for i, p := range t.Parameters {
		if at := fmt.Sprintf("spec.parameters[%d].name", i); !validParameter.MatchString(p.Name) {
			v.add(at, "InvalidName", "use letters, digits, hyphens and underscores, starting with a letter")
		} else if params[p.Name] {
			v.add(at, "DuplicateName", "the name %s is used twice", p.Name)
		}
		params[p.Name] = true
	}
	v.plan(t, members, params)
}

func (v *validator) hierarchy(t *Team, members, names map[string]bool) {
	over := map[string][]string{}
	var reaches func(from, to string, seen map[string]bool) bool
	reaches = func(from, to string, seen map[string]bool) bool {
		if from == to {
			return true
		}
		if seen[from] {
			return false
		}
		seen[from] = true
		return slices.ContainsFunc(over[from], func(next string) bool { return reaches(next, to, seen) })
	}
	for i, h := range t.Hierarchy {
		at := fmt.Sprintf("spec.hierarchy[%d]", i)
		if !members[h.Supervisor] {
			v.add(at+".supervisor", "NotFound", "there is no member named %s", h.Supervisor)
		}
		v.nonEmpty(at+".over", h.Over)
		v.known(at+".over", "member or group", h.Over, names)
		v.nonEmpty(at+".powers", h.Powers)
		for j, p := range h.Powers {
			switch p {
			case "assign", "review", "cancel", "resume":
			case "pause", "spawn", "stop":
				v.add(fmt.Sprintf("%s.powers[%d]", at, j), "NotYetSupported", "agents cannot %s others in this version", p)
			default:
				v.add(fmt.Sprintf("%s.powers[%d]", at, j), "InvalidValue", "%q is not a power", p)
			}
		}
		cycle := false
		for _, o := range h.Over {
			for _, m := range t.Expand(o) {
				cycle = cycle || reaches(m, h.Supervisor, map[string]bool{})
				over[h.Supervisor] = append(over[h.Supervisor], m)
			}
		}
		if cycle {
			v.add(at, "HierarchyCycle", "%s would supervise itself, directly or through others", h.Supervisor)
		}
	}
}

func (v *validator) communication(t *Team, names map[string]bool) {
	types := map[string]bool{}
	for i, m := range t.MessageTypes {
		at := fmt.Sprintf("spec.messageTypes[%d].", i)
		v.name(at+"name", m.Name, types, TextType)
		if m.Schema == nil {
			v.add(at+"schema", "Required", "must be set")
		} else if _, err := ResolveSchema(m.Schema); err != nil {
			v.add(at+"schema", "InvalidValue", "%v", err)
		}
	}
	types[TextType] = true
	rules := func(list string, rules []Rule, all bool) {
		for i, r := range rules {
			at := fmt.Sprintf("spec.communication.%s[%d].", list, i)
			if all {
				v.nonEmpty(at+"from", r.From)
				v.nonEmpty(at+"to", r.To)
				v.nonEmpty(at+"kinds", r.Kinds)
				v.nonEmpty(at+"types", r.Types)
			}
			v.known(at+"from", "member or group", r.From, names)
			v.known(at+"to", "member or group", r.To, names)
			v.known(at+"types", "message type", r.Types, types)
			for j, k := range r.Kinds {
				switch k {
				case "tell", "ask":
				case "multicast", "gather", "publish", "subscribe":
					v.add(fmt.Sprintf("%skinds[%d]", at, j), "NotYetSupported", "%s is not supported in this version", k)
				default:
					v.add(fmt.Sprintf("%skinds[%d]", at, j), "InvalidValue", "%q is not a kind of message", k)
				}
			}
			if r.Rate != "" {
				if _, _, err := ParseRate(r.Rate); err != nil {
					v.add(at+"rate", "InvalidValue", "%v", err)
				} else if !all {
					v.add(at+"rate", "InvalidValue", "what is denied has no rate; set it in an allow entry")
				}
			}
			switch r.Durability {
			case "", "durable":
			case "ephemeral":
				v.add(at+"durability", "NotYetSupported", "only durable messages are supported in this version")
			default:
				v.add(at+"durability", "InvalidValue", "must be durable or ephemeral")
			}
		}
	}
	rules("allow", t.Communication.Allow, true)
	rules("deny", t.Communication.Deny, false)
	policies := t.Communication.OnFailure.ByClass()
	for _, class := range sortedKeys(policies) {
		at, p := "spec.communication.onFailure."+class+".", policies[class]
		if v.required(at+"action", p.Action) && !slices.Contains([]string{"return", "escalate", "pause"}, p.Action) {
			v.add(at+"action", "InvalidValue", "must be return, escalate or pause")
		}
		if p.EscalateAfter < 0 {
			v.add(at+"escalateAfter", "InvalidValue", "must be at least 1; leave it out for the default")
		}
	}
}

func (v *validator) plan(t *Team, members, params map[string]bool) {
	names, blank := map[string]bool{}, map[string]string{}
	for p := range params {
		blank[p] = ""
	}
	depends := map[string][]string{}
	for i, p := range t.Plan {
		v.name(fmt.Sprintf("spec.plan[%d].name", i), p.Name, names, RootTask)
		depends[p.Name] = p.DependsOn
	}
	for i, p := range t.Plan {
		at := fmt.Sprintf("spec.plan[%d].", i)
		if !members[p.Assignee] {
			v.add(at+"assignee", "NotFound", "there is no member named %s", p.Assignee)
		}
		if v.required(at+"input", p.Input) {
			if _, err := Fill(p.Input, blank, new(string)); err != nil {
				v.add(at+"input", "InvalidTemplate", "%v", err)
			}
		}
		v.known(at+"dependsOn", "planned task", p.DependsOn, names)
		if p.OnDependencyFailure != "fail" && p.OnDependencyFailure != "run" {
			v.add(at+"onDependencyFailure", "InvalidValue", "must be fail or run")
		}
		if r := p.Review; r != nil && !t.HasPower(r.By, p.Assignee, "review") {
			v.add(at+"review.by", "MissingPower", "%q does not hold review over %s in spec.hierarchy", r.By, p.Assignee)
		}
		if p.ResultSchema != nil {
			if _, err := ResolveSchema(p.ResultSchema); err != nil {
				v.add(at+"resultSchema", "InvalidValue", "%v", err)
			}
		}
	}
	for i, p := range t.Plan {
		seen := map[string]bool{}
		for queue := slices.Clone(p.DependsOn); len(queue) > 0; queue = queue[1:] {
			if n := queue[0]; !seen[n] {
				seen[n] = true
				queue = append(queue, depends[n]...)
			}
		}
		if seen[p.Name] {
			v.add(fmt.Sprintf("spec.plan[%d].dependsOn", i), "DependencyCycle", "%s would wait for itself", p.Name)
			return
		}
	}
}

// runOfTeam checks what a run gives its team.
func (v *validator) runOfTeam(r *TeamRun, t *Team) {
	declared := map[string]bool{}
	for _, p := range t.Parameters {
		declared[p.Name] = true
		if _, given := r.Parameters[p.Name]; !given && p.Default == nil {
			v.add("spec.parameters."+p.Name, "Required", "team %s needs the parameter %s", r.TeamRef, p.Name)
		}
	}
	for _, name := range sortedKeys(r.Parameters) {
		if !declared[name] {
			v.add("spec.parameters."+name, "NotFound", "team %s has no parameter named %s", r.TeamRef, name)
		}
	}
	if r.Task.Input != nil {
		values := map[string]string{}
		for name := range declared {
			values[name] = ""
		}
		if _, err := Fill(r.Task.Input.Text, values, nil); err != nil {
			v.add("spec.task.input.text", "InvalidTemplate", "%s", strings.TrimSpace(err.Error()))
		}
	}
	if t.Entrypoint == "" && r.Task.ResultSchema != nil {
		v.add("spec.task.resultSchema", "InvalidValue", "team %s has no entrypoint, so the run has no task of its own. Set resultSchema on planned tasks", r.TeamRef)
	}
}

// unsupervised warns about members whose failures nobody in the team would hear
// of. For the entrypoint that is normal.
func (v *validator) unsupervised(t *Team) {
	acts, pauses := false, false
	for _, p := range t.Communication.OnFailure.ByClass() {
		acts = acts || p.After() > 0
		pauses = pauses || p.Action == "pause"
	}
	if !acts {
		return
	}
	for _, m := range t.Members {
		sends := slices.ContainsFunc(t.Communication.Allow, func(r Rule) bool {
			return slices.ContainsFunc(r.From, func(n string) bool { return slices.Contains(t.Expand(n), m.Name) })
		})
		if sends && m.Name != t.Entrypoint && len(t.Supervisors(m.Name, "")) == 0 {
			v.add("spec.communication.onFailure", "NoSupervisor", "nobody in spec.hierarchy supervises %s, so its failures are only shown in the run's status and the audit log", m.Name)
		}
		if sends && pauses && !t.Interactive && len(t.Supervisors(m.Name, "resume")) == 0 {
			v.add("spec.communication.onFailure", "NobodyResumes", "nobody in spec.hierarchy holds resume over %s, so it fails instead of being paused", m.Name)
		}
	}
}
