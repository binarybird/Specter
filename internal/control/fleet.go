package control

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"specter/api"
	"specter/internal/spec"
)

// MaxPage is how many runs or agents a page may hold.
const MaxPage = 500

// FleetFilter narrows down a list of the runs or agents of all projects.
type FleetFilter struct {
	Project, Run, Phase, State string
	Word                       string   // in the name of a run or its team
	After                      string   // where the page before ended
	Limit                      int      // 100 if 0
	UIDs                       []string // if not nil, exactly these runs, on one page
}

func (f FleetFilter) limit() int {
	if f.Limit == 0 {
		return 100
	}
	return min(f.Limit, MaxPage)
}

// A cursor is opaque to callers. It holds what the list is ordered by.
func cursor(last any) string {
	b, _ := json.Marshal(last)
	return base64.RawURLEncoding.EncodeToString(b)
}

func uncursor(after string, into any) error {
	b, err := base64.RawURLEncoding.DecodeString(after)
	if err != nil || json.Unmarshal(b, into) != nil {
		return refuse("InvalidRequest", "after must be the next of the page before")
	}
	return nil
}

type runPlace struct {
	At  time.Time
	UID uuid.UUID
}

type agentPlace struct {
	Project, Run, Member string
	Index                int
}

// agentState is an agent's state as people see it.
const agentState = `CASE WHEN a.state = 'Active' AND NOT ` + busy + ` THEN 'Idle' ELSE a.state END`

// agentMessage explains its reason.
const agentMessage = `CASE WHEN a.state = 'Active' OR a.state IN ('Paused', 'Failed') AND a.reason NOT IN ('RunPaused', 'PausedByOperator') THEN a.message ELSE '' END`

// Runs lists runs, newest first, and says where the next page begins.
func (c *Control) Runs(ctx context.Context, f FleetFilter) (all []api.RunSummary, next string, err error) {
	var from *runPlace
	if f.After != "" {
		if err := uncursor(f.After, &from); err != nil {
			return nil, "", err
		}
	}
	var at *time.Time
	var uid *uuid.UUID
	if from != nil {
		at, uid = &from.At, &from.UID
	}
	limit := f.limit()
	if f.UIDs != nil {
		limit = len(f.UIDs)
	}
	rows, err := c.db.Query(ctx, `SELECT p.*, l.tokens, l.cached, l.turns, l.ms, t.total, t.ended, t.failed, t.blocked, g.total, g.active, g.paused, g.failed
		FROM (SELECT r.uid, o.project, o.name, coalesce(v.spec->>'teamRef', '') AS team, r.phase, r.reason, r.paused, r.interactive, r.created_at, r.ended_at, r.budget
			FROM runs r JOIN objects o USING (uid) JOIN object_revisions v ON v.uid = o.uid AND v.revision = o.revision
			WHERE $1 IN ('', o.project) AND $2 IN ('', r.phase) AND ($3 = '' OR strpos(lower(o.name), lower($3)) > 0 OR strpos(lower(v.spec->>'teamRef'), lower($3)) > 0)
				AND ($4::uuid[] IS NULL OR r.uid = ANY($4)) AND ($5::timestamptz IS NULL OR (r.created_at, r.uid) < ($5, $6::uuid))
			ORDER BY r.created_at DESC, r.uid DESC LIMIT $7) p,
		LATERAL (SELECT coalesce(sum(tokens), 0)::bigint AS tokens, coalesce(sum(cached_tokens), 0)::bigint AS cached, coalesce(sum(turns), 0)::bigint AS turns,
			coalesce(sum(active_ms), 0)::bigint AS ms FROM ledger WHERE run_uid = p.uid) l,
		LATERAL (SELECT count(*) AS total, count(*) FILTER (WHERE phase IN ('Succeeded', 'Failed', 'Cancelled')) AS ended, count(*) FILTER (WHERE phase = 'Failed') AS failed,
			count(*) FILTER (WHERE phase = 'Blocked') AS blocked FROM tasks WHERE run_uid = p.uid) t,
		LATERAL (SELECT count(*) AS total, count(*) FILTER (WHERE s.state IN ('Active', 'Pending')) AS active, count(*) FILTER (WHERE s.state = 'Paused') AS paused,
			count(*) FILTER (WHERE s.state = 'Failed') AS failed FROM (SELECT `+agentState+` AS state FROM agents a WHERE a.run_uid = p.uid) s) g
		ORDER BY p.created_at DESC, p.uid DESC`, f.Project, f.Phase, f.Word, f.UIDs, at, uid, limit+1)
	if err != nil {
		return nil, "", err
	}
	all, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (r api.RunSummary, err error) {
		var ms int64
		err = row.Scan(&r.UID, &r.Project, &r.Name, &r.Team, &r.Phase, &r.Reason, &r.Paused, &r.Interactive, &r.CreatedAt, &r.EndedAt, &r.Budget,
			&r.Used.Tokens, &r.Used.CachedTokens, &r.Used.Turns, &ms, &r.Tasks.Total, &r.Tasks.Ended, &r.Tasks.Failed, &r.Tasks.Blocked,
			&r.Agents.Total, &r.Agents.Active, &r.Agents.Paused, &r.Agents.Failed)
		r.Used.ActiveTime = spec.Duration(time.Duration(ms) * time.Millisecond)
		return r, err
	})
	if err == nil && len(all) > limit {
		all = all[:limit]
		last := all[limit-1]
		next = cursor(runPlace{last.CreatedAt, uuid.MustParse(last.UID)})
	}
	return all, next, err
}

// Agents lists the agents of all runs by project, run and name, and says where
// the next page begins.
func (c *Control) Agents(ctx context.Context, f FleetFilter) (all []api.AgentSummary, next string, err error) {
	var from agentPlace
	if f.After != "" {
		if err := uncursor(f.After, &from); err != nil {
			return nil, "", err
		}
	}
	limit := f.limit()
	rows, err := c.db.Query(ctx, `SELECT *, (SELECT t.name FROM conversations v JOIN tasks t ON t.uid = v.task_uid WHERE v.agent_uid = s.uid AND v.open ORDER BY v.created_at DESC LIMIT 1) AS task
		FROM (SELECT a.uid, o.project, o.name, a.member, a.idx, `+agentState+` AS state, a.reason, `+agentMessage+`, a.state = 'Active' AND `+waiting+`
			FROM agents a JOIN objects o ON o.uid = a.run_uid
			WHERE $1 IN ('', o.project) AND $2 IN ('', o.name) AND ($4 = '' OR (o.project, o.name, a.member, a.idx) > ($4, $5, $6, $7))) s
		WHERE $3 IN ('', s.state) ORDER BY s.project, s.name, s.member, s.idx LIMIT $8`, f.Project, f.Run, f.State, from.Project, from.Run, from.Member, from.Index, limit+1)
	if err != nil {
		return nil, "", err
	}
	var places []agentPlace
	all, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (a api.AgentSummary, err error) {
		var uid string
		var task *string
		var p agentPlace
		err = row.Scan(&uid, &p.Project, &p.Run, &p.Member, &p.Index, &a.State, &a.Reason, &a.Message, &a.Waiting, &task)
		a.Project, a.Run, a.Address = p.Project, p.Run, address(p.Run, p.Member, p.Index)
		if task != nil {
			a.Task = *task
		}
		places = append(places, p)
		return a, err
	})
	if err == nil && len(all) > limit {
		all, next = all[:limit], cursor(places[limit-1])
	}
	return all, next, err
}

// Projects lists all projects by name.
func (c *Control) Projects(ctx context.Context) ([]api.ProjectSummary, error) {
	rows, err := c.db.Query(ctx, `SELECT p.project, coalesce(r.phases, '{}'), coalesce(g.active, 0), coalesce(l.tokens, 0), coalesce(l.cached, 0), coalesce(l.turns, 0), coalesce(l.ms, 0)
		FROM (SELECT DISTINCT project FROM objects) p
		LEFT JOIN (SELECT project, jsonb_object_agg(phase, n) AS phases FROM (SELECT o.project, r.phase, count(*) AS n FROM runs r JOIN objects o USING (uid) GROUP BY 1, 2) c GROUP BY 1) r USING (project)
		LEFT JOIN (SELECT o.project, count(*) FILTER (WHERE `+agentState+` IN ('Active', 'Pending')) AS active FROM agents a JOIN objects o ON o.uid = a.run_uid GROUP BY 1) g USING (project)
		LEFT JOIN (SELECT project, sum(tokens)::bigint AS tokens, sum(cached_tokens)::bigint AS cached, sum(turns)::bigint AS turns, sum(active_ms)::bigint AS ms FROM ledger GROUP BY 1) l USING (project)
		ORDER BY p.project`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (p api.ProjectSummary, err error) {
		var ms int64
		err = row.Scan(&p.Name, &p.Runs, &p.ActiveAgents, &p.Used.Tokens, &p.Used.CachedTokens, &p.Used.Turns, &ms)
		p.Used.ActiveTime = spec.Duration(time.Duration(ms) * time.Millisecond)
		return p, err
	})
}
