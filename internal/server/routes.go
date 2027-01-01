package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"runtime/debug"
	"slices"
	"specter/api"
	"specter/internal/model"
	"strconv"
	"strings"
	"time"

	"specter/internal/audit"
	"specter/internal/control"
	"specter/internal/host"
	"specter/internal/spec"
)

type call struct {
	*http.Request
	control *control.Control
	by      control.Caller
	starter host.Starter
	srv     *server
}

type route struct {
	pattern string
	audit   []string // what it records; required for every route that changes something
	run     func(context.Context, *call) (any, error)
	doc
}

// doc is what api/openapi.json says about a route.
type doc struct {
	id      string // the name of the client's method too
	summary string
	in, out any // values of the types of the body and the answer, or the media type of bytes; without out, the answer is {}
	query   []param
	errors  []string // codes, besides those that any route may give
	repeats bool     // the same Idempotency-Key does it again
}

type param struct {
	name, kind, about string // kind is string if empty
	required          bool
}

// lines is an answer with one JSON value a line.
type lines struct{ of any }

const binary = "application/octet-stream"

var kindOf = func() map[string]string {
	m := map[string]string{}
	for _, k := range spec.Kinds() {
		m[strings.ToLower(k)+"s"] = k
	}
	return m
}()

const (
	project   = "/v1/projects/{project}"
	workspace = project + "/workspaces/{name}"
	secrets   = project + "/secrets/{name}"
	servers   = project + "/toolservers/{name}"
)

// What the routes of workspaces share.
var (
	ofRun    = param{"run", "", "As this run sees the workspace.", false}
	atCommit = param{"commit", "", "As of this commit.", false}
	looking  = []string{api.InvalidRequest, api.InvalidPath}
)

// What lists across projects share.
var (
	inProject = param{"project", "", "Only of this project.", false}
	ofOneRun  = param{"run", "", "Only of this run.", false}
	afterPage = param{"after", "", "The next of the page before.", false}
	goOn      = param{"after", "", "The position of the last bookmark, to get only what changed since. Positions are good for an hour.", false}
	watching  = []string{api.InvalidRequest, api.RevisionExpired, api.RateLimited}
	pageLimit = param{"limit", "integer", "How many at most: 500, or 100 if left out.", false}
)

var routes = []route{
	{"POST /v1/apply", []string{"object.applied", "run.created", "task.created", "run.paused", "run.resumed", "run.budgetChanged", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, apply,
		doc{"Apply", "Create or update objects", api.ApplyRequest{}, api.ApplyAnswer{}, nil, []string{api.ValidationFailed, api.RevisionConflict, api.StillReferenced, api.SecretDetected}, false}},
	{"GET /v1/projects", nil, listProjects,
		doc{id: "ListProjects", summary: "List all projects, with what goes on in them", out: api.List[api.ProjectSummary]{}}},
	{"GET /v1/runs", nil, listRuns,
		doc{"ListAllRuns", "List the runs of all projects, newest first", nil, api.Page[api.RunSummary]{}, []param{inProject, {"phase", "", "Only in this phase, such as Running.", false}, {"word", "", "Only if the name or the team's name contains this.", false}, afterPage, pageLimit}, []string{api.InvalidRequest}, false}},
	{"GET /v1/agents", nil, listAgents,
		doc{"ListAllAgents", "List the agents of all runs, by project, run and name", nil, api.Page[api.AgentSummary]{}, []param{inProject, ofOneRun, {"state", "", "Only in this state, such as Active.", false}, afterPage, pageLimit}, []string{api.InvalidRequest}, false}},
	{"GET /v1/watch", nil, watchAll,
		doc{"WatchAll", "Follow all changes. An answer in lines that does not end: first everything there is, then what changes. Runs come with a summary, other objects only by name", nil, lines{api.Event{}}, []param{inProject, goOn}, watching, false}},
	{"GET " + project + "/teamruns/{name}/watch", nil, watchRun,
		doc{"WatchRun", "Follow a run. An answer in lines that does not end, each with the whole run", nil, lines{api.RunEvent{}}, []param{goOn}, watching, false}},
	{"GET " + project + "/teamruns/{name}/agents/{agent}/transcript/watch", []string{"transcript.read"}, watchTranscript,
		doc{"WatchTranscript", "Follow the conversations of an agent. An answer in lines that does not end, each with one turn", nil, lines{api.TurnEvent{}}, []param{goOn}, watching, false}},
	{"GET " + project + "/{kind}", nil, list,
		doc{"ListObjects", "List the objects of a kind", nil, api.List[api.Object]{}, nil, nil, false}},
	{"GET " + project + "/{kind}/{name}", nil, get,
		doc{"GetObject", "Get an object with its status", nil, api.Object{}, nil, nil, false}},
	{"DELETE " + project + "/{kind}/{name}", []string{"object.deleted"}, remove,
		doc{"DeleteObject", "Delete an object", nil, nil, []param{{"data", "boolean", "Also delete the contents of a workspace or the values of a secret.", false}}, []string{api.StillReferenced, api.HasData}, false}},
	{"POST " + project + "/teamruns/{name}/pause", []string{"object.applied", "run.paused", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, action((*control.Control).PauseRun),
		doc{id: "PauseRun", summary: "Pause a run"}},
	{"POST " + project + "/teamruns/{name}/resume", []string{"object.applied", "run.resumed", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, action((*control.Control).ResumeRun),
		doc{id: "ResumeRun", summary: "Let a paused run go on"}},
	{"POST " + project + "/teamruns/{name}/cancel", []string{"run.cancelled", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, action((*control.Control).CancelRun),
		doc{id: "CancelRun", summary: "End a run now"}},
	{"POST " + project + "/teamruns/{name}/budget", []string{"object.applied", "run.budgetChanged", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, setBudget,
		doc{id: "SetRunBudget", summary: "Change the limits of a run that are named", in: api.Budget{}, errors: []string{api.ValidationFailed}}},
	{"GET " + project + "/teamruns/{name}/can-send", nil, canSend,
		doc{"CanSend", "Say whether an agent may message another, and which rule decides", nil, api.Decision{}, []param{{"from", "", "The agent that would send, such as lead-0.", true}, {"to", "", "An agent, member or group.", true}, {"kind", "", "The kind of message: ask or tell.", true}, {"type", "", "The type of message; text if left out.", false}}, []string{api.InvalidRequest, api.UnknownRecipient}, false}},
	{"GET " + project + "/teamruns/{name}/agents/{agent}/transcript", []string{"transcript.read"}, transcript,
		doc{id: "GetTranscript", summary: "Read the conversations of an agent", out: api.List[api.Transcript]{}}},
	{"GET " + project + "/teamruns/{name}/agents/{agent}/contacts", nil, contacts,
		doc{id: "GetContacts", summary: "List whom an agent may message now", out: api.ContactList{}, query: []param{{"query", "", "A word to look for.", false}}}},
	{"POST " + project + "/teamruns/{name}/agents/{agent}/pause", []string{"agent.paused", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, onPart("agent", (*control.Control).PauseAgent),
		doc{id: "PauseAgent", summary: "Pause an agent"}},
	{"POST " + project + "/teamruns/{name}/agents/{agent}/resume", []string{"agent.resumed", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, onPart("agent", (*control.Control).ResumeAgent),
		doc{id: "ResumeAgent", summary: "Let a paused or failed agent go on"}},
	{"POST " + project + "/teamruns/{name}/agents/{agent}/messages", []string{"operator.messaged", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, sendMessage,
		doc{id: "SendMessage", summary: "Say something to an agent, whose current task goes on if it was blocked. The agent does not answer", in: api.MessageRequest{}, out: api.Sent{}, errors: []string{api.InvalidRequest, api.RecipientFailed}}},
	{"POST " + project + "/teamruns/{name}/tasks/{task}/cancel", []string{"task.finished", "run.finished", "agent.failed", "failure.escalated"}, onPart("task", (*control.Control).CancelTaskAs),
		doc{id: "CancelTask", summary: "Cancel a task and its subtasks"}},
	{"POST " + project + "/teamruns/{name}/tasks/{task}/resume", []string{"task.resumed", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, resumeTask,
		doc{id: "ResumeTask", summary: "Give a blocked task what it was missing", in: api.ResumeRequest{}, errors: []string{api.SecretDetected}}},
	{"GET " + project + "/deadletters", nil, deadLetters,
		doc{id: "ListDeadLetters", summary: "List the newest 500 messages that were accepted and then failed, oldest first and without their content", out: api.Page[api.DeadLetter]{}, query: []param{{"run", "", "Only of this run.", false}}}},
	{"GET " + project + "/teamruns/{name}/deadletters/{letter}", []string{"message.read"}, deadLetter,
		doc{id: "GetDeadLetter", summary: "Read a dead letter", out: api.DeadLetter{}, errors: []string{api.InvalidRequest}}},
	{"POST " + project + "/teamruns/{name}/deadletters/{letter}/resend", []string{"message.resent"}, resend,
		doc{id: "ResendDeadLetter", summary: "Send a dead letter again", in: api.ResendRequest{}, out: api.Resent{}, errors: []string{api.Denied, api.LoopLimit, api.InboxFull, api.RecipientFailed, api.UnknownRecipient}}},
	{"POST " + project + "/teamruns/{name}/deadletters/{letter}/discard", []string{"message.discarded"}, discard,
		doc{id: "DiscardDeadLetter", summary: "Mark a dead letter as dealt with"}},
	{"GET " + workspace + "/files", nil, files,
		doc{"ListFiles", "List the files of a workspace", nil, api.List[api.File]{}, []param{ofRun, {"path", "", "Only below this folder.", false}, atCommit}, looking, false}},
	{"POST " + workspace + "/files", []string{"workspace.pushed"}, push,
		doc{"PushFiles", "Add and change files", "application/x-tar", api.Pushed{}, []param{{"message", "", "What the change is about.", false}, {"delete", "boolean", "Also delete the files that were not sent.", false}}, []string{api.InvalidPath, api.FileTooLarge, api.WorkspaceFull, api.MergeConflict, api.Conflict, api.SecretDetected}, false}},
	{"GET " + workspace + "/file", []string{"workspace.read"}, readFile,
		doc{"ReadFile", "Read a file", nil, binary, []param{{"path", "", "The file.", true}, ofRun, atCommit}, looking, false}},
	{"GET " + workspace + "/history", []string{"workspace.read"}, history,
		doc{"GetHistory", "List the newest 200 changes to the files, newest first. For older ones, ask again with the last as commit", nil, api.Page[api.Commit]{}, []param{ofRun, {"path", "", "Only changes to this file or folder.", false}, atCommit}, looking, false}},
	{"GET " + workspace + "/diff", []string{"workspace.read"}, diff,
		doc{"GetDiff", "Compare two commits", nil, api.Diff{}, []param{ofRun, {"from", "", "The commit to compare from; the start of the run if left out.", false}, {"to", "", "The commit to compare with; the newest if left out.", false}, {"path", "", "Only this file or folder.", false}}, looking, false}},
	{"GET " + workspace + "/records", []string{"workspace.read"}, records,
		doc{"ListRecords", "List the records of a collection", nil, api.Page[api.Record]{}, []param{{"collection", "", "The collection.", true}, ofRun, {"offset", "integer", "How many records to skip.", false}}, looking, false}},
	{"GET " + workspace + "/artifacts", []string{"workspace.read"}, artifacts,
		doc{"ListArtifacts", "List the artifacts of a workspace", nil, api.List[api.Artifact]{}, []param{ofRun}, looking, false}},
	{"GET " + workspace + "/artifacts/{id}", []string{"artifact.read"}, artifact,
		doc{id: "ReadArtifact", summary: "Read an artifact", out: binary}},
	{"GET " + workspace + "/work", []string{"workspace.read"}, work,
		doc{"ListWork", "List the work that tasks have claimed or finished", nil, api.Page[api.WorkItem]{}, []param{ofRun, {"after", "", "The name of the last item of the page before.", false}}, looking, false}},
	{"GET " + workspace + "/usage", nil, usage,
		doc{id: "GetUsage", summary: "Say how large a workspace is", out: api.Usage{}}},
	{"PUT " + secrets + "/values/{key}", []string{"secret.set", "object.applied"}, setSecret,
		doc{"SetSecret", "Set the value of a secret's key. No route gives it back", binary, nil, []param{{"allowShort", "boolean", "Accept a value that is too short to be found in texts and removed.", false}}, []string{api.SecretTooShort, api.SecretTooLarge}, false}},
	{"GET " + secrets + "/check", nil, checkSecret,
		doc{id: "CheckSecret", summary: "Say whether the derived keys can be built", out: api.List[api.KeyCheck]{}}},
	{"GET " + servers + "/tools", nil, listTools,
		doc{id: "ListTools", summary: "List what is known about the tools of a server", out: api.List[api.ToolState]{}}},
	{"POST " + servers + "/tools", []string{"tool.accepted"}, acceptTools,
		doc{id: "AcceptTools", summary: "Accept what a server says about its tools now", in: api.AcceptRequest{}, out: api.List[string]{}}},
	{"POST " + servers + "/test", []string{"tool.tested", "secret.fetched"}, testServer,
		doc{id: "TestToolServer", summary: "Start a tool server, and list its tools", repeats: true, out: lines{api.Progress{}}, errors: []string{api.SecretNotSet, api.SecretNotAllowed, api.SecretInvalid}}},
	{"GET " + project + "/audit", []string{"audit.queried"}, auditList,
		doc{"ListAudit", "List audit entries, oldest first and 500 at most. For later ones, ask again with after", nil, api.Page[api.AuditEntry]{}, []param{{"after", "integer", "Only entries after this sequence number.", false}, {"run", "", "Only of this run.", false}, {"task", "", "Only of this task, by UID.", false}, {"action", "", "Only this action, such as run.created.", false}, {"actor", "", "Only by this actor.", false}, {"outcome", "", "Only with this outcome, such as denied.", false}, {"since", "", "A time, or an age such as 2h.", false}, {"until", "", "A time, or an age such as 2h.", false}}, []string{api.InvalidRequest}, false}},
	{"GET " + project + "/audit/{id}", []string{"audit.queried"}, auditGet,
		doc{id: "GetAuditEntry", summary: "Get an audit entry", out: api.AuditEntry{}}},
	{"GET /v1/version", nil, version,
		doc{id: "GetVersion", summary: "Say what this server is and can do", out: api.Version{}}},
	{"GET /v1/openapi.json", nil, func(context.Context, *call) (any, error) { return json.RawMessage(api.OpenAPI), nil },
		doc{id: "GetOpenAPI", summary: "Get this description", out: map[string]any{}}},
}

func (c *call) key() (spec.Key, error) {
	kind := "TeamRun" // the action routes have no {kind}
	if k := c.PathValue("kind"); k != "" {
		kind = kindOf[k]
	}
	name := c.PathValue("name")
	if kind == "" {
		return spec.Key{}, noSuchOperation()
	}
	if !spec.ValidName(c.PathValue("project")) || name != "" && !spec.ValidName(name) {
		return spec.Key{}, notFound()
	}
	return spec.Key{Project: c.PathValue("project"), Kind: kind, Name: name}, nil
}

func notFound() error {
	return &control.Error{Code: "NotFound", Message: "there is nothing at this address", Retry: "no"}
}

// noSuchOperation answers programs that know a newer server.
func noSuchOperation() error {
	return &control.Error{Code: "NotFound", Message: "this server has no such operation. It may be older than the program that asks", Retry: "no"}
}

func invalid(message string) error {
	return &control.Error{Code: "InvalidRequest", Message: message, Retry: "no"}
}

func public(s control.Stored) (api.Object, error) {
	m := s.Object.Metadata
	o := api.Object{APIVersion: s.Object.APIVersion, Kind: s.Object.Kind, Metadata: api.Metadata{Name: m.Name, Project: m.Project, Labels: m.Labels,
		UID: s.UID, Revision: s.Revision, CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}}
	var err error
	if o.Spec, err = json.Marshal(s.Object.Spec); err == nil && s.Status != nil {
		o.Status, err = json.Marshal(s.Status)
	}
	return o, err
}

func listOf[T any](all []T) api.List[T] {
	if all == nil {
		all = []T{}
	}
	return api.List[T]{Items: all}
}

const maxBody = 10 << 20

func (c *call) body(into any) error {
	b, err := io.ReadAll(http.MaxBytesReader(nil, c.Body, maxBody))
	if err != nil {
		return invalid("the request body could not be read, or is over 10 MiB")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return invalid("the request body is not valid: " + err.Error())
	}
	return nil
}

func apply(ctx context.Context, c *call) (any, error) {
	var in struct {
		Objects    []json.RawMessage `json:"objects"`
		DryRun     bool              `json:"dryRun"`
		IfRevision int64             `json:"ifRevision"`
	}
	if err := c.body(&in); err != nil {
		return nil, err
	}
	if len(in.Objects) == 0 {
		return nil, invalid("there are no objects to apply")
	}
	var objs []*spec.Object
	var problems []spec.Problem
	for _, raw := range in.Objects {
		o, p := spec.DecodeJSON(raw)
		problems = append(problems, p...)
		if o != nil {
			objs = append(objs, o)
		}
	}
	if len(problems) != 0 {
		return nil, &control.Error{Code: "ValidationFailed", Message: problems[0].String(), Retry: "no", Fields: problems}
	}
	changes, err := c.control.Apply(ctx, c.by, objs, control.ApplyOptions{DryRun: in.DryRun, IfRevision: in.IfRevision})
	return api.ApplyAnswer{Changes: changes}, err
}

func list(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	stored, err := c.control.List(ctx, k.Project, k.Kind)
	if err != nil {
		return nil, err
	}
	var all []api.Object
	for _, s := range stored {
		o, err := public(s)
		if err != nil {
			return nil, err
		}
		all = append(all, o)
	}
	return listOf(all), nil
}

func get(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	s, err := c.control.Get(ctx, k)
	if err != nil {
		return nil, err
	}
	return public(s)
}

func remove(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	return struct{}{}, c.control.Delete(ctx, c.by, k, c.URL.Query().Get("data") == "true")
}

func action(do func(*control.Control, context.Context, control.Caller, spec.Key) error) func(context.Context, *call) (any, error) {
	return func(ctx context.Context, c *call) (any, error) {
		k, err := c.key()
		if err != nil {
			return nil, err
		}
		return struct{}{}, do(c.control, ctx, c.by, k)
	}
}

func setBudget(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := c.body(&raw); err != nil {
		return nil, err
	}
	b, problems := spec.DecodeBudget(raw)
	if len(problems) != 0 {
		return nil, &control.Error{Code: "ValidationFailed", Message: problems[0].String(), Retry: "no", Fields: problems}
	}
	if b == (spec.Budget{}) {
		return nil, invalid("name at least one limit")
	}
	return struct{}{}, c.control.SetRunBudget(ctx, c.by, k, b)
}

// onPart changes one agent or task of a run.
func onPart(part string, do func(*control.Control, context.Context, control.Caller, spec.Key, string) error) func(context.Context, *call) (any, error) {
	return func(ctx context.Context, c *call) (any, error) {
		k, err := c.key()
		if err != nil {
			return nil, err
		}
		return struct{}{}, do(c.control, ctx, c.by, k, c.PathValue(part))
	}
}

func resumeTask(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	var in api.ResumeRequest
	if err := c.body(&in); err != nil {
		return nil, err
	}
	return struct{}{}, c.control.ResumeTask(ctx, c.by, k, c.PathValue("task"), in.Text)
}

func sendMessage(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	var in api.MessageRequest
	if err := c.body(&in); err != nil {
		return nil, err
	}
	return c.control.MessageAgent(ctx, c.by, k, c.PathValue("agent"), in.Text)
}

func transcript(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	stored, err := c.control.Transcripts(ctx, c.by, k, c.PathValue("agent"))
	var all []api.Transcript
	for _, s := range stored {
		t := api.Transcript{UID: s.UID, Kind: s.Kind, Task: s.Task, Open: s.Open, Turns: []api.Turn{}}
		for _, m := range s.Turns {
			t.Turns = append(t.Turns, turn(m))
		}
		all = append(all, t)
	}
	return listOf(all), err
}

// turn leaves out what only the provider of the model understands.
func turn(m model.Message) api.Turn {
	t := api.Turn{Role: m.Role, Text: m.Text, Summary: m.Summary, Cut: m.Cut}
	for _, c := range m.ToolCalls {
		t.ToolCalls = append(t.ToolCalls, api.ToolCall{ID: c.ID, Name: c.Name, Args: c.Args, Redacted: c.Redacted})
	}
	for _, r := range m.ToolResults {
		out := api.ToolResult{CallID: r.CallID, Text: r.Text, Error: r.Error}
		for _, i := range r.Images {
			out.Images = append(out.Images, api.Image{Type: i.Type, Hash: i.Hash})
		}
		t.ToolResults = append(t.ToolResults, out)
	}
	return t
}

func contacts(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	return c.control.ContactsOf(ctx, k, c.PathValue("agent"), c.URL.Query().Get("query"))
}

func deadLetters(ctx context.Context, c *call) (any, error) {
	p, run := c.PathValue("project"), c.URL.Query().Get("run")
	if !spec.ValidName(p) || run != "" && !spec.ValidName(run) {
		return nil, notFound()
	}
	all, more, err := c.control.DeadLetters(ctx, p, run)
	return pageOf(all, more), err
}

// letter reads which message a request is about.
func (c *call) letter() (spec.Key, int64, error) {
	k, err := c.key()
	if err != nil {
		return k, 0, err
	}
	id, ok := strings.CutPrefix(c.PathValue("letter"), "m")
	n, err := strconv.ParseInt(id, 10, 64)
	if !ok || err != nil || n < 1 {
		return k, 0, invalid("name a message such as m12")
	}
	return k, n, nil
}

func deadLetter(ctx context.Context, c *call) (any, error) {
	k, n, err := c.letter()
	if err != nil {
		return nil, err
	}
	return c.control.DeadLetter(ctx, c.by, k, n)
}

func resend(ctx context.Context, c *call) (any, error) {
	k, n, err := c.letter()
	if err != nil {
		return nil, err
	}
	var in api.ResendRequest
	if err := c.body(&in); err != nil {
		return nil, err
	}
	var deadline spec.Duration
	if in.Deadline != "" {
		if deadline, err = spec.ParseDuration(in.Deadline); err != nil || deadline <= 0 {
			return nil, invalid("the deadline must be a duration such as 30m")
		}
	}
	a, err := c.control.ResendMessage(ctx, c.by, k, n, time.Duration(deadline))
	return api.Resent{ID: fmt.Sprintf("m%d", a.Number), Agent: a.Agent}, err
}

func discard(ctx context.Context, c *call) (any, error) {
	k, n, err := c.letter()
	if err != nil {
		return nil, err
	}
	return struct{}{}, c.control.DiscardMessage(ctx, c.by, k, n)
}

func canSend(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	q := c.URL.Query()
	kind, typ := q.Get("kind"), q.Get("type")
	if typ == "" {
		typ = spec.TextType
	}
	if !slices.Contains(spec.MessageKinds, kind) {
		return nil, invalid("the kind of a message is " + strings.Join(spec.MessageKinds, " or "))
	}
	return c.control.CanSend(ctx, k, q.Get("from"), q.Get("to"), kind, typ)
}

func auditFilter(q url.Values) (audit.Filter, error) {
	var f audit.Filter
	text := map[string]*string{"run": &f.Run, "task": &f.Task, "action": &f.Action, "actor": &f.Actor, "outcome": &f.Outcome}
	times := map[string]*time.Time{"since": &f.Since, "until": &f.Until}
	for name, values := range q {
		if p, ok := text[name]; ok {
			*p = values[0]
		} else if p, ok := times[name]; ok {
			if ago, err := spec.ParseDuration(values[0]); err == nil {
				*p = time.Now().Add(-time.Duration(ago))
			} else if *p, err = time.Parse(time.RFC3339, values[0]); err != nil {
				return f, invalid(name + " must be a time such as 2026-01-31T09:00:00Z, or an age such as 2h")
			}
		} else if name == "after" {
			var err error
			if f.After, err = strconv.ParseInt(values[0], 10, 64); err != nil || f.After < 0 {
				return f, invalid("after must be the sequence number of an entry")
			}
		} else {
			return f, invalid("there is no filter named " + name)
		}
	}
	return f, nil
}

func auditList(ctx context.Context, c *call) (any, error) {
	f, err := auditFilter(c.URL.Query())
	if err != nil {
		return nil, err
	}
	if f.Stream = c.PathValue("project"); !spec.ValidName(f.Stream) {
		return nil, notFound()
	}
	es, more, err := c.control.QueryAudit(ctx, c.by, f)
	return pageOf(es, more), err
}

func auditGet(ctx context.Context, c *call) (any, error) {
	f := audit.Filter{Stream: c.PathValue("project"), ID: c.PathValue("id")}
	if !spec.ValidName(f.Stream) {
		return nil, notFound()
	}
	es, _, err := c.control.QueryAudit(ctx, c.by, f)
	if err != nil {
		return nil, err
	}
	if len(es) == 0 {
		return nil, notFound()
	}
	return es[0], nil
}

// version comes from the build. Go records the commit when it builds a package.
func version(context.Context, *call) (any, error) {
	v := api.Version{Version: "unknown", API: "v1", Features: []string{"watch", "operator-messages"}}
	if b, ok := debug.ReadBuildInfo(); ok && b.Main.Version != "" {
		v.Version = b.Main.Version
	}
	return v, nil
}
