package policy

import (
	"slices"
	"strings"

	"specter.dev/specter/internal/spec"
)

// Part is one of the things a workspace holds.
type Part string

const (
	Files       Part = "files"
	Collections Part = "collections"
	Artifacts   Part = "artifacts"
	WorkLog     Part = "workLog"
)

var Parts = []Part{Files, Collections, Artifacts, WorkLog}

// Levels lists the levels of a part. Each includes those before it.
func Levels(part Part) []string {
	switch part {
	case Files:
		return spec.FileLevels
	case Collections:
		return spec.CollectionLevels
	case Artifacts:
		return spec.ArtifactLevels
	}
	return spec.WorkLogLevels
}

func granted(a spec.Access, part Part) string {
	switch part {
	case Files:
		return a.Files
	case Collections:
		return a.Collections
	case Artifacts:
		return a.Artifacts
	}
	return a.WorkLog
}

// entries lists the access entries that give a member a level of a part.
func entries(t *spec.Team, member, workspace string, part Part, level string) (matching []spec.Access) {
	levels := Levels(part)
	need := slices.Index(levels, level)
	if need < 1 {
		return nil
	}
	for _, u := range t.Workspaces {
		if u.WorkspaceRef != workspace {
			continue
		}
		for _, a := range u.Access {
			if slices.Index(levels, granted(a, part)) >= need &&
				slices.ContainsFunc(a.Members, func(n string) bool { return slices.Contains(t.Expand(n), member) }) {
				matching = append(matching, a)
			}
		}
	}
	return matching
}

// Workspace decides whether a member has a level of a part. For files, that
// may be under some paths only.
func Workspace(t *spec.Team, member, workspace string, part Part, level string) bool {
	return len(entries(t, member, workspace, part, level)) != 0
}

// Prefixes lists the paths under which a member has a level of access to
// files, unless it has it everywhere.
func Prefixes(t *spec.Team, member, workspace, level string) (all bool, prefixes []string) {
	for _, a := range entries(t, member, workspace, Files, level) {
		if len(a.Paths) == 0 {
			return true, nil
		}
		for _, p := range a.Paths {
			if p, err := spec.CleanPath(p); err == nil && !slices.Contains(prefixes, p) {
				prefixes = append(prefixes, p)
			}
		}
	}
	return false, prefixes
}

// Path decides about one file, whose path is clean.
func Path(t *spec.Team, member, workspace, level, path string) bool {
	all, prefixes := Prefixes(t, member, workspace, level)
	return all || slices.ContainsFunc(prefixes, func(p string) bool { return Under(path, p) })
}

// Under reports whether a path is a folder, or something in it.
func Under(path, folder string) bool {
	return path == folder || strings.HasPrefix(path, folder+"/")
}
