package control

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"specter.dev/specter/internal/policy"
	"specter.dev/specter/internal/spec"
)

// target is what an address stands for: an agent, a member or a group.
type target struct {
	name    string // without the run
	members []string
	idx     int // of one agent, or -1
}

func agentName(member string, idx int) string { return fmt.Sprintf("%s-%d", member, idx) }

// findTarget reads an address, which may start with the run's name.
func findTarget(team *spec.Team, run, to string) (target, bool) {
	to = strings.TrimPrefix(to, run+"/")
	for _, g := range team.Groups {
		if g.Name == to {
			return target{to, g.Members, -1}, true
		}
	}
	for _, m := range team.Members {
		if m.Name == to {
			return target{to, []string{to}, -1}, true
		}
	}
	for _, m := range team.Members {
		for i := range m.Count.Initial {
			if agentName(m.Name, i) == to {
				return target{to, []string{m.Name}, i}, true
			}
		}
	}
	return target{}, false
}

// hasOthers reports whether an address stands for anyone but the sender.
func hasOthers(team *spec.Team, member string, idx int, to target) bool {
	if to.idx >= 0 {
		return to.members[0] != member || to.idx != idx
	}
	for _, name := range to.members {
		for _, m := range team.Members {
			if m.Name == name && (name != member || m.Count.Initial > 1) {
				return true
			}
		}
	}
	return false
}

// mayReach is the one check behind sending, contacts and can-send.
func mayReach(team *spec.Team, member string, idx int, to target, kind, typ string) policy.Decision {
	if !hasOthers(team, member, idx, to) {
		return policy.Decision{Rule: "there is nobody else at that address", Index: -1}
	}
	return policy.All(team, member, to.members, kind, typ)
}

type ContactList struct {
	Contacts []Contact `json:"contacts"`
	More     bool      `json:"more,omitempty"` // some were left out
}

type Contact struct {
	Address     string           `json:"address"`
	Description string           `json:"description"`
	Allowed     []policy.Allowed `json:"allowed"`
	Agents      []ContactAgent   `json:"agents,omitempty"`
}

type ContactAgent struct {
	Address string `json:"address"`
	State   string `json:"state"`   // idle, working, paused or failed
	Waiting int    `json:"waiting"` // unread messages
}

// agentLine is what contacts show about an agent.
type agentLine struct {
	member  string
	idx     int
	state   string
	waiting int
}

const maxContacts = 100

// contactList lists what an agent may message. Whatever it may not message is
// left out, also when the query matches it.
func contactList(team *spec.Team, member string, idx int, agents []agentLine, describe func(member string) string, query string) ContactList {
	query = strings.ToLower(strings.TrimSpace(query))
	l := ContactList{Contacts: []Contact{}}
	n := 0
	add := func(c Contact) {
		text := c.Address + "\n" + c.Description
		for _, a := range c.Agents {
			text += "\n" + a.Address
		}
		if !strings.Contains(strings.ToLower(text), query) {
			return
		}
		if n >= maxContacts {
			l.More = true
			return
		}
		n++
		if room := maxContacts - n; len(c.Agents) > room {
			c.Agents, l.More = c.Agents[:room], true
		}
		n += len(c.Agents)
		l.Contacts = append(l.Contacts, c)
	}
	for _, m := range team.Members {
		to := target{m.Name, []string{m.Name}, -1}
		allowed := policy.Permitted(team, member, to.members)
		if allowed == nil || !hasOthers(team, member, idx, to) {
			continue
		}
		c := Contact{Address: m.Name, Description: describe(m.Name), Allowed: allowed}
		for _, a := range agents {
			if a.member == m.Name && (a.member != member || a.idx != idx) {
				c.Agents = append(c.Agents, ContactAgent{agentName(a.member, a.idx), a.state, a.waiting})
			}
		}
		add(c)
	}
	for _, g := range team.Groups {
		allowed := policy.Permitted(team, member, g.Members)
		if allowed == nil || !hasOthers(team, member, idx, target{g.Name, g.Members, -1}) {
			continue
		}
		add(Contact{Address: g.Name, Description: "One of: " + strings.Join(g.Members, ", "), Allowed: allowed})
	}
	return l
}

// Contacts lists whom an agent may message now.
func (c *Control) Contacts(ctx context.Context, agent, query string) (l ContactList, err error) {
	err = pgx.BeginTxFunc(ctx, c.db, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		var runUID, member, snapshot string
		var idx int
		err := tx.QueryRow(ctx, `SELECT a.run_uid, a.member, a.idx, r.snapshot FROM agents a JOIN runs r ON r.uid = a.run_uid WHERE a.uid = $1`, agent).
			Scan(&runUID, &member, &idx, &snapshot)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such agent")
		}
		if err != nil {
			return err
		}
		p, err := loadSnapshot(ctx, tx, snapshot)
		if err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT a.member, a.idx, CASE WHEN a.state = 'Failed' THEN 'failed' WHEN a.state = 'Paused' THEN 'paused'
				WHEN `+busy+` THEN 'working' ELSE 'idle' END, (SELECT count(*) FROM inbox i WHERE i.to_agent = a.uid AND i.state = 'accepted')
			FROM agents a WHERE a.run_uid = $1 ORDER BY a.member, a.idx`, runUID)
		if err != nil {
			return err
		}
		agents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (a agentLine, err error) {
			err = row.Scan(&a.member, &a.idx, &a.state, &a.waiting)
			return a, err
		})
		if err != nil {
			return err
		}
		team := p.team()
		l = contactList(&team, member, idx, agents, p.describe, query)
		return nil
	})
	return l, err
}

// CanSend says whether an agent may send a message, and by which rule. The
// sender may also be given as a member, which stands for its first agent.
func (c *Control) CanSend(ctx context.Context, run spec.Key, from, to, kind, typ string) (policy.Decision, error) {
	var none policy.Decision
	s, err := c.Get(ctx, run)
	if err != nil {
		return none, err
	}
	r, ok := s.Status.(*RunStatus)
	if !ok {
		return none, refuse("InvalidRequest", "%s is not a run", run)
	}
	p, err := loadSnapshot(ctx, c.db, r.Snapshot)
	if err != nil {
		return none, err
	}
	team := p.team()
	sender, ok := findTarget(&team, run.Name, from)
	if !ok || len(sender.members) != 1 {
		return none, refuse("NotFound", "there is no agent %s in %s", from, run.Name)
	}
	target, ok := findTarget(&team, run.Name, to)
	if !ok {
		return none, refuse("UnknownRecipient", "%s has no agent, member or group named %s", run.Name, to)
	}
	return mayReach(&team, sender.members[0], max(sender.idx, 0), target, kind, typ), nil
}
