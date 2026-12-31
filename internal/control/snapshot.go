package control

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/gowebpki/jcs"
	"specter.dev/specter/internal/spec"
)

// Pin names one exact revision of a definition.
type Pin struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	UID      string `json:"uid"`
	Revision int64  `json:"revision"`
}

// Snapshot is everything a run is pinned to, named by its hash.
type Snapshot struct {
	Hash string
	Pins []Pin
}

// takeSnapshot pins a team and all that it refers to, at current revisions.
func (w *write) takeSnapshot(ctx context.Context, team spec.Key) (Snapshot, error) {
	seen := map[spec.Key]bool{}
	var s Snapshot
	for queue := []spec.Key{team}; len(queue) > 0; queue = queue[1:] {
		k := queue[0]
		if seen[k] {
			continue
		}
		seen[k] = true
		o, err := get(ctx, w, k)
		if err != nil {
			return s, err
		}
		s.Pins = append(s.Pins, Pin{k.Kind, k.Name, o.UID, o.Revision})
		for _, r := range o.Object.Refs() {
			if r.Kind != "Secret" { // read when used, so that changes reach a run
				queue = append(queue, r)
			}
		}
	}
	slices.SortFunc(s.Pins, func(a, b Pin) int { return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Name, b.Name)) })
	b, err := json.Marshal(s.Pins)
	if err != nil {
		return s, err
	}
	if b, err = jcs.Transform(b); err != nil {
		return s, err
	}
	sum := sha256.Sum256(b)
	s.Hash = "sha256:" + hex.EncodeToString(sum[:])
	_, err = w.Exec(ctx, `INSERT INTO snapshots (hash, body) VALUES ($1, $2) ON CONFLICT DO NOTHING`, s.Hash, string(b))
	return s, err
}

// pinned holds the definitions of a snapshot.
type pinned map[string]any // "Kind name" to spec, and "Pin Kind name" to Pin

func loadSnapshot(ctx context.Context, q queryer, hash string) (pinned, error) {
	var body string
	if err := q.QueryRow(ctx, `SELECT body FROM snapshots WHERE hash = $1`, hash).Scan(&body); err != nil {
		return nil, err
	}
	var pins []Pin
	if err := json.Unmarshal([]byte(body), &pins); err != nil {
		return nil, err
	}
	p := pinned{}
	for _, pin := range pins {
		var b []byte
		if err := q.QueryRow(ctx, `SELECT spec FROM object_revisions WHERE uid = $1 AND revision = $2`, pin.UID, pin.Revision).Scan(&b); err != nil {
			return nil, err
		}
		s, err := spec.DecodeSpec(pin.Kind, b)
		if err != nil {
			return nil, err
		}
		p[pin.Kind+" "+pin.Name] = s
		p["Pin "+pin.Kind+" "+pin.Name] = pin
	}
	return p, nil
}

func pin[T any](p pinned, kind, name string) (T, error) {
	v, ok := p[kind+" "+name].(*T)
	if !ok {
		var none T
		return none, fmt.Errorf("the snapshot has no %s %s", kind, name)
	}
	return *v, nil
}

// secretRefs lists the keys that a run uses.
func (p pinned) secretRefs() (all []spec.SecretRef) {
	for _, name := range slices.Sorted(maps.Keys(p)) {
		for _, u := range spec.SecretUses(p[name]) {
			all = append(all, u.Ref)
		}
	}
	return all
}

// Server is a tool server that an agent may use, as its run is pinned to it.
type Server struct {
	Pin        Pin
	Spec       spec.ToolServer
	ProfilePin Pin                  // of a local server
	Profile    *spec.SandboxProfile // of a local server
}

func (p pinned) server(name string) (s Server, err error) {
	if s.Spec, err = pin[spec.ToolServer](p, "ToolServer", name); err != nil {
		return s, err
	}
	s.Pin = p["Pin ToolServer "+name].(Pin)
	if l := s.Spec.Local; l != nil {
		profile, err := pin[spec.SandboxProfile](p, "SandboxProfile", l.ProfileRef)
		if err != nil {
			return s, err
		}
		s.Profile, s.ProfilePin = &profile, p["Pin SandboxProfile "+l.ProfileRef].(Pin)
	}
	return s, nil
}

// team is the one team that a run is pinned to.
func (p pinned) team() spec.Team {
	for _, v := range p {
		if t, ok := v.(*spec.Team); ok {
			return *t
		}
	}
	return spec.Team{}
}

func (p pinned) teamName() string {
	for k, v := range p {
		if _, ok := v.(*spec.Team); ok {
			return strings.TrimPrefix(k, "Team ")
		}
	}
	return ""
}

func (p pinned) role(member string) (spec.Role, error) {
	for _, m := range p.team().Members {
		if m.Name == member {
			return pin[spec.Role](p, "Role", m.RoleRef)
		}
	}
	return spec.Role{}, fmt.Errorf("the snapshot has no member %s", member)
}

// describe gives a member's description from its role.
func (p pinned) describe(member string) string {
	role, _ := p.role(member) // it was checked when the team was applied
	return role.Description
}
