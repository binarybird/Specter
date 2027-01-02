package ui

import (
	"strings"
	"testing"

	"specter/api"
)

func runEvent(typ, uid, name string) api.Event {
	e := api.Event{Type: typ, Object: &api.ObjectRef{UID: uid, Project: "default", Kind: "TeamRun", Name: name}}
	if typ == api.EventChanged {
		e.Run = &api.RunSummary{UID: uid, Project: "default", Name: name, Phase: "Running"}
	}
	return e
}

func TestState(t *testing.T) {
	s := newState()
	names := func() string {
		var all []string
		for _, r := range s.list("") {
			all = append(all, r.Name)
		}
		return strings.Join(all, " ")
	}
	mark := api.Event{Type: api.EventBookmark, Position: "p"}
	for _, step := range []struct {
		event api.Event
		want  string
		ready bool
	}{
		{api.Event{Type: api.EventReset}, "", false},
		{runEvent(api.EventChanged, "1", "a"), "", false},
		{runEvent(api.EventChanged, "2", "b"), "", false},
		{mark, "a b", true},
		{runEvent(api.EventDeleted, "1", "a"), "b", true},
		{runEvent(api.EventChanged, "3", "a"), "a b", true},
		{api.Event{Type: "news", Run: nil}, "a b", true}, // of a later version
		{api.Event{Type: api.EventReset}, "a b", true},   // the old stays until all is told
		{runEvent(api.EventChanged, "2", "b"), "a b", true},
		{mark, "b", true},
	} {
		s.apply(step.event)
		if got := names(); got != step.want || s.ready != step.ready {
			t.Fatalf("after %+v: %q, %v", step.event, got, s.ready)
		}
	}
	if len(s.list("other")) != 0 || len(s.named("", "b")) != 1 || len(s.named("other", "b")) != 0 {
		t.Error("the project makes no difference")
	}
}
