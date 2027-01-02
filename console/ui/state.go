package ui

import (
	"cmp"
	"slices"

	"specter/api"
)

// state is what the watch of everything has told.
type state struct {
	runs    map[string]api.RunSummary // by UID, like the objects
	objects map[string]api.ObjectRef
	ready   bool // all there is was told once
	version int  // grows with each change

	fresh *state // takes what is told after a reset, until all of it is
}

func newState() *state {
	return &state{runs: map[string]api.RunSummary{}, objects: map[string]api.ObjectRef{}}
}

func (s *state) apply(e api.Event) {
	at := s
	if s.fresh != nil {
		at = s.fresh
	}
	switch e.Type {
	case api.EventReset:
		s.fresh = newState()
	case api.EventBookmark:
		if s.fresh != nil {
			s.runs, s.objects, s.fresh = s.fresh.runs, s.fresh.objects, nil
			s.version++
		}
		s.ready = true
	case api.EventDeleted:
		if e.Object != nil {
			delete(at.runs, e.Object.UID)
			delete(at.objects, e.Object.UID)
			s.version++
		}
	case api.EventChanged:
		if e.Run != nil {
			at.runs[e.Run.UID] = *e.Run
		}
		if e.Object != nil {
			at.objects[e.Object.UID] = *e.Object
		}
		s.version++
	}
}

// list gives the runs of a project, or of all, newest first.
func (s *state) list(project string) (all []api.RunSummary) {
	for _, r := range s.runs {
		if project == "" || r.Project == project {
			all = append(all, r)
		}
	}
	slices.SortFunc(all, func(a, b api.RunSummary) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(a.Project, b.Project), cmp.Compare(a.Name, b.Name))
	})
	return all
}

func (s *state) named(project, name string) (all []api.RunSummary) {
	for _, r := range s.list(project) {
		if r.Name == name {
			all = append(all, r)
		}
	}
	return all
}

func (s *state) ofKind(project, kind string) (all []api.ObjectRef) {
	for _, o := range s.objects {
		if o.Kind == kind && (project == "" || o.Project == project) {
			all = append(all, o)
		}
	}
	slices.SortFunc(all, func(a, b api.ObjectRef) int {
		return cmp.Or(cmp.Compare(a.Project, b.Project), cmp.Compare(a.Name, b.Name))
	})
	return all
}
