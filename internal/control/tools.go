package control

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/blob"
	"specter.dev/specter/internal/mcp"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// Definition is a tool as a conversation sees it. Hash tells whether the server
// still says the same.
type Definition struct {
	mcp.Definition
	Hash string `json:"hash"`
}

// serverOf returns a tool server that an agent's role may use.
func (w *write) serverOf(ctx context.Context, run Run, ref AgentRef, name string) (Server, error) {
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return Server{}, err
	}
	var member string
	if err := w.QueryRow(ctx, `SELECT member FROM agents WHERE uid = $1`, ref.UID).Scan(&member); err != nil {
		return Server{}, err
	}
	role, err := p.role(member)
	if err != nil {
		return Server{}, err
	}
	if !slices.ContainsFunc(role.Tools, func(u spec.UseTools) bool { return u.ServerRef == name }) {
		return Server{}, refuse("ToolNotAllowed", "the role does not use the tool server %s", name)
	}
	return p.server(name)
}

// ToolDefinitions returns the tools of each server as a conversation sees them.
// They stay as they were when it began, or when its servers were first asked.
// A server that nobody has asked yet is absent.
func (c *Control) ToolDefinitions(ctx context.Context, ref AgentRef, conversation string) (map[string][]Definition, error) {
	out := map[string][]Definition{}
	err := c.inConversation(ctx, ref, conversation, func(w *write, run Run, _ talk) error {
		p, err := loadSnapshot(ctx, w, run.Snapshot)
		if err != nil {
			return err
		}
		var member string
		if err := w.QueryRow(ctx, `SELECT member FROM agents WHERE uid = $1`, ref.UID).Scan(&member); err != nil {
			return err
		}
		role, err := p.role(member)
		if err != nil {
			return err
		}
		for _, u := range role.Tools {
			s, err := p.server(u.ServerRef)
			if err != nil {
				return err
			}
			rows, err := w.Query(ctx, `SELECT DISTINCT ON (name) name, description, schema, hash
				FROM tool_definitions, unnest(earlier || accepted_at) AS accepted (at)
				WHERE server_uid = $1 AND revision = $2 AND accepted.at <= greatest(
					(SELECT created_at FROM conversations WHERE uid = $3),
					(SELECT min(seen_at) FROM tool_definitions WHERE server_uid = $1 AND revision = $2))
				ORDER BY name, accepted.at DESC, hash`, s.Pin.UID, s.Pin.Revision, conversation)
			if err != nil {
				return err
			}
			all, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (d Definition, err error) {
				return d, row.Scan(&d.Name, &d.Description, &d.Schema, &d.Hash)
			})
			if err != nil {
				return err
			}
			if len(all) > 0 {
				out[u.ServerRef] = all
			}
		}
		return nil
	})
	return out, err
}

// SawTools records what a server says about its tools. A tool that is new is
// accepted. One that says something else than before waits for a person, unless
// the server is not pinned. Those that wait are returned.
func (c *Control) SawTools(ctx context.Context, ref AgentRef, server string, all []mcp.Definition) (changed []string, err error) {
	err = c.asAgent(ctx, ref, func(w *write, run Run) error {
		changed = nil
		s, err := w.serverOf(ctx, run, ref, server)
		if err != nil {
			return err
		}
		// Other runs may see the same server at the same time.
		if _, err := w.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('tools:' || $1, $2))`, s.Pin.UID, s.Pin.Revision); err != nil {
			return err
		}
		var at time.Time // one for all, so that they count as seen together
		if err := w.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
			return err
		}
		known, err := w.scrub(ctx, run.Project)
		if err != nil {
			return err
		}
		for _, d := range all {
			if _, found := known.Find(d.Name); found { // calls would show it
				continue
			}
			hash := d.Hash()
			description, _ := known.Text(d.Description)
			schema, _, err := known.JSON(d.Schema)
			if err != nil {
				return err
			}
			var accepted bool
			if err := w.QueryRow(ctx, `INSERT INTO tool_definitions (server_uid, revision, name, hash, description, schema, seen_at, accepted_at)
				SELECT $1::uuid, $2::bigint, $3::text, $4::text, $5::text, $6::jsonb, $8::timestamptz, CASE WHEN $7 OR NOT EXISTS
					(SELECT FROM tool_definitions WHERE server_uid = $1 AND revision = $2 AND name = $3) THEN $8 END
				ON CONFLICT (server_uid, revision, name, hash) DO UPDATE SET earlier = CASE
					WHEN tool_definitions.accepted_at < (SELECT max(accepted_at) FROM tool_definitions WHERE server_uid = $1 AND revision = $2 AND name = $3)
					THEN tool_definitions.earlier || tool_definitions.accepted_at ELSE tool_definitions.earlier END, accepted_at = CASE
					WHEN tool_definitions.accepted_at IS NULL AND NOT $7 THEN NULL
					WHEN tool_definitions.accepted_at = (SELECT max(accepted_at) FROM tool_definitions WHERE server_uid = $1 AND revision = $2 AND name = $3) THEN tool_definitions.accepted_at
					ELSE $8 END, seen_at = CASE WHEN tool_definitions.accepted_at IS NULL THEN $8 ELSE tool_definitions.seen_at END
				RETURNING accepted_at IS NOT NULL`, s.Pin.UID, s.Pin.Revision, d.Name, hash, description, schema, !s.Spec.Pinned(), at).Scan(&accepted); err != nil {
				return err
			}
			if !accepted {
				changed = append(changed, d.Name)
			} else if _, err := w.Exec(ctx, `DELETE FROM tool_definitions WHERE server_uid = $1 AND revision = $2 AND name = $3 AND accepted_at IS NULL`, s.Pin.UID, s.Pin.Revision, d.Name); err != nil {
				return err // the server has taken the change back
			}
		}
		return nil
	})
	return changed, err
}

// PinImage remembers which image a profile's revision means. The first digest
// wins, and is returned. An empty one only asks.
func (c *Control) PinImage(ctx context.Context, ref AgentRef, server, digest string) (string, error) {
	err := c.asAgent(ctx, ref, func(w *write, run Run) error {
		s, err := w.serverOf(ctx, run, ref, server)
		if err != nil {
			return err
		}
		if s.Profile == nil {
			return refuse("InvalidRequest", "%s has no image", server)
		}
		digest, err = pinImage(ctx, w, s, digest)
		return err
	})
	return digest, err
}

func pinImage(ctx context.Context, q interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}, s Server, digest string) (string, error) {
	if digest != "" {
		if _, err := q.Exec(ctx, `INSERT INTO image_digests VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, s.ProfilePin.UID, s.ProfilePin.Revision, digest); err != nil {
			return "", err
		}
	}
	err := q.QueryRow(ctx, `SELECT digest FROM image_digests WHERE profile_uid = $1 AND revision = $2`, s.ProfilePin.UID, s.ProfilePin.Revision).Scan(&digest)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return digest, err
}

const (
	maxAttempts  = 3       // of one call that may be repeated
	keptArgument = 4 << 10 // of the arguments in an audit entry
)

// Started says whether a call may be made now.
type Started struct {
	Before   bool // an earlier attempt has no result, so it may have taken effect
	Attempts int
	Go       bool // the call may be made; otherwise its outcome is unknown
	Used     bool // the conversation has called this server before
}

// Finish is how a call ended.
type Finish struct {
	Outcome   string // succeeded, failed or unknown
	Code      string // why it did not succeed
	Artifacts []string
}

func hashOf(text string) string {
	sum := sha256.Sum256([]byte(text))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func (w *write) toolEntry(run Run, t talk, action, outcome, callID, server, tool, effect string) audit.Entry {
	e := run.entry(action, outcome)
	e.Target = audit.Target{Kind: "ToolCall", ID: t.uid + "/" + callID, Name: spec.ToolName(server, tool)}
	e.Context.Task, e.Context.ToolCall = t.task.UID, callID
	e.Details = map[string]any{"server": server, "effect": effect}
	return e
}

// StartTool records that a call is about to leave Specter. If that cannot be
// recorded, the call must not be made.
func (c *Control) StartTool(ctx context.Context, ref AgentRef, conversation string, call model.ToolCall, server, tool string) (Started, error) {
	var out Started
	err := c.inConversation(ctx, ref, conversation, func(w *write, run Run, t talk) error {
		out = Started{}
		s, err := w.serverOf(ctx, run, ref, server)
		if err != nil {
			return err
		}
		what := s.Spec.Tool(tool)
		known, err := w.scrub(ctx, run.Project)
		if err != nil {
			return err
		}
		args, _ := scrubDocument(known, call.Args) // before it is hashed and cut
		var finished *time.Time
		err = w.QueryRow(ctx, `SELECT attempts, finished_at FROM tool_calls WHERE conversation = $1 AND call_id = $2`, conversation, call.ID).Scan(&out.Attempts, &finished)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if finished != nil {
			return refuse("Conflict", "this call has ended")
		}
		out.Before = err == nil
		if out.Go = !out.Before || what.OnUncertain == "retry" && out.Attempts < maxAttempts; !out.Go {
			return nil
		}
		out.Attempts++
		if err := w.QueryRow(ctx, `SELECT EXISTS (SELECT FROM tool_calls WHERE conversation = $1 AND server = $2 AND call_id <> $3)`, conversation, server, call.ID).Scan(&out.Used); err != nil {
			return err
		}
		if _, err := w.Exec(ctx, `INSERT INTO tool_calls (conversation, call_id, server, tool, args_size, args_hash, started_at)
			VALUES ($1, $2, $3, $4, $5, $6, now()) ON CONFLICT (conversation, call_id) DO UPDATE SET attempts = tool_calls.attempts + 1`,
			conversation, call.ID, server, tool, len(args), hashOf(args)); err != nil {
			return err
		}
		if what.Effect != "write" {
			return nil
		}
		e := w.toolEntry(run, t, "tool.started", "allowed", call.ID, server, tool, what.Effect)
		e.Details["attempt"] = out.Attempts
		e.Details["arguments"] = strings.ToValidUTF8(args[:min(len(args), keptArgument)], "")
		e.Details["argumentsSize"], e.Details["argumentsHash"] = len(args), hashOf(args)
		return w.audit(ctx, e)
	})
	return out, err
}

// PendingTool reports whether a call was started by an earlier start of the
// agent, and has no result.
func (c *Control) PendingTool(ctx context.Context, ref AgentRef, conversation, callID string) (pending bool, err error) {
	err = c.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM tool_calls k JOIN conversations v ON v.uid = k.conversation
		WHERE k.conversation = $1 AND k.call_id = $2 AND k.finished_at IS NULL AND v.agent_uid = $3)`, conversation, callID, ref.UID).Scan(&pending)
	return pending, err
}

// Clean removes the values of secrets from a text, which may then be cut.
func (c *Control) Clean(ctx context.Context, ref AgentRef, text string) (string, error) {
	err := c.asAgent(ctx, ref, func(w *write, run Run) error {
		s, err := w.scrub(ctx, run.Project)
		if err == nil {
			text, _ = scrubDocument(s, text)
		}
		return err
	})
	return text, err
}

// CleanFor is Clean for what a person asked for.
func (c *Control) CleanFor(ctx context.Context, project, text string) (string, error) {
	s, err := c.scrubber(ctx, c.db, project, false)
	if err != nil {
		return "", err
	}
	text, _ = scrubDocument(s, text)
	return text, nil
}

// FinishTool records how a call ended, and adds its result to the conversation.
// If the conversation has ended meanwhile, only the first is done.
func (c *Control) FinishTool(ctx context.Context, ref AgentRef, conversation, callID string, f Finish, record model.Message) error {
	var ended bool
	err := c.asAgent(ctx, ref, func(w *write, run Run) error {
		t := talk{uid: conversation}
		var task *string
		var open bool
		err := w.QueryRow(ctx, `SELECT kind, task_uid, open FROM conversations WHERE uid = $1 AND agent_uid = $2`, conversation, ref.UID).Scan(&t.kind, &task, &open)
		if errors.Is(err, pgx.ErrNoRows) {
			return refuse("NotFound", "there is no such conversation")
		}
		if err != nil {
			return err
		}
		if task != nil {
			t.task.UID = *task
		}
		stored := []model.Message{record}
		if ended = !open; open {
			if stored, err = w.storeTurns(ctx, ref, conversation, stored); err != nil {
				return err
			}
		}
		result := ""
		for _, r := range stored[0].ToolResults {
			if r.CallID == callID {
				result = r.Text
			}
		}
		return w.finishCall(ctx, run, t, callID, f, hashOf(result))
	})
	if err == nil && ended {
		return refuse("ConversationEnded", "this conversation has ended")
	}
	return err
}

// finishCall ends a started call and writes its audit entry, if it needs one.
func (w *write) finishCall(ctx context.Context, run Run, t talk, callID string, f Finish, resultHash string) error {
	var server, tool, argsHash string
	var argsSize int64
	err := w.QueryRow(ctx, `UPDATE tool_calls SET finished_at = now() WHERE conversation = $1 AND call_id = $2 AND finished_at IS NULL
		RETURNING server, tool, args_size, args_hash`, t.uid, callID).Scan(&server, &tool, &argsSize, &argsHash)
	if errors.Is(err, pgx.ErrNoRows) {
		return refuse("Conflict", "no such call is in progress")
	}
	if err != nil {
		return err
	}
	p, err := loadSnapshot(ctx, w, run.Snapshot)
	if err != nil {
		return err
	}
	s, err := p.server(server)
	if err != nil {
		return err
	}
	effect := s.Spec.Tool(tool).Effect
	if effect != "write" && !s.Spec.SendsOut(s.Profile) {
		return nil
	}
	e := w.toolEntry(run, t, "tool.finished", f.Outcome, callID, server, tool, effect)
	if effect != "write" {
		e.Details["argumentsSize"], e.Details["argumentsHash"] = argsSize, argsHash
	}
	if f.Outcome != "unknown" {
		e.Details["resultHash"] = resultHash
	}
	if len(f.Artifacts) > 0 {
		e.Details["artifacts"] = f.Artifacts
	}
	if f.Code != "" {
		e.Reason = &audit.Reason{Code: f.Code}
	}
	return w.audit(ctx, e)
}

// SettleTools ends calls that nobody will ask about any more: those of ended
// conversations, whose host stopped before it could report. It is for the
// start, when no host runs yet.
func (c *Control) SettleTools(ctx context.Context) error {
	rows, err := c.db.Query(ctx, `SELECT v.run_uid, v.uid, k.call_id, coalesce(v.task_uid::text, '') FROM tool_calls k JOIN conversations v ON v.uid = k.conversation
		WHERE k.finished_at IS NULL AND NOT v.open ORDER BY k.started_at`)
	if err != nil {
		return err
	}
	type lost struct{ Run, Conversation, Call, Task string }
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[lost])
	if err != nil {
		return err
	}
	for _, l := range all {
		w := &write{actor: systemActor, operation: uuid.NewString()}
		if err := c.transact(ctx, w, func() error {
			run, err := w.lockRun(ctx, l.Run)
			if err != nil {
				return err
			}
			w.project = run.Project
			return w.finishCall(ctx, run, talk{uid: l.Conversation, task: Task{UID: l.Task}}, l.Call, Finish{Outcome: "unknown", Code: "ToolOutcomeUnknown"}, "")
		}); err != nil {
			return wrap(err)
		}
	}
	return nil
}

// FetchServerSecrets gives a host the secrets that a tool server needs, and the
// version of the project's secrets that they come from.
func (c *Control) FetchServerSecrets(ctx context.Context, ref AgentRef, server string) (map[spec.SecretRef]model.Key, int64, error) {
	var refused *Error
	var version int64
	var keys map[spec.SecretRef]model.Key
	err := c.asAgent(ctx, ref, func(w *write, run Run) error {
		s, err := w.serverOf(ctx, run, ref, server)
		if err != nil {
			return err
		}
		// The version is read first. If a value is newer, it is fetched again.
		if version, err = secretVersion(ctx, w, run.Project); err != nil {
			return err
		}
		w.actor.Kind = "host"
		keys, refused, err = c.serverKeys(ctx, w, run.Project, server, s, func() audit.Entry { return run.entry("secret.fetched", "succeeded") })
		return err
	})
	if err == nil && refused != nil {
		err = refused
	}
	if err != nil {
		return nil, 0, err
	}
	return keys, version, nil
}

// serverKeys opens the secrets of a tool server. A refusal is separate, so that
// its audit entry is kept.
func (c *Control) serverKeys(ctx context.Context, w *write, project, name string, s Server, entry func() audit.Entry) (keys map[spec.SecretRef]model.Key, refused *Error, err error) {
	keys = map[spec.SecretRef]model.Key{}
	for _, u := range spec.SecretUses(&s.Spec) {
		if _, had := keys[u.Ref]; had {
			continue
		}
		key, err := c.openKey(ctx, w, spec.Key{Project: project, Kind: "Secret", Name: u.Ref.Name}, u.Ref.Key, spec.Key{Project: project, Kind: "ToolServer", Name: name})
		if err == nil && s.Spec.Remote != nil && strings.ContainsFunc(key.Value(), unicode.IsControl) {
			err = refuse("SecretInvalid", "%s.%s has a line break or another control character inside, so it cannot be sent in a header", u.Ref.Name, u.Ref.Key)
		}
		e := entry()
		if errors.As(err, &refused) {
			e.Outcome, e.Reason = "denied", &audit.Reason{Code: refused.Code}
		} else if err != nil {
			return nil, nil, err
		}
		e.Target = audit.Target{Kind: "Secret", ID: u.Ref.Name + "/" + u.Ref.Key, Name: u.Ref.Name}
		e.Details = map[string]any{"key": u.Ref.Key, "purpose": "tool"}
		if err := w.audit(ctx, e); err != nil {
			return nil, nil, err
		}
		if refused != nil {
			return nil, refused, nil
		}
		keys[u.Ref] = key
	}
	return keys, nil, nil
}

// TestServer returns a tool server as it is now, with its secrets, for a person
// who wants to try it.
func (c *Control) TestServer(ctx context.Context, by Caller, k spec.Key) (s Server, keys map[spec.SecretRef]model.Key, err error) {
	var refused *Error
	w := &write{actor: by.Actor, request: by.RequestID, operation: uuid.NewString()}
	err = c.transact(ctx, w, func() error {
		o, err := get(ctx, w, k)
		if err != nil {
			return err
		}
		server, ok := o.Object.Spec.(*spec.ToolServer)
		if !ok {
			return refuse("InvalidRequest", "%s is not a ToolServer", k)
		}
		s = Server{Pin: Pin{UID: o.UID, Revision: o.Revision}, Spec: *server}
		if server.Local != nil {
			p, err := get(ctx, w, spec.Key{Project: k.Project, Kind: "SandboxProfile", Name: server.Local.ProfileRef})
			if err != nil {
				return err
			}
			s.Profile, s.ProfilePin = p.Object.Spec.(*spec.SandboxProfile), Pin{UID: p.UID, Revision: p.Revision}
		}
		keys, refused, err = c.serverKeys(ctx, w, k.Project, k.Name, s, func() audit.Entry {
			return audit.Entry{Stream: k.Project, Action: "secret.fetched", Outcome: "succeeded"}
		})
		if err != nil {
			return err
		}
		e := audit.Entry{Stream: k.Project, Action: "tool.tested", Outcome: "succeeded", Target: audit.Target{Kind: k.Kind, ID: o.UID, Name: k.Name}, Details: map[string]any{"revision": o.Revision}}
		if refused != nil {
			e.Outcome, e.Reason = "failed", &audit.Reason{Code: refused.Code}
		}
		return w.audit(ctx, e)
	})
	if err == nil && refused != nil {
		err = refused
	}
	return s, keys, err
}

// PinTested is PinImage for a server that TestServer returned.
func (c *Control) PinTested(ctx context.Context, s Server, digest string) (string, error) {
	return pinImage(ctx, c.db, s, digest)
}

// ToolState describes a tool of a server for people.
type ToolState struct {
	Name        string `json:"name"`
	Effect      string `json:"effect"`
	State       string `json:"state"` // Accepted, Changed or NotSeen
	Description string `json:"description,omitempty"`
	Waiting     string `json:"waiting,omitempty"` // the description that waits to be accepted
	Schema      any    `json:"schema,omitempty"`
	NewSchema   any    `json:"newSchema,omitempty"` // that waits to be accepted
	Hash        string `json:"hash,omitempty"`      // of what waits to be accepted
}

// Tools lists what is known about the tools of a server's current revision.
func (c *Control) Tools(ctx context.Context, k spec.Key) ([]ToolState, error) {
	o, err := c.Get(ctx, k)
	if err != nil {
		return nil, err
	}
	server, ok := o.Object.Spec.(*spec.ToolServer)
	if !ok {
		return nil, refuse("InvalidRequest", "%s is not a ToolServer", k)
	}
	rows, err := c.db.Query(ctx, `SELECT name, description, schema, hash, accepted_at IS NOT NULL FROM tool_definitions
		WHERE server_uid = $1 AND (revision = $2 OR accepted_at IS NULL) ORDER BY name, accepted_at NULLS LAST, seen_at`, o.UID, o.Revision)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := []ToolState{}
	for rows.Next() {
		var name, description, hash string
		var schema json.RawMessage
		var accepted bool
		if err := rows.Scan(&name, &description, &schema, &hash, &accepted); err != nil {
			return nil, err
		}
		if len(all) == 0 || all[len(all)-1].Name != name {
			all = append(all, ToolState{Name: name, Effect: server.Tool(name).Effect})
		}
		t := &all[len(all)-1]
		if accepted {
			t.State, t.Description, t.Schema = "Accepted", description, schema
		} else {
			t.State, t.Waiting, t.NewSchema, t.Hash = "Changed", description, schema, hash
		}
	}
	for _, t := range server.Tools {
		if !slices.ContainsFunc(all, func(s ToolState) bool { return s.Name == t.Name }) {
			all = append(all, ToolState{Name: t.Name, Effect: server.Tool(t.Name).Effect, State: "NotSeen"})
		}
	}
	slices.SortStableFunc(all, func(a, b ToolState) int { return cmp.Compare(a.Name, b.Name) })
	return all, rows.Err()
}

// AcceptTools lets later conversations use tools as their server describes them
// now. tools has the hash of each description, as Tools gives it, so that nobody
// accepts what they have not seen. The same description is also accepted for
// runs that are pinned to another revision of the server.
func (c *Control) AcceptTools(ctx context.Context, by Caller, k spec.Key, tools map[string]string, dryRun bool) ([]string, error) {
	return change(ctx, c, by, "acceptTools", []any{k, tools, dryRun}, dryRun, func(w *write) ([]string, error) {
		o, err := get(ctx, w, k)
		if err != nil {
			return nil, err
		}
		if _, ok := o.Object.Spec.(*spec.ToolServer); !ok {
			return nil, refuse("InvalidRequest", "%s is not a ToolServer", k)
		}
		names := slices.Sorted(maps.Keys(tools))
		hashes := make([]string, len(names))
		for i, n := range names {
			hashes[i] = tools[n]
		}
		rows, err := w.Query(ctx, `UPDATE tool_definitions SET accepted_at = clock_timestamp()
			WHERE server_uid = $1 AND accepted_at IS NULL AND (name, hash) IN (SELECT * FROM unnest($2::text[], $3::text[])) RETURNING name`, o.UID, names, hashes)
		if err != nil {
			return nil, err
		}
		done, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, err
		}
		slices.Sort(done)
		done = slices.Compact(done)
		for _, n := range names {
			if !slices.Contains(done, n) {
				return nil, refuse("NotFound", "%s has no such description of the tool %q waiting to be accepted", k.Name, n)
			}
		}
		if len(done) == 0 {
			return nil, refuse("InvalidRequest", "name the tools to accept")
		}
		// What the server said in between does not matter any more.
		if _, err := w.Exec(ctx, `DELETE FROM tool_definitions d USING tool_definitions n
			WHERE d.server_uid = $1 AND d.accepted_at IS NULL AND n.server_uid = $1 AND n.revision = d.revision AND n.name = d.name AND n.name = ANY($2) AND n.accepted_at > d.seen_at`, o.UID, names); err != nil {
			return nil, err
		}
		w.changed = true
		return done, w.audit(ctx, audit.Entry{Stream: k.Project, Action: "tool.accepted", Outcome: "succeeded",
			Target: audit.Target{Kind: k.Kind, ID: o.UID, Name: k.Name}, Details: map[string]any{"tools": done, "revision": o.Revision}})
	})
}

// ImageBytes reads an image that a tool result in one of the agent's
// conversations refers to.
func (c *Control) ImageBytes(ctx context.Context, ref AgentRef, hash string) ([]byte, error) {
	none := refuse("NotFound", "there is no such image")
	var own bool
	if err := c.db.QueryRow(ctx, `SELECT EXISTS (SELECT FROM turns t JOIN conversations v ON v.uid = t.conversation_uid
		WHERE v.agent_uid = $1 AND $2 = ANY(t.images))`, ref.UID, hash).Scan(&own); err != nil {
		return nil, err
	}
	if !own {
		return nil, none
	}
	store, err := c.blobs()
	if err != nil {
		return nil, err
	}
	r, err := store.Get(hash)
	if errors.Is(err, blob.ErrNotFound) {
		return nil, none
	}
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, model.MaxImage))
}
