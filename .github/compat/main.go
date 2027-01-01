// Command compat fails if a description of the API takes away or changes
// something that an older one promises. Usage: compat OLD NEW
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: compat OLD NEW")
		os.Exit(2)
	}
	was, err1 := os.ReadFile(os.Args[1])
	now, err2 := os.ReadFile(os.Args[2])
	var found []string
	err := errors.Join(err1, err2)
	if err == nil {
		found, err = compare(was, now)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	if len(found) > 0 {
		fmt.Println("These changes break programs that use the API. Within v1, only additions are allowed:")
		for _, f := range found {
			fmt.Println("-", f)
		}
		os.Exit(1)
	}
	fmt.Println("The API only has additions, or no changes.")
}

type object = map[string]any

type content = map[string]struct{ Schema object }

type operation struct {
	OperationID string
	Parameters  []struct {
		Name, In string
		Required bool
		Schema   object
	}
	RequestBody struct {
		Required bool
		Content  content
	}
	Responses map[string]struct {
		Content content
		Codes   []string `json:"x-codes"`
	}
}

type document struct {
	Security   []any
	Paths      map[string]map[string]operation
	Components struct {
		Schemas         map[string]object
		SecuritySchemes map[string]struct{ Type, Scheme, In, Name string }
	}
}

type checker struct {
	was, now document
	seen     map[string]bool
	found    []string
}

func compare(was, now []byte) ([]string, error) {
	c := checker{seen: map[string]bool{}}
	if err := errors.Join(json.Unmarshal(was, &c.was), json.Unmarshal(now, &c.now)); err != nil {
		return nil, err
	}
	if len(c.was.Paths) == 0 {
		return nil, errors.New("the old file describes no operations")
	}
	if !reflect.DeepEqual(c.was.Security, c.now.Security) || !reflect.DeepEqual(c.was.Components.SecuritySchemes, c.now.Components.SecuritySchemes) {
		c.add("programs have to sign in in another way")
	}
	for _, path := range slices.Sorted(maps.Keys(c.was.Paths)) {
		for _, method := range slices.Sorted(maps.Keys(c.was.Paths[path])) {
			name := strings.ToUpper(method) + " " + path
			if op, ok := c.now.Paths[path][method]; ok {
				c.operation(name, c.was.Paths[path][method], op)
			} else {
				c.add("%s is gone", name)
			}
		}
	}
	return c.found, nil
}

func (c *checker) add(format string, args ...any) {
	if s := fmt.Sprintf(format, args...); !slices.Contains(c.found, s) {
		c.found = append(c.found, s)
	}
}

func (c *checker) operation(name string, was, now operation) {
	if was.OperationID != now.OperationID {
		c.add("%s is not called %s any more", name, was.OperationID)
	}
	type key struct{ in, name string }
	old, left := map[key]bool{}, map[key]bool{}
	for _, p := range was.Parameters {
		old[key{p.In, p.Name}] = p.Required
		for _, n := range now.Parameters {
			if p.Name == n.Name && p.In == n.In {
				left[key{p.In, p.Name}] = true
				c.schema(name+": parameter "+p.Name, true, p.Schema, n.Schema)
			}
		}
		if !left[key{p.In, p.Name}] {
			c.add("%s: parameter %s is gone", name, p.Name)
		}
	}
	for _, p := range now.Parameters {
		if p.Required && !old[key{p.In, p.Name}] {
			c.add("%s: parameter %s is needed now", name, p.Name)
		}
	}
	if now.RequestBody.Required && !was.RequestBody.Required {
		c.add("%s: a body is needed now", name)
	}
	c.content(name+": request", true, was.RequestBody.Content, now.RequestBody.Content)
	for _, status := range slices.Sorted(maps.Keys(was.Responses)) {
		r, ok := now.Responses[status]
		for _, code := range was.Responses[status].Codes {
			if !slices.Contains(r.Codes, code) {
				c.add("%s: the error %s %s is gone", name, status, code) // it may have another name now
			}
		}
		if ok {
			c.content(name+": answer", false, was.Responses[status].Content, r.Content)
		} else if strings.HasPrefix(status, "2") { // an error that does not happen any more harms nobody
			c.add("%s: answer %s is gone", name, status)
		}
	}
}

func (c *checker) content(name string, sent bool, was, now content) {
	for _, kind := range slices.Sorted(maps.Keys(was)) {
		if n, ok := now[kind]; ok {
			c.schema(name, sent, was[kind].Schema, n.Schema)
		} else {
			c.add("%s: %s is gone", name, kind)
		}
	}
}

// resolve follows references, and returns the name of the last.
func resolve(d document, s object) (object, string) {
	name := ""
	for {
		ref, ok := s["$ref"].(string)
		if !ok {
			return s, name
		}
		name = strings.TrimPrefix(ref, "#/components/schemas/")
		s = d.Components.Schemas[name]
	}
}

// schema compares types. What a program sends may lose demands, and what it gets
// may gain promises, but not the other way round.
func (c *checker) schema(name string, sent bool, was, now object) {
	was, a := resolve(c.was, was)
	now, b := resolve(c.now, now)
	if a != "" {
		name = a // it is the same wherever it is used
		pair := fmt.Sprint(a, " ", b, " ", sent)
		if c.seen[pair] {
			return
		}
		c.seen[pair] = true
	}
	parts := []string{"description", "title", "examples", "deprecated", "properties", "required", "items", "additionalProperties", "anyOf", "x-by-kind"}
	rest := func(s object) object {
		out := maps.Clone(s)
		maps.DeleteFunc(out, func(k string, _ any) bool { return slices.Contains(parts, k) })
		return out
	}
	if x, y := rest(was), rest(now); len(x)+len(y) > 0 && !reflect.DeepEqual(x, y) {
		c.add("%s has another type", name)
		return
	}
	for _, k := range []string{"items", "additionalProperties"} {
		x, isObject := was[k].(object)
		y, isToo := now[k].(object)
		switch {
		case isObject && isToo:
			c.schema(name+".*", sent, x, y)
		case !reflect.DeepEqual(was[k], now[k]):
			c.add("%s.* has another type", name)
		}
	}
	options, _ := was["anyOf"].([]any)
	left, _ := now["anyOf"].([]any)
	if len(options) == 0 && len(left) > 0 {
		c.add("%s has another type", name)
	}
	for _, o := range options {
		// An option is known by its reference, or else by all of it.
		i := slices.IndexFunc(left, func(n any) bool { return reflect.DeepEqual(o, n) })
		x, _ := o.(object)
		if i < 0 {
			c.add("%s: %v is no choice any more", name, o)
		} else if _, ok := x["$ref"]; ok {
			c.schema(name, sent, x, left[i].(object))
		}
	}
	kinds, _ := was["x-by-kind"].(object)
	known, _ := now["x-by-kind"].(object)
	for _, k := range slices.Sorted(maps.Keys(kinds)) {
		if known[k] == nil {
			c.add("%s of a %s is gone", name, k)
		} else if !strings.HasSuffix(name, ".spec") { // definitions have a version of their own
			c.schema(name, sent, object{"$ref": kinds[k]}, object{"$ref": known[k]})
		}
	}
	old, _ := was["properties"].(object)
	all, _ := now["properties"].(object)
	for _, f := range slices.Sorted(maps.Keys(old)) {
		x, _ := old[f].(object)
		if y, ok := all[f].(object); ok {
			c.schema(name+"."+f, sent, x, y)
		} else {
			c.add("%s.%s is gone", name, f)
		}
	}
	before, _ := was["required"].([]any)
	after, _ := now["required"].([]any)
	if sent {
		for _, f := range after {
			if !slices.Contains(before, f) {
				c.add("%s.%v is needed now", name, f)
			}
		}
		return
	}
	for _, f := range before {
		if !slices.Contains(after, f) {
			c.add("%s.%v can be missing now", name, f)
		}
	}
}
