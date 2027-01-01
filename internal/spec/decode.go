package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

// Decode reads YAML documents. JSON is YAML too, but DecodeJSON handles every
// JSON string escape. Objects with problems are still returned when their kind
// is known, so that all problems can be reported at once.
func Decode(file string, r io.Reader) ([]*Object, []Problem) {
	var objs []*Object
	var problems []Problem
	dec := yaml.NewDecoder(r)
	for {
		var doc yaml.Node
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return objs, problems
		}
		if err != nil {
			return objs, append(problems, Problem{Code: "InvalidYAML", Field: "document",
				Message: strings.TrimPrefix(err.Error(), "yaml: "), Pos: file})
		}
		if len(doc.Content) == 0 || doc.Content[0].Tag == "!!null" {
			continue
		}
		d := &decoder{file: file, lines: map[string]int{}}
		value := d.fromYAML(doc.Content[0], "")
		o := d.object(value)
		problems = append(problems, d.problems...)
		if o != nil {
			objs = append(objs, o)
		}
	}
}

// DecodeJSON reads one object sent to the API.
func DecodeJSON(b []byte) (*Object, []Problem) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil {
		return nil, []Problem{{Code: "InvalidJSON", Field: "document", Message: err.Error()}}
	}
	d := &decoder{}
	return d.object(value), d.problems
}

type decoder struct {
	file     string
	lines    map[string]int
	key      Key
	problems []Problem
}

func (d *decoder) add(field, code, format string, args ...any) {
	d.problems = append(d.problems, Problem{Object: d.key, Field: field, Code: code,
		Message: fmt.Sprintf(format, args...), Pos: position(d.file, d.lines, field)})
}

// position finds the line of a field, or of the nearest parent that exists.
func position(file string, lines map[string]int, field string) string {
	if lines == nil {
		return ""
	}
	for {
		if line, ok := lines[field]; ok {
			return fmt.Sprintf("%s:%d", file, line)
		}
		i := strings.LastIndexAny(field, ".[")
		if i < 0 {
			return fmt.Sprintf("%s:%d", file, lines[""])
		}
		field = field[:i]
	}
}

// At gives the "file:line" of a field, for an object read from a file.
func (o *Object) At(field string) string { return position(o.file, o.lines, field) }

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

// fromYAML turns a node into plain JSON values and notes the line of each field.
func (d *decoder) fromYAML(n *yaml.Node, path string) any {
	if _, ok := d.lines[path]; !ok {
		d.lines[path] = n.Line
	}
	switch n.Kind {
	case yaml.MappingNode:
		m := map[string]any{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			name := n.Content[i].Value
			at := join(path, name)
			d.lines[at] = n.Content[i].Line
			if _, dup := m[name]; dup {
				d.add(at, "DuplicateField", "appears twice")
			}
			m[name] = d.fromYAML(n.Content[i+1], at)
		}
		return m
	case yaml.SequenceNode:
		s := make([]any, 0, len(n.Content))
		for i, c := range n.Content {
			s = append(s, d.fromYAML(c, fmt.Sprintf("%s[%d]", path, i)))
		}
		return s
	case yaml.AliasNode:
		d.add(path, "InvalidValue", "YAML aliases are not supported")
		return nil
	}
	var v any
	switch n.Tag {
	case "!!null":
		return nil
	case "!!bool", "!!int", "!!float":
		if err := n.Decode(&v); err != nil {
			d.add(path, "InvalidValue", "%v", err)
			return nil
		}
		if _, err := json.Marshal(v); err != nil {
			d.add(path, "InvalidValue", "must be a finite number")
			return nil
		}
		return v
	}
	return n.Value // text, and dates, which stay as written
}

func (d *decoder) object(value any) *Object {
	top, ok := value.(map[string]any)
	if !ok {
		d.add("document", "InvalidValue", "must be an object with apiVersion, kind, metadata and spec")
		return nil
	}
	text := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }
	meta, _ := top["metadata"].(map[string]any)
	o := &Object{APIVersion: text(top, "apiVersion"), Kind: text(top, "kind"), file: d.file, lines: d.lines}
	if d.lines != nil {
		o.Pos = position(d.file, d.lines, "")
	}
	d.key = Key{Project: text(meta, "project"), Kind: o.Kind, Name: text(meta, "name")}
	if d.key.Project == "" {
		d.key.Project = DefaultProject
	}
	for name := range top {
		switch name {
		case "apiVersion", "kind", "metadata", "spec":
		case "status": // written only by Specter; accepted so that `get -o yaml` output can be applied
		default:
			d.add(name, "UnknownField", "unknown field")
		}
	}
	if o.APIVersion != APIVersion {
		d.add("apiVersion", "InvalidValue", "must be %s", APIVersion)
	}
	create, known := kinds[o.Kind]
	if !known {
		if laterKinds[o.Kind] {
			d.add("kind", "NotYetSupported", "%s is not supported in this version", o.Kind)
		} else {
			d.add("kind", "UnknownKind", "%q is not a kind", o.Kind)
		}
		return nil
	}
	// The server adds these. They are ignored so that `get -o yaml` output can be applied.
	for _, k := range []string{"uid", "revision", "createdAt", "updatedAt"} {
		delete(meta, k)
	}
	before := len(d.problems)
	for _, part := range []string{"metadata", "spec"} {
		d.noNUL(top[part], part)
	}
	d.check(top["metadata"], reflect.TypeFor[Meta](), "metadata")
	o.Spec = create()
	d.check(top["spec"], reflect.TypeOf(o.Spec).Elem(), "spec")
	if len(d.problems) == before {
		if err := errors.Join(convert(top["metadata"], &o.Metadata), convert(top["spec"], o.Spec)); err != nil {
			d.add("spec", "InvalidValue", "%v", err)
		}
	} else {
		o.Spec = nil // reported already; Validate skips it
	}
	o.Metadata.Name, o.Metadata.Project = d.key.Name, d.key.Project
	defaults(o.Spec)
	return o
}

// noNUL refuses the one character that PostgreSQL cannot store in JSON.
func (d *decoder) noNUL(value any, path string) {
	switch v := value.(type) {
	case string:
		if strings.Contains(v, "\x00") {
			d.add(path, "InvalidValue", "must not contain the NUL character")
		}
	case []any:
		for i, item := range v {
			d.noNUL(item, fmt.Sprintf("%s[%d]", path, i))
		}
	case map[string]any:
		for _, name := range sortedKeys(v) {
			d.noNUL(name, path)
			d.noNUL(v[name], join(path, name))
		}
	}
}

func defaults(s any) {
	switch s := s.(type) {
	case *Team:
		for i := range s.Members {
			if s.Members[i].Count == (Count{}) {
				s.Members[i].Count = Count{1, 1}
			}
		}
		for i := range s.Plan {
			p := &s.Plan[i]
			if p.OnDependencyFailure == "" {
				p.OnDependencyFailure = "fail"
			}
			if p.Review != nil && p.Review.MaxRounds == 0 {
				p.Review.MaxRounds = DefaultMaxRounds
			}
		}
		for i := range s.Workspaces {
			if s.Workspaces[i].Isolation == "" {
				s.Workspaces[i].Isolation = "run"
			}
		}
	case *ToolServer:
		if l := s.Local; l != nil {
			if l.Protocol == "" {
				l.Protocol = "stdio"
			}
			if l.Scope == "" {
				l.Scope = "task"
			}
		}
	case *TeamRun:
		if s.Task != nil && s.Task.Deadline == 0 {
			s.Task.Deadline = day
		}
	}
}

func convert(value, into any) error {
	b, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, into)
}

// check compares a value with the type it will be read into, and reports each
// mismatch with its path.
func (d *decoder) check(value any, t reflect.Type, path string) {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t == reflect.TypeFor[Later]() {
		d.add(path, "NotYetSupported", "not supported in this version")
		return
	}
	if value == nil || t == reflect.TypeFor[json.RawMessage]() {
		return
	}
	if t == reflect.TypeFor[Duration]() {
		text, ok := value.(string)
		if !ok {
			text = fmt.Sprint(value)
		}
		if _, err := ParseDuration(text); err != nil || !ok {
			d.add(path, "InvalidValue", "%q is not a duration such as 30s, 10m, 4h or 90d", text)
		}
		return
	}
	custom := reflect.PointerTo(t).Implements(reflect.TypeFor[json.Unmarshaler]())
	switch {
	case t.Kind() == reflect.Struct && !custom:
		m, ok := value.(map[string]any)
		if !ok {
			d.add(path, "InvalidValue", "must have named fields")
			return
		}
		fields := map[string]reflect.Type{}
		for i := range t.NumField() {
			name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
			fields[name] = t.Field(i).Type
		}
		for _, name := range sortedKeys(m) {
			if ft, ok := fields[name]; ok {
				at := join(path, name)
				d.check(m[name], ft, at)
				var n int64
				if t == reflect.TypeFor[Budget]() && ft.Kind() == reflect.Int64 && convert(m[name], &n) == nil && m[name] != nil && n < 1 {
					d.add(at, "InvalidValue", "must be at least 1; leave it out for no limit")
				}
				if (t == reflect.TypeFor[Review]() || t == reflect.TypeFor[MessageLimits]()) && ft.Kind() == reflect.Int && convert(m[name], &n) == nil && m[name] != nil && n < 1 {
					d.add(at, "InvalidValue", "must be at least 1; leave it out for the default")
				}
			} else {
				d.add(join(path, name), "UnknownField", "unknown field")
			}
		}
	case t.Kind() == reflect.Slice && !custom:
		s, ok := value.([]any)
		if !ok {
			d.add(path, "InvalidValue", "must be a list")
			return
		}
		for i, v := range s {
			d.check(v, t.Elem(), fmt.Sprintf("%s[%d]", path, i))
		}
	default:
		if err := convert(value, reflect.New(t).Interface()); err != nil {
			message := err.Error()
			var typeErr *json.UnmarshalTypeError
			if errors.As(err, &typeErr) {
				message = "must be " + kindName(t)
			}
			d.add(path, "InvalidValue", "%s", message)
		}
	}
}

func kindName(t reflect.Type) string {
	switch t.Kind() {
	case reflect.String:
		return "text; put quotes around a number"
	case reflect.Bool:
		return "true or false"
	case reflect.Float64:
		return "a number"
	case reflect.Map:
		return "a map of text to text"
	}
	return "a whole number"
}

// DecodeBudget reads a budget sent by itself.
func DecodeBudget(b []byte) (Budget, []Problem) {
	var value any
	var out Budget
	d := &decoder{}
	if err := json.Unmarshal(b, &value); err != nil {
		return out, []Problem{{Code: "InvalidJSON", Field: "spec.budget", Message: err.Error()}}
	}
	d.check(value, reflect.TypeFor[Budget](), "spec.budget")
	if len(d.problems) == 0 {
		if err := convert(value, &out); err != nil {
			d.add("spec.budget", "InvalidValue", "%v", err)
		}
	}
	return out, d.problems
}
