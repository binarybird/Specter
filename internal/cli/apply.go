package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"specter/api"
	"strings"

	"specter/client"
	"specter/internal/spec"
)

// load reads objects from a file, the YAML and JSON files of a folder, or
// standard input. It prints what is wrong with them.
func (c *cli) load(path string) ([]*spec.Object, error) {
	if path == "" {
		return nil, usageError("name a file or folder with -f")
	}
	files := []string{path}
	if path != "-" {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			files = nil
			entries, err := os.ReadDir(path)
			if err != nil {
				return nil, err
			}
			for _, e := range entries {
				switch filepath.Ext(e.Name()) {
				case ".yaml", ".yml", ".json":
					if !e.IsDir() {
						files = append(files, filepath.Join(path, e.Name()))
					}
				}
			}
		}
	}
	var objs []*spec.Object
	var problems []spec.Problem
	for _, file := range files {
		o, p, err := c.decode(file)
		if err != nil {
			return nil, err
		}
		objs, problems = append(objs, o...), append(problems, p...)
	}
	for _, p := range problems {
		fmt.Fprintln(c.err, p)
	}
	if len(problems) > 0 {
		return objs, silent
	}
	if len(objs) == 0 {
		return nil, fmt.Errorf("there are no objects in %s", path)
	}
	return objs, nil
}

func (c *cli) decode(file string) ([]*spec.Object, []spec.Problem, error) {
	if file == "-" {
		o, p := spec.Decode("standard input", c.in)
		return o, p, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	o, p := spec.Decode(file, f)
	return o, p, nil
}

func count(n int, what string) string {
	if n == 1 {
		return "1 object " + what
	}
	return fmt.Sprintf("%d objects %s", n, what)
}

func (c *cli) apply(args []string) error {
	var file string
	var dry bool
	var revision int64
	if _, err := c.parse(args, "only flags", 0, 0, func(f *flag.FlagSet) {
		f.StringVar(&file, "f", "", "")
		f.BoolVar(&dry, "dry-run", false, "")
		f.Int64Var(&revision, "if-revision", 0, "")
	}); err != nil {
		return err
	}
	objs, err := c.load(file)
	if err != nil {
		return err
	}
	changes, err := c.send(objs, dry, revision)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, ch := range changes {
		counts[ch.Action]++
	}
	var parts []string
	for _, action := range []string{"created", "updated", "unchanged"} {
		if n := counts[action]; n > 0 {
			parts = append(parts, count(n, action))
		}
	}
	line := strings.Join(parts, ", ")
	if dry {
		line += " (dry run: nothing was changed)"
	}
	fmt.Fprintln(c.out, line)
	return nil
}

// send applies objects, and adds file positions to the problems found.
func (c *cli) send(objs []*spec.Object, dry bool, revision int64) ([]api.Change, error) {
	if p := spec.Duplicates(objs); len(p) > 0 {
		return nil, &api.Error{Code: "ValidationFailed", Message: p[0].Message, Fields: p}
	}
	r := api.ApplyRequest{DryRun: dry, IfRevision: revision}
	for _, o := range objs {
		b, err := json.Marshal(o.Spec)
		if err != nil {
			return nil, err
		}
		r.Objects = append(r.Objects, api.Definition{APIVersion: o.APIVersion, Kind: o.Kind,
			Metadata: api.DefinitionMetadata{Name: o.Metadata.Name, Project: o.Metadata.Project, Labels: o.Metadata.Labels}, Spec: b})
	}
	if err := c.connect(); err != nil {
		return nil, err
	}
	changes, err := c.client.Apply(ctx, r)
	if e, ok := err.(*api.Error); ok {
		for i, p := range e.Fields {
			for _, o := range objs {
				if o.Key() == p.Object {
					e.Fields[i].Pos = o.At(p.Field)
				}
			}
		}
	}
	return changes, err
}

func (c *cli) lint(args []string) error {
	var file string
	if _, err := c.parse(args, "only flags", 0, 0, func(f *flag.FlagSet) { f.StringVar(&file, "f", "", "") }); err != nil {
		return err
	}
	objs, loadErr := c.load(file)
	if loadErr != nil && loadErr != silent {
		return loadErr
	}
	// What is missing here may be on the server, so it is only a warning.
	var missing []spec.Key
	problems := spec.Validate(objs, func(k spec.Key) (*spec.Object, bool) {
		missing = append(missing, k)
		return nil, false
	})
	bad := loadErr != nil
	for _, p := range problems {
		warning := false
		for _, k := range missing {
			warning = warning || p.Code == "NotFound" && strings.HasPrefix(p.Message, "there is no "+k.Kind+" named "+k.Name+" ")
		}
		if warning {
			fmt.Fprintln(c.err, "warning:", p)
		} else {
			bad = true
			fmt.Fprintln(c.err, p)
		}
	}
	for _, o := range objs {
		for _, p := range o.Warnings() {
			fmt.Fprintln(c.err, "warning:", p)
		}
	}
	if bad {
		return silent
	}
	if len(objs) == 1 {
		fmt.Fprintln(c.out, "1 object is valid")
	} else {
		fmt.Fprintln(c.out, len(objs), "objects are valid")
	}
	return nil
}

// kind accepts role, roles and Role, and gives Role.
func kind(s string) (string, error) {
	var names []string
	for _, k := range spec.Kinds() {
		low := strings.ToLower(k)
		if l := strings.ToLower(s); l == low || l == low+"s" {
			return k, nil
		}
		names = append(names, low)
	}
	return "", usageError(fmt.Sprintf("%q is not a kind. Kinds: %s", s, strings.Join(names, ", ")))
}

func (c *cli) get(args []string) error {
	var output string
	rest, err := c.parse(args, "a kind, and perhaps a name", 1, 2, func(f *flag.FlagSet) { f.StringVar(&output, "o", "", "") })
	if err != nil {
		return err
	}
	if output != "" && output != "yaml" {
		return usageError("the only output format is yaml")
	}
	k, err := kind(rest[0])
	if err != nil {
		return err
	}
	if len(rest) == 2 {
		n, err := name(rest[1])
		if err != nil {
			return err
		}
		p, err := c.here()
		if err != nil {
			return err
		}
		o, err := p.GetObject(ctx, k, n)
		if err != nil {
			return err
		}
		return c.printYAML(o)
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	all, err := p.ListObjects(ctx, k)
	if err != nil {
		return err
	}
	if output == "yaml" {
		for i, o := range all {
			if i > 0 {
				fmt.Fprintln(c.out, "---")
			}
			if err := c.printYAML(o); err != nil {
				return err
			}
		}
		return nil
	}
	rows := [][]string{{"NAME", "REVISION", "UPDATED"}}
	for _, o := range all {
		rows = append(rows, []string{o.Metadata.Name, fmt.Sprint(o.Metadata.Revision), ago(o.Metadata.UpdatedAt)})
	}
	c.table(rows)
	return nil
}

func (c *cli) printYAML(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b, err := toYAML(raw)
	if err != nil {
		return err
	}
	_, err = io.WriteString(c.out, string(b))
	return err
}

func (c *cli) delete(args []string) error {
	var data bool
	rest, err := c.parse(args, "a kind and a name", 2, 2, func(f *flag.FlagSet) { f.BoolVar(&data, "delete-data", false, "") })
	if err != nil {
		return err
	}
	k, err := kind(rest[0])
	if err != nil {
		return err
	}
	n, err := name(rest[1])
	if err != nil {
		return err
	}
	p, err := c.here()
	if err != nil {
		return err
	}
	if err := p.DeleteObject(ctx, k, n, client.DeleteOptions{Data: data}); err != nil {
		return err
	}
	fmt.Fprintln(c.out, n, "deleted")
	return nil
}
