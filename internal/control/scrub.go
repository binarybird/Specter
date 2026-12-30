package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/secret"
	"specter.dev/specter/internal/spec"
)

// scrubbers remembers each project's known values, as of a version of its secrets.
type scrubbers struct {
	mu  sync.Mutex
	all map[string]scrubberAt
}

type scrubberAt struct {
	version int64
	*secret.Scrubber
}

func (s *scrubbers) get(project string) scrubberAt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.all[project]
}

func (s *scrubbers) set(project string, at scrubberAt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.all == nil {
		s.all = map[string]scrubberAt{}
	}
	if at.version >= s.all[project].version {
		s.all[project] = at
	}
}

// every lists the scrubbers of all projects, in order.
func (s *scrubbers) every() (all []*secret.Scrubber) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, project := range slices.Sorted(maps.Keys(s.all)) {
		all = append(all, s.all[project].Scrubber)
	}
	return all
}

// scrubber finds a project's known values as they are now. What a transaction
// sees of its own changes must not be kept, because it may fail.
func (c *Control) scrubber(ctx context.Context, q queryer, project string, keep bool) (*secret.Scrubber, error) {
	var version int64
	err := q.QueryRow(ctx, `SELECT version FROM secret_versions WHERE project = $1`, project).Scan(&version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil // it never had a secret
	}
	if err != nil {
		return nil, err
	}
	if at := c.scrubbers.get(project); keep && at.version == version {
		return at.Scrubber, nil
	}
	known, err := c.known(ctx, q, project)
	if err != nil {
		return nil, fmt.Errorf("cannot tell which values are secret: %w", err)
	}
	s := secret.NewScrubber(known)
	if keep {
		c.scrubbers.set(project, scrubberAt{version, s})
	}
	return s, nil
}

// known lists a project's stored values, and the derived ones that contain any.
func (c *Control) known(ctx context.Context, q queryer, project string) ([]secret.Known, error) {
	rows, err := q.Query(ctx, selectStored+`WHERE o.project = $1 AND o.kind = 'Secret'`, project)
	if err != nil {
		return nil, err
	}
	stored, err := pgx.CollectRows(rows, scanStored)
	if err != nil {
		return nil, err
	}
	var all []secret.Known
	for _, o := range stored {
		s, name := o.Object.Spec.(*spec.Secret), o.Object.Metadata.Name
		values, err := c.values(ctx, q, o.UID)
		if err != nil {
			return nil, err
		}
		for _, v := range values {
			all = append(all, secret.Known{Name: name, Value: v})
		}
		for key := range s.Derived {
			if len(s.Needs(key)) == 0 || len(missing(s, key, values)) > 0 {
				continue
			}
			if v, err := buildKey(s, key, values); err == nil { // otherwise nobody can use it
				all = append(all, secret.Known{Name: name, Value: v})
			}
		}
	}
	return all, nil
}

// loadScrubbers prepares the known values of all projects, for the log.
func (c *Control) loadScrubbers(ctx context.Context) error {
	rows, err := c.db.Query(ctx, `SELECT project FROM secret_versions`)
	if err != nil {
		return err
	}
	projects, err := pgx.CollectRows(rows, pgx.RowTo[string])
	for _, p := range projects {
		if _, err := c.scrubber(ctx, c.db, p, true); err != nil {
			return err
		}
	}
	return err
}

// scrub gives the known values of a project during a transaction.
func (w *write) scrub(ctx context.Context, project string) (*secret.Scrubber, error) {
	if s, ok := w.scrubbers[project]; ok {
		return s, nil
	}
	s, err := w.c.scrubber(ctx, w, project, !slices.Contains(w.secrets, project))
	if err != nil {
		return nil, err
	}
	if w.scrubbers == nil {
		w.scrubbers = map[string]*secret.Scrubber{}
	}
	w.scrubbers[project] = s
	return s, nil
}

// clean scrubs texts in place.
func (w *write) clean(ctx context.Context, project string, texts ...*string) error {
	s, err := w.scrub(ctx, project)
	if err != nil {
		return err
	}
	for _, t := range texts {
		*t, _ = s.Text(*t)
	}
	return nil
}

// cleanJSON scrubs JSON in place. What is not JSON is left to later checks,
// which refuse it.
func (w *write) cleanJSON(ctx context.Context, project string, all ...*json.RawMessage) error {
	s, err := w.scrub(ctx, project)
	if err != nil {
		return err
	}
	for _, j := range all {
		if out, _, err := s.JSON(*j); err == nil {
			*j = out
		}
	}
	return nil
}

// scrubDocument scrubs text that may be JSON, which stays valid.
func scrubDocument(s *secret.Scrubber, text string) (string, bool) {
	if t := strings.TrimSpace(text); t != "" && strings.IndexByte(`{["`, t[0]) >= 0 {
		if out, changed, err := s.JSON(json.RawMessage(text)); err == nil {
			return string(out), changed
		}
	}
	return s.Text(text)
}

// scrubMessage scrubs one turn. The provider's own form may be signed, so it
// cannot be changed, and is dropped instead.
func scrubMessage(s *secret.Scrubber, m model.Message) (model.Message, bool) {
	if s == nil {
		return m, false
	}
	var changed, any bool
	m.Text, any = s.Text(m.Text)
	m.Reasoning, changed = s.Text(m.Reasoning)
	any = any || changed
	m.ToolCalls, m.ToolResults = slices.Clone(m.ToolCalls), slices.Clone(m.ToolResults)
	for i := range m.ToolCalls {
		t := &m.ToolCalls[i]
		if t.Name, changed = s.Text(t.Name); changed {
			any = true
		}
		if t.Args, changed = scrubDocument(s, t.Args); changed {
			any, t.Redacted = true, true
		}
	}
	for i := range m.ToolResults {
		t := &m.ToolResults[i]
		t.Text, changed = scrubDocument(s, t.Text)
		any = any || changed
	}
	if _, changed, err := s.JSON(m.Raw); changed || err != nil {
		any = true
	}
	if any {
		m.Raw = nil
	}
	return m, any
}

// scrubEntry scrubs what an audit entry says. The names of its details are fixed.
func (w *write) scrubEntry(ctx context.Context, e *audit.Entry) error {
	s, err := w.scrub(ctx, e.Stream)
	if s == nil || err != nil {
		return err
	}
	e.Target.Name, _ = s.Text(e.Target.Name)
	if e.Reason != nil {
		r := *e.Reason
		r.Message, _ = s.Text(r.Message)
		e.Reason = &r
	}
	e.Details = maps.Clone(e.Details)
	for name, v := range e.Details {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		clean, changed, err := s.JSON(b)
		if err != nil {
			return err
		}
		if changed {
			d := json.NewDecoder(bytes.NewReader(clean))
			d.UseNumber()
			var v any
			if err := d.Decode(&v); err != nil {
				return err
			}
			e.Details[name] = v
		}
	}
	return nil
}

// SecretDetected refuses content that holds a known value. Replacing the value would
// corrupt a file.
func SecretDetected(what, name string) *Error {
	return refuse("SecretDetected", "%s holds a value of the secret %s. Nothing was stored. Leave the value out, and name the secret instead", what, name)
}

// findSecrets reports where objects hold known values.
func (w *write) findSecrets(ctx context.Context, objs []*spec.Object) ([]spec.Problem, error) {
	var problems []spec.Problem
	for _, o := range objs {
		k := o.Key()
		s, err := w.scrub(ctx, k.Project)
		if err != nil {
			return nil, err
		}
		if s == nil {
			continue
		}
		var parts struct{ Metadata, Spec any }
		b, err := json.Marshal(map[string]any{"metadata": o.Metadata, "spec": o.Spec})
		if err != nil {
			return nil, err
		}
		d := json.NewDecoder(bytes.NewReader(b))
		d.UseNumber()
		if err := d.Decode(&parts); err != nil {
			return nil, err
		}
		k.Name, _ = s.Text(k.Name)
		found := func(field, name string) {
			field, _ = s.Text(field)
			problems = append(problems, spec.Problem{Object: k, Field: field, Code: "SecretDetected",
				Message: "holds a value of the secret " + name + ", which everyone who can see this object would see"})
		}
		walk("metadata", parts.Metadata, s, found)
		walk("spec", parts.Spec, s, found)
	}
	return problems, nil
}

// walk calls found with each field that holds a known value, in order.
func walk(field string, v any, s *secret.Scrubber, found func(field, name string)) {
	switch v := v.(type) {
	case map[string]any:
		for _, key := range slices.Sorted(maps.Keys(v)) {
			if name, ok := s.Find(key); ok {
				found(field, name)
			}
			walk(field+"."+key, v[key], s, found)
		}
	case []any:
		for i, item := range v {
			walk(fmt.Sprintf("%s[%d]", field, i), item, s, found)
		}
	case string, json.Number:
		if name, ok := s.Find(fmt.Sprint(v)); ok {
			found(field, name)
		}
	}
}

// LogHandler scrubs what is logged, for the secrets of all projects.
func (c *Control) LogHandler(h slog.Handler) slog.Handler { return logHandler{h, c} }

type logHandler struct {
	slog.Handler
	c *Control
}

func (h logHandler) Handle(ctx context.Context, r slog.Record) error {
	all := h.c.scrubbers.every()
	clean := slog.NewRecord(r.Time, r.Level, scrubAll(all, r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		clean.AddAttrs(scrubAttr(all, a))
		return true
	})
	return h.Handler.Handle(ctx, clean)
}

func (h logHandler) WithAttrs(as []slog.Attr) slog.Handler {
	all := h.c.scrubbers.every()
	clean := make([]slog.Attr, len(as))
	for i, a := range as {
		clean[i] = scrubAttr(all, a)
	}
	return logHandler{h.Handler.WithAttrs(clean), h.c}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{h.Handler.WithGroup(name), h.c}
}

func scrubAll(all []*secret.Scrubber, text string) string {
	for _, s := range all {
		text, _ = s.Text(text)
	}
	return text
}

func scrubAttr(all []*secret.Scrubber, a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	if v.Kind() == slog.KindGroup {
		var clean []slog.Attr
		for _, m := range v.Group() {
			clean = append(clean, scrubAttr(all, m))
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(clean...)}
	}
	before := v.String()
	if v.Kind() == slog.KindAny {
		before = fmt.Sprintf("%+v", v.Any())
	}
	if after := scrubAll(all, before); after != before {
		v = slog.StringValue(after)
	}
	return slog.Attr{Key: a.Key, Value: v}
}
