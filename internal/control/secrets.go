package control

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/secret"
	"specter.dev/specter/internal/spec"
)

// openMaster reads the master key at start. A new one is made only if nothing
// was ever encrypted with another.
func (c *Control) openMaster(ctx context.Context) error {
	if err := os.MkdirAll(c.data, 0o700); err != nil {
		return err
	}
	path := filepath.Join(c.data, "master-key")
	var used string
	err := c.db.QueryRow(ctx, `SELECT master FROM secret_values LIMIT 1`).Scan(&used)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	m, err := secret.OpenMaster(path, used == "")
	if errors.Is(err, secret.ErrNoMaster) {
		return fmt.Errorf("the master key %s is missing, and the stored secrets cannot be read without it: put the file back from a backup", path)
	}
	if err != nil {
		return err
	}
	if used != "" && m.ID() != used {
		return fmt.Errorf("the stored secrets were encrypted with another master key than the one in %s: put the right file back", path)
	}
	c.master = m
	return c.loadScrubbers(ctx)
}

type SecretStatus struct {
	Keys       map[string]bool `json:"keys"` // whether each has a value
	UsedBy     []string        `json:"usedBy"`
	Conditions []Condition     `json:"conditions"`
}

type Condition struct {
	Type   string `json:"type"`
	Status bool   `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// KeyCheck says whether a derived key can be built.
type KeyCheck struct {
	Key     string `json:"key"`
	Problem string `json:"problem,omitempty"`
}

func bound(uid, key string) string { return uid + "/" + key }

// values decrypts what a secret stores.
func (c *Control) values(ctx context.Context, q queryer, uid string) (map[string]string, error) {
	if c.master == nil {
		return nil, errors.New("the master key was not opened")
	}
	rows, err := q.Query(ctx, `SELECT key, master, value_key, value FROM secret_values WHERE uid = $1`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := map[string]string{}
	for rows.Next() {
		var key string
		var s secret.Sealed
		if err := rows.Scan(&key, &s.Master, &s.Key, &s.Value); err != nil {
			return nil, err
		}
		v, err := c.master.Open(s, bound(uid, key))
		if err != nil {
			return nil, err
		}
		all[key] = string(v)
	}
	return all, rows.Err()
}

func notSet(name string, keys []string) string {
	for i := range keys {
		if name != "" {
			keys[i] = name + "." + keys[i]
		}
	}
	return "SecretNotSet: " + strings.Join(keys, ", ")
}

// missing lists the stored keys behind a key that have no value.
func missing(s *spec.Secret, key string, values map[string]string) []string {
	return slices.DeleteFunc(slices.Clone(s.Needs(key)), func(n string) bool { _, ok := values[n]; return ok })
}

// buildKey gives the value of a stored or derived key, all of whose parts are set.
func buildKey(s *spec.Secret, key string, values map[string]string) (string, error) {
	text, derived := s.Derived[key]
	if !derived {
		return values[key], nil
	}
	t, err := secret.Parse(text)
	if err != nil {
		return "", err
	}
	return t.Build(func(n string) string {
		if v, ok := s.Values[n]; ok {
			return v
		}
		return values[n]
	})
}

// keyValue is a key ready for use.
type keyValue struct{ value string }

func (keyValue) String() string { return "[secret]" }

// openKey gives a key's value as it is now.
func (c *Control) openKey(ctx context.Context, q queryer, k spec.Key, key string) (v keyValue, err error) {
	o, err := get(ctx, q, k)
	if err != nil {
		return v, err
	}
	s := o.Object.Spec.(*spec.Secret)
	if !s.Has(key) {
		return v, refuse("NotFound", "%s has no key named %s", k, key)
	}
	values, err := c.values(ctx, q, o.UID)
	if err != nil {
		return v, err
	}
	if m := missing(s, key, values); len(m) > 0 {
		return v, refuse("SecretNotSet", "%s", strings.TrimPrefix(notSet(k.Name, m), "SecretNotSet: "))
	}
	if v.value, err = buildKey(s, key, values); err != nil {
		return keyValue{}, refuse("SecretInvalid", "the key %s of %s cannot be built: %v", key, k, err)
	}
	return v, nil
}

// secretsChanged tells everything that remembers a project's secrets to read them again.
func (w *write) secretsChanged(ctx context.Context, project string) error {
	w.changed = true
	w.scrubbers = nil
	if !slices.Contains(w.secrets, project) {
		w.secrets = append(w.secrets, project)
	}
	_, err := w.Exec(ctx, `INSERT INTO secret_versions VALUES ($1, 1) ON CONFLICT (project) DO UPDATE SET version = secret_versions.version + 1`, project)
	return err
}

// keepKeys deletes the values of a secret's keys that are not listed.
func (w *write) keepKeys(ctx context.Context, k spec.Key, uid string, keys []string) error {
	rows, err := w.Query(ctx, `DELETE FROM secret_values WHERE uid = $1 AND key <> ALL($2) RETURNING key`, uid, append([]string{}, keys...))
	if err != nil {
		return err
	}
	gone, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	slices.Sort(gone)
	for _, key := range gone {
		if err := w.auditSecret(ctx, k, uid, "secret.deleted", key, nil); err != nil {
			return err
		}
	}
	return w.secretsChanged(ctx, k.Project)
}

// auditSecret names the key as part of the target, because one operation may
// concern several.
func (w *write) auditSecret(ctx context.Context, k spec.Key, uid, action, key string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	details["key"] = key
	return w.audit(ctx, audit.Entry{Stream: k.Project, Action: action, Outcome: "succeeded",
		Target: audit.Target{Kind: k.Kind, ID: bound(uid, key), Name: k.Name}, Details: details})
}

// SetSecret stores a value. It creates the secret if there is none.
func (c *Control) SetSecret(ctx context.Context, by Caller, k spec.Key, key string, value []byte, allowShort bool) error {
	if c.master == nil {
		return errors.New("the master key was not opened")
	}
	switch {
	case !secret.ValidName(key):
		return refuse("InvalidRequest", "a key is named with letters, digits and underscores, not starting with a digit")
	case len(value) == 0:
		return refuse("InvalidRequest", "the value is empty")
	case len(value) > secret.MaxSize:
		return refuse("InvalidRequest", "the value is over 64 KiB")
	case !utf8.Valid(value) || slices.Contains(value, 0):
		return refuse("InvalidRequest", "the value must be UTF-8 text without NUL characters; encode binary values, for example as base64")
	case len(value) < secret.MinLength && !allowShort:
		return refuse("SecretTooShort", "the value has under %d characters, so it could not be removed from logs and transcripts; use --allow-short to store it all the same, or put it in values if it is not sensitive", secret.MinLength)
	}
	_, err := change(ctx, c, by, "setSecret", []any{k, key, c.master.Tag(value), allowShort}, false, func(w *write) (struct{}, error) {
		var none struct{}
		if err := lockProject(ctx, w, k.Project); err != nil {
			return none, err
		}
		o, err := get(ctx, w, k)
		if Code(err) == "NotFound" {
			created := &spec.Object{APIVersion: spec.APIVersion, Kind: "Secret", Metadata: spec.Meta{Name: k.Name, Project: k.Project}, Spec: &spec.Secret{Keys: []string{key}}}
			if p := spec.Validate([]*spec.Object{created}, func(spec.Key) (*spec.Object, bool) { return nil, false }); len(p) > 0 {
				return none, refuse("InvalidRequest", "%s", p[0].Message)
			}
			if _, err := w.applyOne(ctx, created, 0); err != nil {
				return none, err
			}
			o, err = get(ctx, w, k)
		}
		if err != nil {
			return none, err
		}
		s := o.Object.Spec.(*spec.Secret)
		if !slices.Contains(s.Keys, key) {
			return none, refuse("NotFound", "%s has no stored key named %s; add it to spec.keys first", k, key)
		}
		values, err := c.values(ctx, w, o.UID)
		if err != nil {
			return none, err
		}
		_, had := values[key]
		values[key] = string(value)
		for _, d := range slices.Sorted(maps.Keys(s.Derived)) {
			if slices.Contains(s.Needs(d), key) && len(missing(s, d, values)) == 0 {
				if _, err := buildKey(s, d, values); err != nil {
					return none, refuse("SecretTooLarge", "with this value, the derived key %s would be over 64 KiB", d)
				}
			}
		}
		sealed := c.master.Seal(value, bound(o.UID, key))
		if _, err := w.Exec(ctx, `INSERT INTO secret_values (uid, key, master, value_key, value, short, updated_at) VALUES ($1, $2, $3, $4, $5, $6, now())
			ON CONFLICT (uid, key) DO UPDATE SET master = $3, value_key = $4, value = $5, short = $6, updated_at = now()`,
			o.UID, key, sealed.Master, sealed.Key, sealed.Value, len(value) < secret.MinLength); err != nil {
			return none, err
		}
		if err := w.secretsChanged(ctx, k.Project); err != nil {
			return none, err
		}
		what := "set"
		if had {
			what = "rotated"
		}
		return none, w.auditSecret(ctx, k, o.UID, "secret.set", key, map[string]any{"change": what})
	})
	return err
}

func (c *Control) secretStatus(ctx context.Context, o Stored) (*SecretStatus, error) {
	s := o.Object.Spec.(*spec.Secret)
	out := &SecretStatus{Keys: map[string]bool{}, UsedBy: []string{}}
	rows, err := c.db.Query(ctx, `SELECT key FROM secret_values WHERE uid = $1`, o.UID)
	if err != nil {
		return nil, err
	}
	set, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	var unset []string
	for _, k := range s.Keys {
		if out.Keys[k] = slices.Contains(set, k); !out.Keys[k] {
			unset = append(unset, k)
		}
	}
	condition := Condition{Type: "ValuesSet", Status: unset == nil}
	if unset != nil {
		condition.Reason = notSet("", unset)
	}
	out.Conditions = []Condition{condition}
	users, err := c.List(ctx, o.Object.Metadata.Project, "ModelEndpoint")
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if slices.Contains(u.Object.Refs(), o.Object.Key()) {
			out.UsedBy = append(out.UsedBy, u.Object.Key().String())
		}
	}
	return out, nil
}

// CheckSecret tries to build each derived key.
func (c *Control) CheckSecret(ctx context.Context, k spec.Key) ([]KeyCheck, error) {
	o, err := c.Get(ctx, k)
	if err != nil {
		return nil, err
	}
	s := o.Object.Spec.(*spec.Secret)
	values, err := c.values(ctx, c.db, o.UID)
	if err != nil {
		return nil, err
	}
	var all []KeyCheck
	for _, d := range slices.Sorted(maps.Keys(s.Derived)) {
		check := KeyCheck{Key: d}
		if m := missing(s, d, values); len(m) > 0 {
			check.Problem = notSet("", m)
		} else if _, err := buildKey(s, d, values); err != nil {
			check.Problem = "SecretTooLarge"
		}
		all = append(all, check)
	}
	return all, nil
}
