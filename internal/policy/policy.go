// Package policy decides who may message whom. Sending, contacts, the opening
// instructions and can-send all ask it, so they cannot disagree.
package policy

import (
	"fmt"
	"slices"

	"specter.dev/specter/internal/spec"
)

// Decision is an answer, and the rule that gave it.
type Decision struct {
	Allowed bool   `json:"allowed"`
	Rule    string `json:"rule"`
	Rate    string `json:"rate,omitempty"` // how often the rule lets an agent send, such as 30/m
	Index   int    `json:"-"`              // of the allow entry, or -1
}

const NoRule = "no rule allows it"

// Message decides whether an agent of one member may message an agent of another.
func Message(t *spec.Team, from, to, kind, typ string) Decision {
	names := func(list []string, member string) bool {
		return slices.ContainsFunc(list, func(n string) bool { return slices.Contains(t.Expand(n), member) })
	}
	for i, r := range t.Communication.Deny { // an omitted field matches everything
		if (r.From == nil || names(r.From, from)) && (r.To == nil || names(r.To, to)) &&
			(r.Kinds == nil || slices.Contains(r.Kinds, kind)) && (r.Types == nil || slices.Contains(r.Types, typ)) {
			return Decision{Rule: fmt.Sprintf("communication.deny[%d]", i), Index: -1}
		}
	}
	for i, r := range t.Communication.Allow {
		if names(r.From, from) && names(r.To, to) && slices.Contains(r.Kinds, kind) && slices.Contains(r.Types, typ) {
			return Decision{true, fmt.Sprintf("communication.allow[%d]", i), r.Rate, i}
		}
	}
	return Decision{Rule: NoRule, Index: -1}
}

// All decides about several members at once: each must be permitted.
func All(t *spec.Team, from string, to []string, kind, typ string) Decision {
	first := Decision{Rule: NoRule, Index: -1}
	for i, m := range to {
		d := Message(t, from, m, kind, typ)
		if !d.Allowed {
			return d
		}
		if i == 0 {
			first = d
		}
	}
	return first
}

// Allowed is a kind of message and the types it may have.
type Allowed struct {
	Kind  string   `json:"kind"`
	Types []string `json:"types"`
}

// Permitted lists what a member's agents may send to all of the members in to.
func Permitted(t *spec.Team, from string, to []string) []Allowed {
	types := []string{spec.TextType}
	for _, m := range t.MessageTypes {
		types = append(types, m.Name)
	}
	slices.Sort(types)
	var all []Allowed
	for _, kind := range spec.MessageKinds {
		a := Allowed{Kind: kind}
		for _, typ := range types {
			if All(t, from, to, kind, typ).Allowed {
				a.Types = append(a.Types, typ)
			}
		}
		if a.Types != nil {
			all = append(all, a)
		}
	}
	return all
}
