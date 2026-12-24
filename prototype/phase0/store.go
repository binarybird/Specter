package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/google/jsonschema-go/jsonschema"
)

type Record struct {
	ID     string         `json:"id"`
	Author string         `json:"author"`
	Task   string         `json:"task"`
	Data   map[string]any `json:"data"`
}

type collection struct {
	schema    *jsonschema.Resolved
	artifacts []string // fields with format: specter-artifact
	guarded   []string
	records   []*Record
}

// Store is the run's workspace: records in memory, files and artifacts on disk.
type Store struct {
	mu    sync.Mutex
	dir   string
	cols  map[string]*collection
	files map[string]string
	arts  map[string]string
	work  map[string]*workItem
	nextR int
}

func newStore(dir string, w Workspace) (*Store, error) {
	s := &Store{dir: dir, cols: map[string]*collection{}, files: map[string]string{}, arts: map[string]string{}, work: map[string]*workItem{}}
	for _, d := range []string{"files", "artifacts"} {
		if err := os.MkdirAll(filepath.Join(dir, d), 0o755); err != nil {
			return nil, err
		}
	}
	for _, c := range w.Collections {
		raw, err := json.Marshal(c.Schema)
		if err != nil {
			return nil, err
		}
		var sc jsonschema.Schema
		if err := json.Unmarshal(raw, &sc); err != nil {
			return nil, fmt.Errorf("collection %s: %w", c.Name, err)
		}
		col := &collection{guarded: c.Guarded}
		for name, p := range sc.Properties {
			if p.Format == "specter-artifact" {
				col.artifacts = append(col.artifacts, name)
			}
		}
		if col.schema, err = sc.Resolve(nil); err != nil {
			return nil, fmt.Errorf("collection %s: %w", c.Name, err)
		}
		s.cols[c.Name] = col
	}
	return s, nil
}

func (s *Store) validate(c *collection, data map[string]any) error {
	if err := c.schema.Validate(data); err != nil {
		return err
	}
	for _, f := range c.artifacts {
		if v, ok := data[f]; ok {
			if id, _ := v.(string); s.arts[id] == "" {
				return fmt.Errorf("%s: %v is not an artifact ID; use the ID shown when the image was saved, such as a1", f, v)
			}
		}
	}
	return nil
}

func (s *Store) add(col, author, task string, mayGuard bool, data map[string]any) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cols[col]
	if c == nil {
		return "", fmt.Errorf("no collection %q", col)
	}
	for _, f := range c.guarded {
		if _, ok := data[f]; ok && !mayGuard {
			return "", fmt.Errorf("FieldGuarded: you may not set %s; leave it out", f)
		}
	}
	if err := s.validate(c, data); err != nil {
		return "", err
	}
	s.nextR++
	r := &Record{ID: fmt.Sprintf("r%d", s.nextR), Author: author, Task: task, Data: data}
	c.records = append(c.records, r)
	return r.ID, nil
}

func (s *Store) update(col, id string, changes map[string]any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cols[col]
	if c == nil {
		return fmt.Errorf("no collection %q", col)
	}
	for _, r := range c.records {
		if r.ID != id {
			continue
		}
		next := map[string]any{}
		for k, v := range r.Data {
			next[k] = v
		}
		for k, v := range changes {
			next[k] = v
		}
		if err := s.validate(c, next); err != nil {
			return err
		}
		r.Data = next
		return nil
	}
	return fmt.Errorf("no record %q in %s", id, col)
}

func (s *Store) query(col string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c := s.cols[col]
	if c == nil {
		return "", fmt.Errorf("no collection %q", col)
	}
	b, err := json.MarshalIndent(c.records, "", " ")
	return string(b), err
}

func (s *Store) write(path, text string) error {
	clean := strings.TrimPrefix(path, "/")
	if clean == "" || !filepath.IsLocal(clean) {
		return errors.New("the path must stay inside the workspace")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	full := filepath.Join(s.dir, "files", clean)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	s.files["/"+clean] = text
	return os.WriteFile(full, []byte(text), 0o644)
}

// load copies a folder in as the starting files. It stands in for files.import.
func (s *Store) load(dir string) error {
	return filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		s.files["/"+filepath.ToSlash(rel)] = string(b)
		return err
	})
}

func (s *Store) list() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, f := range sortedKeys(s.files) {
		fmt.Fprintf(&b, "%s (%d lines)\n", f, strings.Count(s.files[f], "\n"))
	}
	return b.String()
}

func (s *Store) search(pattern string) (string, error) {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	n := 0
	for _, f := range sortedKeys(s.files) {
		for i, l := range strings.Split(s.files[f], "\n") {
			if re.MatchString(l) {
				if n++; n > 100 {
					return b.String() + "[more than 100 matches; narrow the pattern]", nil
				}
				fmt.Fprintf(&b, "%s:%d: %s\n", f, i+1, l)
			}
		}
	}
	return fmt.Sprintf("%d matches\n%s", n, b.String()), nil
}

type workItem struct {
	State  string `json:"state"` // claimed or done
	Agent  string `json:"agent"`
	Task   string `json:"task"`
	Result string `json:"result,omitempty"`
}

func workKey(k string) string { return strings.ToLower(strings.TrimSpace(k)) }

func (w *workItem) describe(k string) string {
	if w.State == "done" {
		return fmt.Sprintf("%s: done by %s: %s\n", k, w.Agent, w.Result)
	}
	return fmt.Sprintf("%s: claimed by %s\n", k, w.Agent)
}

func (s *Store) claim(agent, task string, items []string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, k := range items {
		k = workKey(k)
		w := s.work[k]
		switch {
		case k == "":
		case w == nil || (w.State == "claimed" && w.Task == task):
			s.work[k] = &workItem{State: "claimed", Agent: agent, Task: task}
			fmt.Fprintf(&b, "%s: claimed by you\n", k)
		default:
			b.WriteString(w.describe(k))
		}
	}
	return b.String()
}

// settle finishes a claim, or gives it up if done is false.
func (s *Store) settle(task, item, result string, done bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := workKey(item)
	w := s.work[k]
	if w == nil || w.State != "claimed" || w.Task != task {
		return fmt.Errorf("you do not hold a claim on %q", k)
	}
	if done {
		w.State, w.Result = "done", result
	} else {
		delete(s.work, k)
	}
	return nil
}

// release frees whatever a finished task still holds.
func (s *Store) release(task string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, w := range s.work {
		if w.State == "claimed" && w.Task == task {
			delete(s.work, k)
		}
	}
}

func (s *Store) workList() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, k := range sortedKeys(s.work) {
		b.WriteString(s.work[k].describe(k))
	}
	if b.Len() == 0 {
		return "The work log is empty."
	}
	return b.String()
}

func (s *Store) read(path string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.files["/"+strings.TrimPrefix(path, "/")]; ok {
		return t, nil
	}
	names := []string{}
	for f := range s.files {
		names = append(names, f)
	}
	sort.Strings(names)
	return "", fmt.Errorf("no file %q; files: %v", path, names)
}

func (s *Store) artifact(mime string, data []byte) (string, error) {
	ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}[mime]
	s.mu.Lock()
	defer s.mu.Unlock()
	id := fmt.Sprintf("a%d", len(s.arts)+1)
	if err := os.WriteFile(filepath.Join(s.dir, "artifacts", id+ext), data, 0o644); err != nil {
		return "", err
	}
	s.arts[id] = id + ext
	return id, nil
}

func (s *Store) save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	all := map[string][]*Record{}
	for n, c := range s.cols {
		all[n] = c.records
	}
	return errors.Join(writeJSON(filepath.Join(s.dir, "records.json"), all), writeJSON(filepath.Join(s.dir, "worklog.json"), s.work))
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o644)
}
