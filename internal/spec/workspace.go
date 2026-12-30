package spec

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
)

// Workspace is storage that a team's agents share.
type Workspace struct {
	Files       Files        `json:"files"`
	Collections []Collection `json:"collections,omitempty"`
	Retention   Retention    `json:"retention"`
}

type Files struct {
	MaxSize     Size   `json:"maxSize"`
	MaxFileSize Size   `json:"maxFileSize"`
	MergeOn     string `json:"mergeOn"`
	Import      Later  `json:"import,omitempty"`
	Checks      Later  `json:"checks,omitempty"`
}

type Collection struct {
	Name    string          `json:"name"`
	Schema  json.RawMessage `json:"schema"`
	Guarded []string        `json:"guarded,omitempty"` // fields that need write access
}

type Retention struct {
	Runs      Duration `json:"runs"`
	Artifacts Duration `json:"artifacts"`
}

// Collection finds a collection by name.
func (w *Workspace) Collection(name string) (Collection, bool) {
	for _, c := range w.Collections {
		if c.Name == name {
			return c, true
		}
	}
	return Collection{}, false
}

// WorkspaceUse is how a team uses a workspace.
type WorkspaceUse struct {
	WorkspaceRef string   `json:"workspaceRef"`
	Isolation    string   `json:"isolation"` // run or none
	Access       []Access `json:"access,omitempty"`
}

type Access struct {
	Members     []string `json:"members"`
	Files       string   `json:"files,omitempty"`
	Collections string   `json:"collections,omitempty"`
	Artifacts   string   `json:"artifacts,omitempty"`
	WorkLog     string   `json:"workLog,omitempty"`
	Paths       []string `json:"paths,omitempty"` // prefixes that limit Files
	Mount       Later    `json:"mount,omitempty"`
}

// The levels of access to each part. Each level includes those before it.
var (
	FileLevels       = []string{"none", "read", "write", "merge", "publish"}
	CollectionLevels = []string{"none", "read", "append", "write"}
	ArtifactLevels   = []string{"none", "read", "write"}
	WorkLogLevels    = []string{"none", "read", "claim"}
)

const maxPath = 1024

// CleanPath checks a file's path, and returns it without a leading "/".
func CleanPath(p string) (string, error) {
	switch {
	case !utf8.ValidString(p):
		return "", errors.New("a path must be valid UTF-8")
	case len(p) > maxPath+1:
		return "", fmt.Errorf("a path may have %d bytes at most", maxPath)
	}
	clean := strings.TrimPrefix(p, "/")
	if len(clean) > maxPath {
		return "", fmt.Errorf("a path may have %d bytes at most", maxPath)
	}
	if strings.Contains(clean, `\`) || strings.ContainsFunc(clean, unicode.IsControl) {
		return "", fmt.Errorf("the path %q has a character that is not allowed. Use / between folders", p)
	}
	for part := range strings.SplitSeq(clean, "/") {
		switch {
		case part == "":
			return "", fmt.Errorf("the path %q has an empty part", p)
		case part == "." || part == "..":
			return "", fmt.Errorf("the path %q must not contain . or ..", p)
		case isGit(part):
			return "", fmt.Errorf("the path %q uses a name that Git keeps for itself", p)
		}
	}
	return clean, nil
}

// isGit reports whether some system would take a name for ".git": they ignore
// case, invisible characters, dots and spaces at the end, or what follows a colon.
func isGit(name string) bool {
	name = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, name)
	name, _, _ = strings.Cut(name, ":")
	name = strings.TrimRight(name, ". ")
	return name == ".git" || name == "git~1"
}

const artifactFormat = "specter-artifact"

// ArtifactRef is a field of a record that refers to an artifact.
type ArtifactRef struct{ Field, ID string }

// ArtifactRefs lists the fields of a record that refer to artifacts.
func ArtifactRefs(schema json.RawMessage, record map[string]any) []ArtifactRef {
	var s any
	if json.Unmarshal(schema, &s) != nil {
		return nil
	}
	return artifactRefs(s, record, "")
}

func artifactRefs(schema, value any, at string) (refs []ArtifactRef) {
	s, _ := schema.(map[string]any)
	switch v := value.(type) {
	case string:
		if s["format"] == artifactFormat {
			refs = append(refs, ArtifactRef{at, v})
		}
	case []any:
		if items, ok := s["items"]; ok {
			for i, item := range v {
				refs = append(refs, artifactRefs(items, item, fmt.Sprintf("%s[%d]", at, i))...)
			}
		}
	case map[string]any:
		properties, _ := s["properties"].(map[string]any)
		for _, name := range sortedKeys(properties) {
			if field, ok := v[name]; ok {
				refs = append(refs, artifactRefs(properties[name], field, join(at, name))...)
			}
		}
	}
	return refs
}

// artifactsFindable reports whether artifactRefs sees every place where a
// schema uses the artifact format.
func artifactsFindable(schema any) bool {
	uses, refs := 0, false
	var count func(v any)
	count = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, item := range v {
				count(item)
			}
		case map[string]any:
			if v["format"] == artifactFormat {
				uses++
			}
			for name, item := range v {
				refs = refs || name == "$ref" || name == "$dynamicRef"
				count(item)
			}
		}
	}
	count(schema)
	var found func(v any) int
	found = func(v any) int {
		s, _ := v.(map[string]any)
		n := 0
		if s["format"] == artifactFormat {
			n++
		}
		if items, ok := s["items"].(map[string]any); ok {
			n += found(items)
		}
		properties, _ := s["properties"].(map[string]any)
		for _, p := range properties {
			n += found(p)
		}
		return n
	}
	return uses == 0 || !refs && found(schema) == uses
}

func (v *validator) workspace(w *Workspace) {
	if w.Files.MaxFileSize > w.Files.MaxSize {
		v.add("spec.files.maxFileSize", "InvalidValue", "must not be larger than maxSize")
	}
	switch w.Files.MergeOn {
	case "commit":
	case "taskSuccess", "explicit":
		v.add("spec.files.mergeOn", "NotYetSupported", "only commit is supported in this version")
	default:
		v.add("spec.files.mergeOn", "InvalidValue", "must be commit, taskSuccess or explicit")
	}
	names := map[string]bool{}
	for i, c := range w.Collections {
		at := fmt.Sprintf("spec.collections[%d].", i)
		v.name(at+"name", c.Name, names)
		v.collectionSchema(at, c)
	}
}

func (v *validator) collectionSchema(at string, c Collection) {
	var s jsonschema.Schema
	var plain map[string]any
	if c.Schema == nil || json.Unmarshal(c.Schema, &plain) != nil {
		v.add(at+"schema", "InvalidSchema", "must be a JSON Schema with type: object")
		return
	}
	if _, err := ResolveSchema(c.Schema); err != nil {
		v.add(at+"schema", "InvalidSchema", "%v", err)
		return
	}
	if err := json.Unmarshal(c.Schema, &s); err != nil || s.Type != "object" {
		v.add(at+"schema", "InvalidSchema", "must have type: object, since records have named fields")
		return
	}
	if !artifactsFindable(plain) {
		v.add(at+"schema", "NotYetSupported", "format: %s can be used only under properties and items, and not together with $ref", artifactFormat)
	}
	for i, name := range c.Guarded {
		field := fmt.Sprintf("%sguarded[%d]", at, i)
		if s.Properties[name] == nil {
			v.add(field, "NotFound", "the schema has no property named %s", name)
		} else if slices.Contains(s.Required, name) {
			v.add(field, "InvalidValue", "%s cannot be both guarded and required, since members with append could then add nothing", name)
		}
	}
}

func (v *validator) workspaces(t *Team, names map[string]bool) {
	used := map[string]bool{}
	for i, u := range t.Workspaces {
		at := fmt.Sprintf("spec.workspaces[%d].", i)
		v.ref(at+"workspaceRef", "Workspace", u.WorkspaceRef)
		if used[u.WorkspaceRef] {
			v.add(at+"workspaceRef", "DuplicateName", "the workspace %s is listed twice", u.WorkspaceRef)
		}
		used[u.WorkspaceRef] = true
		if u.Isolation != "run" && u.Isolation != "none" {
			v.add(at+"isolation", "InvalidValue", "must be run or none")
		}
		for j, a := range u.Access {
			v.access(fmt.Sprintf("%saccess[%d].", at, j), a, names)
		}
	}
}

func (v *validator) access(at string, a Access, names map[string]bool) {
	v.nonEmpty(at+"members", a.Members)
	v.known(at+"members", "member or group", a.Members, names)
	level := func(field, value string, levels []string) {
		if value != "" && !slices.Contains(levels, value) {
			v.add(at+field, "InvalidValue", "must be one of %s", strings.Join(levels, ", "))
		}
	}
	level("files", a.Files, FileLevels)
	level("collections", a.Collections, CollectionLevels)
	level("artifacts", a.Artifacts, ArtifactLevels)
	level("workLog", a.WorkLog, WorkLogLevels)
	if a.Files == "merge" || a.Files == "publish" {
		v.add(at+"files", "NotYetSupported", "agents cannot %s in this version", a.Files)
	}
	if a.Paths == nil {
		return
	}
	v.nonEmpty(at+"paths", a.Paths)
	if a.Files == "" || a.Files == "none" {
		v.add(at+"paths", "InvalidValue", "paths limit files, and this entry gives no access to files")
	}
	for i, p := range a.Paths {
		if _, err := CleanPath(p); err != nil {
			v.add(fmt.Sprintf("%spaths[%d]", at, i), "InvalidPath", "%v", err)
		}
	}
}
