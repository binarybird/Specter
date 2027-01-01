package control

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter/internal/audit"
	"specter/internal/db/dbtest"
	"specter/internal/spec"
)

const ordersDB = `apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: orders-db}
spec:
  keys: [user, password]
  values: {host: db.internal}
  derived:
    url: "postgres://{{user | urlencode}}:{{password | urlencode}}@{{host}}/orders"
    basicAuth: "Basic {{concat(user, ':', password) | base64}}"
    config: '{"user": {{user | json}}, "password": {{password | json}}}'
`

var orders = spec.Key{Project: "default", Kind: "Secret", Name: "orders-db"}

func opened(t *testing.T) (*Control, *pgxpool.Pool) {
	t.Helper()
	c, pool := setup(t)
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	return c, pool
}

func setSecret(t *testing.T, c *Control, key, value string) {
	t.Helper()
	if err := c.SetSecret(ctx, by(fmt.Sprintf("set-%s-%x", key, sha256.Sum256([]byte("test"+value)))), orders, key, []byte(value), false); err != nil {
		t.Fatal(err)
	}
}

func entriesOf(t *testing.T, pool *pgxpool.Pool, action string) []audit.Entry {
	t.Helper()
	es, err := audit.List(ctx, pool, audit.Filter{Stream: "default", Action: action})
	if err != nil {
		t.Fatal(err)
	}
	return es
}

func TestStartWithoutMaster(t *testing.T) {
	c, pool := opened(t)
	file := filepath.Join(c.data, "master-key")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if err := New(pool, c.data).Open(ctx); err != nil { // nothing was encrypted with it
		t.Fatal(err)
	}
	c = New(pool, c.data)
	if err := c.Open(ctx); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSecret(ctx, by("1"), orders, "password", []byte("long enough"), false); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(file)
	for _, other := range []string{"", strings.Repeat("ab", 32) + "\n"} {
		os.Remove(file)
		if other != "" {
			os.WriteFile(file, []byte(other), 0o600)
		}
		if err := New(pool, c.data).Open(ctx); err == nil || !strings.Contains(err.Error(), file) {
			t.Errorf("with %q: %v", other, err)
		}
		if now, _ := os.ReadFile(file); string(now) != other {
			t.Error("the file was made or changed")
		}
	}
	os.WriteFile(file, b, 0o600)
	if err := New(pool, c.data).Open(ctx); err != nil {
		t.Error(err)
	}
}

func TestSetSecret(t *testing.T) {
	c, pool := opened(t)
	setSecret(t, c, "password", "first value") // creates the secret
	if err := c.SetSecret(ctx, by("other"), orders, "user", []byte("somebody"), false); Code(err) != "NotFound" || !strings.Contains(err.Error(), "spec.keys") {
		t.Errorf("a key that is not declared: %v", err)
	}
	if _, err := c.Apply(ctx, by("apply"), decode(t, ordersDB), ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	s, err := c.Get(ctx, orders)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Status.(*SecretStatus); got.Keys["user"] || !got.Keys["password"] || got.Conditions[0] != (Condition{Type: "ValuesSet", Reason: "SecretNotSet: user"}) {
		t.Errorf("%+v", got)
	}
	checks, err := c.CheckSecret(ctx, orders)
	want := []KeyCheck{{Key: "basicAuth", Problem: "SecretNotSet: user"}, {Key: "config", Problem: "SecretNotSet: user"}, {Key: "url", Problem: "SecretNotSet: user"}}
	if err != nil || !slices.Equal(checks, want) {
		t.Errorf("%v %v", checks, err)
	}
	setSecret(t, c, "user", "somebody")
	setSecret(t, c, "password", "second value")
	if checks, err := c.CheckSecret(ctx, orders); err != nil || slices.ContainsFunc(checks, func(k KeyCheck) bool { return k.Problem != "" }) {
		t.Errorf("%v %v", checks, err)
	}
	var got []string
	for _, e := range entriesOf(t, pool, "secret.set") {
		got = append(got, fmt.Sprint(e.Target.Name, " ", e.Details["key"], " ", e.Details["change"]))
	}
	if !slices.Equal(got, []string{"orders-db password set", "orders-db user set", "orders-db password rotated"}) {
		t.Error(got)
	}
	repair := dbtest.BreakAudit(t, pool)
	if err := c.SetSecret(ctx, by("unaudited"), orders, "user", []byte("someone else"), false); Code(err) != "AuditUnavailable" {
		t.Error(err)
	}
	repair()
	if v, err := c.openKey(ctx, pool, orders, "user", spec.Key{}); err != nil || v.Value() != "somebody" {
		t.Errorf("%v %v", v.Value(), err)
	}
}

func TestSetSecretProblems(t *testing.T) {
	c, _ := opened(t)
	if _, err := c.Apply(ctx, by("apply"), decode(t, strings.Replace(ordersDB, "config: '", "config: '{{password | urlencode}}", 1)), ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	setSecret(t, c, "user", "somebody")
	for name, tt := range map[string]struct{ value, code string }{
		"empty": {"", "InvalidRequest"}, "NUL": {"abcdefgh\x00", "InvalidRequest"}, "not UTF-8": {"abcdefgh\xff", "InvalidRequest"},
		"too large": {strings.Repeat("a", 64<<10+1), "InvalidRequest"}, "short": {"1234567", "SecretTooShort"}, "large when derived": {strings.Repeat("@", 30<<10), "SecretTooLarge"},
	} {
		if err := c.SetSecret(ctx, by(name), orders, "password", []byte(tt.value), false); Code(err) != tt.code || tt.value != "" && strings.Contains(err.Error(), tt.value) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := c.SetSecret(ctx, by("allowed"), orders, "password", []byte("1234567"), true); err != nil {
		t.Error(err)
	}
	if err := c.SetSecret(ctx, by("name"), orders, "a-b", []byte("long enough"), false); Code(err) != "InvalidRequest" {
		t.Error(err)
	}
}

// forms of a value that would give it away.
func forms(value string) []string {
	sum := sha256.Sum256([]byte(value))
	return []string{value, hex.EncodeToString(sum[:]), base64.StdEncoding.EncodeToString([]byte(value))}
}

func TestSecretNowhere(t *testing.T) {
	c, pool := opened(t)
	var log bytes.Buffer
	c.Log = slog.New(slog.NewTextHandler(&log, nil))
	c.Apply(ctx, by("apply"), decode(t, ordersDB), ApplyOptions{})
	value := `p@s:s/w"rd-1`
	setSecret(t, c, "password", value)
	setSecret(t, c, "password", value+"2")
	setSecret(t, c, "password", value) // the same request again
	c.SetSecret(ctx, by("bad"), orders, "nope", []byte(value), false)
	c.CheckSecret(ctx, orders)
	for _, f := range append(forms(value), forms(value+"2")...) {
		if found := dbtest.Holding(t, pool, f); found != nil || strings.Contains(log.String(), f) {
			t.Errorf("%s is in %v or the log", f, found)
		}
	}
	if found := dbtest.Holding(t, pool, "basicAuth"); found == nil {
		t.Error("the search finds nothing")
	}
}

func TestRemovedKeyLosesValue(t *testing.T) {
	c, pool := opened(t)
	c.Apply(ctx, by("1"), decode(t, "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: orders-db}\nspec: {keys: [a, b, c]}"), ApplyOptions{})
	for _, k := range []string{"a", "b", "c"} {
		setSecret(t, c, k, "long enough "+k)
	}
	apply := func(n, keys string) {
		if _, err := c.Apply(ctx, by(n), decode(t, "apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: orders-db}\nspec: {keys: "+keys+"}"), ApplyOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	apply("2", "[c]")
	apply("3", "[a, b, c]")
	s, _ := c.Get(ctx, orders)
	if got := s.Status.(*SecretStatus); got.Keys["a"] || got.Keys["b"] || !got.Keys["c"] {
		t.Errorf("%+v", got)
	}
	if err := c.Delete(ctx, by("4"), orders, false); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, e := range entriesOf(t, pool, "secret.deleted") {
		keys = append(keys, fmt.Sprint(e.Details["key"]))
	}
	if !slices.Equal(keys, []string{"a", "b", "c"}) {
		t.Error(keys)
	}
	var left int
	if pool.QueryRow(ctx, `SELECT count(*) FROM secret_values`).Scan(&left); left != 0 {
		t.Error(left, "values are left")
	}
}
