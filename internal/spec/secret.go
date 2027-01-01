package spec

import (
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"specter.dev/specter/internal/secret"
)

// Secret names sensitive values, which are stored apart from it, and builds
// new ones from them.
type Secret struct {
	Keys     []string          `json:"keys"`
	Values   map[string]string `json:"values,omitempty"`
	Derived  map[string]string `json:"derived,omitempty"`
	UsableBy []User            `json:"usableBy,omitempty"` // empty means any object in the project
}

// User is an object that may refer to a secret.
type User struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

type SecretRef struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

type Auth struct {
	SecretRef *SecretRef `json:"secretRef,omitempty"`
}

// Has reports whether a secretRef may name the key.
func (s *Secret) Has(key string) bool {
	_, derived := s.Derived[key]
	return derived || slices.Contains(s.Keys, key)
}

// Needs lists the stored keys behind a stored or derived key.
func (s *Secret) Needs(key string) []string {
	text, derived := s.Derived[key]
	if !derived {
		return []string{key}
	}
	t, err := secret.Parse(text)
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(t.Names(), func(n string) bool { return !slices.Contains(s.Keys, n) })
}

func (s *Secret) AllowsUser(k Key) bool {
	return len(s.UsableBy) == 0 || slices.Contains(s.UsableBy, User{k.Kind, k.Name})
}

func (v *validator) secret(s *Secret) {
	if len(s.Keys) == 0 {
		v.add("spec.keys", "Required", "list at least one key")
	}
	seen := map[string]bool{}
	name := func(field, n string) {
		if !secret.ValidName(n) {
			v.add(field, "InvalidName", "use letters, digits and underscores, not starting with a digit")
		}
		if seen[n] {
			v.add(field, "DuplicateName", "the name %s is used twice", n)
		}
		seen[n] = true
	}
	for i, k := range s.Keys {
		name(fmt.Sprintf("spec.keys[%d]", i), k)
	}
	for _, k := range sortedKeys(s.Values) {
		name("spec.values."+k, k)
	}
	for _, k := range sortedKeys(s.Derived) {
		field := "spec.derived." + k
		name(field, k)
		t, err := secret.Parse(s.Derived[k])
		if err != nil {
			v.add(field, "InvalidTemplate", "%v", err)
			continue
		}
		for _, n := range t.Names() {
			_, plain := s.Values[n]
			_, derived := s.Derived[n]
			switch {
			case plain || slices.Contains(s.Keys, n):
			case derived:
				v.add(field, "InvalidValue", "%s is itself derived; use the stored keys", n)
			default:
				v.add(field, "NotFound", "this secret has no key or value named %s", n)
			}
		}
	}
	for i, u := range s.UsableBy {
		field := fmt.Sprintf("spec.usableBy[%d]", i)
		v.required(field+".name", u.Name)
		switch {
		case u.Kind == "ModelEndpoint" || u.Kind == "ToolServer":
		case secretUsersLater[u.Kind]:
			v.add(field+".kind", "NotYetSupported", "%s cannot use secrets in this version", u.Kind)
		default:
			v.add(field+".kind", "InvalidValue", "%q is not a kind that uses secrets", u.Kind)
		}
	}
}

var secretUsersLater = map[string]bool{"Role": true, "Workspace": true, "PolicyHook": true, "EventSink": true}

// auth checks that an object may use the key it names.
func (v *validator) auth(field string, a *Auth) {
	if a.SecretRef == nil {
		v.add(field+".secretRef", "Required", "must be set")
		return
	}
	v.secretUse(field+".secretRef", *a.SecretRef)
}

func (v *validator) secretUse(field string, r SecretRef) {
	s, _ := v.ref(field+".name", "Secret", r.Name).(*Secret)
	if !v.required(field+".key", r.Key) || s == nil {
		return
	}
	if !s.Has(r.Key) {
		v.add(field+".key", "NotFound", "Secret %s has no stored or derived key named %s", r.Name, r.Key)
	}
	if !s.AllowsUser(v.o.Key()) {
		v.add(field, "NotAllowed", "Secret %s does not list this %s in usableBy", r.Name, v.o.Kind)
	}
}

// address checks a URL that Specter calls. A key must not cross a network in
// the clear.
func (v *validator) address(field, text string, withKey bool) {
	u, err := url.Parse(text)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		v.add(field, "InvalidValue", "must be an address such as https://api.example.com/v1")
		return
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		v.add(field, "InvalidValue", "must have no user, password, query or fragment")
	}
	ip := net.ParseIP(u.Hostname())
	if withKey && u.Scheme == "http" && u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
		v.add(field, "InvalidValue", "must use https, because a key is sent to it")
	}
}

// CheckUsers finds objects that a changed secret would leave without the key
// they use.
func CheckUsers(secret *Object, users []*Object) []Problem {
	v := &validator{o: secret}
	s, ok := secret.Spec.(*Secret)
	if !ok {
		return nil
	}
	for _, u := range users {
		uses := slices.DeleteFunc(u.SecretUses(), func(x SecretUse) bool { return x.Ref.Name != secret.Metadata.Name })
		if len(uses) == 0 || u.Metadata.Project != secret.Metadata.Project {
			continue
		}
		for _, x := range uses {
			if !s.Has(x.Ref.Key) {
				v.add("spec.keys", "StillReferenced", "the key %s is still used by %s", x.Ref.Key, u.Key())
			}
		}
		if !s.AllowsUser(u.Key()) {
			v.add("spec.usableBy", "NotAllowed", "%s uses this secret and is not listed", u.Key())
		}
	}
	return v.problems
}

var (
	userInfo   = regexp.MustCompile(`://[^/\s{}@]+:[^/\s{}@]+@`)
	expression = regexp.MustCompile(`\{\{.*?\}\}`)
	longWord   = regexp.MustCompile(`[A-Za-z0-9]{20,}`)
)

// Warnings points out what is allowed but probably a mistake.
func (o *Object) Warnings() []Problem {
	v := &validator{o: o}
	if t, ok := o.Spec.(*Team); ok {
		v.unsupervised(t)
	}
	s, ok := o.Spec.(*Secret)
	if !ok {
		return v.problems
	}
	for _, k := range sortedKeys(s.Derived) {
		bad := userInfo.MatchString(s.Derived[k])
		for _, w := range longWord.FindAllString(expression.ReplaceAllString(s.Derived[k], " "), -1) {
			bad = bad || strings.ContainsAny(w, "0123456789") && strings.Trim(w, "0123456789") != ""
		}
		if bad {
			v.add("spec.derived."+k, "Credential", "this text looks like a credential, and everyone who can read the spec sees it; store it in keys")
		}
	}
	return v.problems
}
