package client

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"specter/api"
)

// GetVersion says what the server is and can do.
func (c *Client) GetVersion(ctx context.Context) (*api.Version, error) {
	return get[api.Version](ctx, c, "/v1/version", nil)
}

// GetOpenAPI gets the server's own description of its API.
func (c *Client) GetOpenAPI(ctx context.Context) ([]byte, error) {
	var b []byte
	err := c.Do(ctx, http.MethodGet, "/v1/openapi.json", nil, &b)
	return b, err
}

// Apply creates or updates objects, all or none. They may belong to several
// projects.
func (c *Client) Apply(ctx context.Context, r api.ApplyRequest) ([]api.Change, error) {
	var out api.ApplyAnswer
	err := c.Do(ctx, http.MethodPost, "/v1/apply", r, &out)
	return out.Changes, err
}

// ListProjects lists all projects, with what goes on in them.
func (c *Client) ListProjects(ctx context.Context) ([]api.ProjectSummary, error) {
	l, err := get[api.List[api.ProjectSummary]](ctx, c, "/v1/projects", nil)
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

// RunFilter narrows down what ListAllRuns returns. All of it is optional.
type RunFilter struct {
	Project, Phase string
	Word           string // in the name of the run or its team
	After          string // the Next of the page before
	Limit          int    // 100 if 0, and 500 at most
}

// ListAllRuns lists the runs of all projects, newest first.
func (c *Client) ListAllRuns(ctx context.Context, f RunFilter) (*api.Page[api.RunSummary], error) {
	return get[api.Page[api.RunSummary]](ctx, c, "/v1/runs", query("project", f.Project, "phase", f.Phase, "word", f.Word, "after", f.After, "limit", number(f.Limit)))
}

// AgentFilter narrows down what ListAllAgents returns. All of it is optional.
type AgentFilter struct {
	Project, Run, State string
	After               string // the Next of the page before
	Limit               int    // 100 if 0, and 500 at most
}

// ListAllAgents lists the agents of all runs, by project, run and name.
func (c *Client) ListAllAgents(ctx context.Context, f AgentFilter) (*api.Page[api.AgentSummary], error) {
	return get[api.Page[api.AgentSummary]](ctx, c, "/v1/agents", query("project", f.Project, "run", f.Run, "state", f.State, "after", f.After, "limit", number(f.Limit)))
}

// Project is what a project holds.
type Project struct {
	client *Client
	name   string
}

func (c *Client) Project(name string) *Project { return &Project{c, name} }

// path joins names to an address, so that none of them can lead elsewhere.
func (p *Project) path(parts ...string) (string, error) {
	out := "/v1/projects"
	for _, s := range append([]string{p.name}, parts...) {
		if s == "" || s == "." || s == ".." {
			return "", &api.Error{Code: api.InvalidRequest, Message: strconv.Quote(s) + " is not a name", Retry: api.RetryNo}
		}
		out += "/" + url.PathEscape(s)
	}
	return out, nil
}

// query makes parameters of pairs, without those that are empty.
func query(pairs ...string) url.Values {
	q := url.Values{}
	for i := 0; i < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	return q
}

func number(n int) string {
	if n == 0 {
		return ""
	}
	return strconv.Itoa(n)
}

func yes(b bool) string {
	if b {
		return "true"
	}
	return ""
}

func withQuery(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}

func get[T any](ctx context.Context, c *Client, path string, q url.Values) (*T, error) {
	out := new(T)
	if err := c.Do(ctx, http.MethodGet, withQuery(path, q), nil, out); err != nil {
		return nil, err
	}
	return out, nil
}

func read[T any](ctx context.Context, p *Project, q url.Values, parts ...string) (*T, error) {
	path, err := p.path(parts...)
	if err != nil {
		return nil, err
	}
	return get[T](ctx, p.client, path, q)
}

func list[T any](ctx context.Context, p *Project, q url.Values, parts ...string) ([]T, error) {
	l, err := read[api.List[T]](ctx, p, q, parts...)
	if err != nil {
		return nil, err
	}
	return l.Items, nil
}

func (p *Project) change(ctx context.Context, method string, body, into any, q url.Values, parts ...string) error {
	path, err := p.path(parts...)
	if err != nil {
		return err
	}
	return p.client.Do(ctx, method, withQuery(path, q), body, into)
}

func (p *Project) post(ctx context.Context, body, into any, parts ...string) error {
	return p.change(ctx, http.MethodPost, body, into, nil, parts...)
}

func (p *Project) fetch(ctx context.Context, into io.Writer, q url.Values, parts ...string) error {
	path, err := p.path(parts...)
	if err != nil {
		return err
	}
	return p.client.fetch(ctx, withQuery(path, q), into)
}

// Objects

// plural is how addresses name a kind such as TeamRun.
func plural(kind string) string {
	if kind == "" {
		return ""
	}
	return strings.ToLower(kind) + "s"
}

// ListObjects lists the objects of a kind, such as Role.
func (p *Project) ListObjects(ctx context.Context, kind string) ([]api.Object, error) {
	return list[api.Object](ctx, p, nil, plural(kind))
}

func (p *Project) GetObject(ctx context.Context, kind, name string) (*api.Object, error) {
	return read[api.Object](ctx, p, nil, plural(kind), name)
}

type DeleteOptions struct {
	Data bool // also the contents of a workspace, or the values of a secret
}

func (p *Project) DeleteObject(ctx context.Context, kind, name string, o DeleteOptions) error {
	return p.change(ctx, http.MethodDelete, nil, nil, query("data", yes(o.Data)), plural(kind), name)
}

// Runs

const runs = "teamruns"

// ListRuns is ListObjects for runs, with their status.
func (p *Project) ListRuns(ctx context.Context) ([]api.Run, error) {
	return list[api.Run](ctx, p, nil, runs)
}

// GetRun is GetObject for a run, with its status.
func (p *Project) GetRun(ctx context.Context, name string) (*api.Run, error) {
	return read[api.Run](ctx, p, nil, runs, name)
}

func (p *Project) PauseRun(ctx context.Context, name string) error {
	return p.post(ctx, nil, nil, runs, name, "pause")
}

func (p *Project) ResumeRun(ctx context.Context, name string) error {
	return p.post(ctx, nil, nil, runs, name, "resume")
}

func (p *Project) CancelRun(ctx context.Context, name string) error {
	return p.post(ctx, nil, nil, runs, name, "cancel")
}

// SetRunBudget changes the limits that are not zero, and leaves the others.
func (p *Project) SetRunBudget(ctx context.Context, name string, b api.Budget) error {
	return p.post(ctx, b, nil, runs, name, "budget")
}

// Sending is a message that an agent might send.
type Sending struct {
	From string // an agent, such as lead-0
	To   string // an agent, member or group
	Kind string // ask or tell
	Type string // text if empty
}

// CanSend says whether an agent may send a message, and which rule decides.
func (p *Project) CanSend(ctx context.Context, run string, s Sending) (*api.Decision, error) {
	return read[api.Decision](ctx, p, query("from", s.From, "to", s.To, "kind", s.Kind, "type", s.Type), runs, run, "can-send")
}

// Agents and tasks

// GetTranscript reads the conversations of an agent, such as writer-0.
func (p *Project) GetTranscript(ctx context.Context, run, agent string) ([]api.Transcript, error) {
	return list[api.Transcript](ctx, p, nil, runs, run, "agents", agent, "transcript")
}

// GetContacts lists whom an agent may message now. word narrows it down, if it
// is not empty.
func (p *Project) GetContacts(ctx context.Context, run, agent, word string) (*api.ContactList, error) {
	return read[api.ContactList](ctx, p, query("query", word), runs, run, "agents", agent, "contacts")
}

func (p *Project) PauseAgent(ctx context.Context, run, agent string) error {
	return p.post(ctx, nil, nil, runs, run, "agents", agent, "pause")
}

func (p *Project) ResumeAgent(ctx context.Context, run, agent string) error {
	return p.post(ctx, nil, nil, runs, run, "agents", agent, "resume")
}

func (p *Project) CancelTask(ctx context.Context, run, task string) error {
	return p.post(ctx, nil, nil, runs, run, "tasks", task, "cancel")
}

// ResumeTask gives a blocked task what it was missing.
func (p *Project) ResumeTask(ctx context.Context, run, task, text string) error {
	return p.post(ctx, api.ResumeRequest{Text: text}, nil, runs, run, "tasks", task, "resume")
}

// SendMessage says something to an agent. Its current task goes on if it was
// blocked. The agent does not answer, and never waits for more.
func (p *Project) SendMessage(ctx context.Context, run, agent, text string) (*api.Sent, error) {
	var out api.Sent
	if err := p.post(ctx, api.MessageRequest{Text: text}, &out, runs, run, "agents", agent, "messages"); err != nil {
		return nil, err
	}
	return &out, nil
}

// Messages

// ListDeadLetters lists the newest of one run, or of all if run is empty.
func (p *Project) ListDeadLetters(ctx context.Context, run string) (*api.Page[api.DeadLetter], error) {
	return read[api.Page[api.DeadLetter]](ctx, p, query("run", run), "deadletters")
}

// GetDeadLetter reads a dead letter, such as m12.
func (p *Project) GetDeadLetter(ctx context.Context, run, id string) (*api.DeadLetter, error) {
	return read[api.DeadLetter](ctx, p, nil, runs, run, "deadletters", id)
}

// ResendDeadLetter sends a dead letter again. deadline, such as 30m, may be
// empty.
func (p *Project) ResendDeadLetter(ctx context.Context, run, id, deadline string) (*api.Resent, error) {
	out := new(api.Resent)
	if err := p.post(ctx, api.ResendRequest{Deadline: deadline}, out, runs, run, "deadletters", id, "resend"); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *Project) DiscardDeadLetter(ctx context.Context, run, id string) error {
	return p.post(ctx, nil, nil, runs, run, "deadletters", id, "discard")
}

// Workspaces

const workspaces = "workspaces"

// View says how to look at the files of a workspace. All of it is optional.
type View struct {
	Run    string // as this run sees it
	Commit string // as of this commit
	Path   string // only this file, or what is below this folder
}

func (v View) query() url.Values { return query("run", v.Run, "commit", v.Commit, "path", v.Path) }

func (p *Project) ListFiles(ctx context.Context, workspace string, v View) ([]api.File, error) {
	return list[api.File](ctx, p, v.query(), workspaces, workspace, "files")
}

// ReadFile writes the content of a file to into.
func (p *Project) ReadFile(ctx context.Context, workspace, path string, v View, into io.Writer) error {
	v.Path = path
	return p.fetch(ctx, into, v.query(), workspaces, workspace, "file")
}

type PushOptions struct {
	Message string
	Delete  bool   // also the files that are not in content
	Key     string // any new random value. A push that is repeated with its key happens once
}

// PushFiles adds and changes files. content is a tar file. It is sent once. To
// be able to send it again after an unclear error, choose a Key.
func (p *Project) PushFiles(ctx context.Context, workspace string, content io.Reader, o PushOptions) (*api.Pushed, error) {
	path, err := p.path(workspaces, workspace, "files")
	if err != nil {
		return nil, err
	}
	out := new(api.Pushed)
	if err := p.client.send(ctx, withQuery(path, query("message", o.Message, "delete", yes(o.Delete))), o.Key, content, out); err != nil {
		return nil, err
	}
	return out, nil
}

// GetHistory lists the newest changes. For older ones, ask again with the last
// as v.Commit, which comes first in the answer.
func (p *Project) GetHistory(ctx context.Context, workspace string, v View) (*api.Page[api.Commit], error) {
	return read[api.Page[api.Commit]](ctx, p, v.query(), workspaces, workspace, "history")
}

type DiffOptions struct {
	Run      string // whose start and newest files are compared, without From and To
	From, To string // commits
	Path     string
}

func (p *Project) GetDiff(ctx context.Context, workspace string, o DiffOptions) (*api.Diff, error) {
	return read[api.Diff](ctx, p, query("run", o.Run, "from", o.From, "to", o.To, "path", o.Path), workspaces, workspace, "diff")
}

type RecordOptions struct {
	Run    string
	Offset int // how many to skip
}

func (p *Project) ListRecords(ctx context.Context, workspace, collection string, o RecordOptions) (*api.Page[api.Record], error) {
	offset := ""
	if o.Offset != 0 {
		offset = strconv.Itoa(o.Offset)
	}
	return read[api.Page[api.Record]](ctx, p, query("collection", collection, "run", o.Run, "offset", offset), workspaces, workspace, "records")
}

// ListArtifacts lists them as a run sees them, if run is not empty.
func (p *Project) ListArtifacts(ctx context.Context, workspace, run string) ([]api.Artifact, error) {
	return list[api.Artifact](ctx, p, query("run", run), workspaces, workspace, "artifacts")
}

// ReadArtifact writes the content of an artifact, such as a7, to into.
func (p *Project) ReadArtifact(ctx context.Context, workspace, id string, into io.Writer) error {
	return p.fetch(ctx, into, nil, workspaces, workspace, "artifacts", id)
}

type WorkOptions struct {
	Run   string
	After string // the name of the last item of the page before
}

func (p *Project) ListWork(ctx context.Context, workspace string, o WorkOptions) (*api.Page[api.WorkItem], error) {
	return read[api.Page[api.WorkItem]](ctx, p, query("run", o.Run, "after", o.After), workspaces, workspace, "work")
}

func (p *Project) GetUsage(ctx context.Context, workspace string) (*api.Usage, error) {
	return read[api.Usage](ctx, p, nil, workspaces, workspace, "usage")
}

// Secrets

type SecretOptions struct {
	AllowShort bool // accept a value that is too short to be found in texts and removed
}

// SetSecret sets the value of a secret's key. Nothing gives it back.
func (p *Project) SetSecret(ctx context.Context, secret, key string, value []byte, o SecretOptions) error {
	return p.change(ctx, http.MethodPut, Bytes(value), nil, query("allowShort", yes(o.AllowShort)), "secrets", secret, "values", key)
}

// CheckSecret says whether the derived keys of a secret can be built.
func (p *Project) CheckSecret(ctx context.Context, secret string) ([]api.KeyCheck, error) {
	return list[api.KeyCheck](ctx, p, nil, "secrets", secret, "check")
}

// Tool servers

func (p *Project) ListTools(ctx context.Context, server string) ([]api.ToolState, error) {
	return list[api.ToolState](ctx, p, nil, "toolservers", server, "tools")
}

// AcceptTools accepts what a server says about its tools now, and returns their
// names.
func (p *Project) AcceptTools(ctx context.Context, server string, r api.AcceptRequest) ([]string, error) {
	var out api.List[string]
	err := p.post(ctx, r, &out, "toolservers", server, "tools")
	return out.Items, err
}

// TestToolServer starts a server and lists its tools. It gives each step to
// progress as it happens; the last has the tools or an error.
func (p *Project) TestToolServer(ctx context.Context, server string, progress func(api.Progress) error) error {
	path, err := p.path("toolservers", server, "test")
	if err != nil {
		return err
	}
	return p.client.stream(ctx, http.MethodPost, path, func(line json.RawMessage) error {
		var v api.Progress
		if err := json.Unmarshal(line, &v); err != nil || progress == nil {
			return err
		}
		return progress(v)
	})
}

// Audit

// AuditFilter narrows down what ListAudit returns. All of it is optional.
type AuditFilter struct {
	Run, Task, Action, Actor, Outcome string
	Since, Until                      string // a time such as 2026-01-31T09:00:00Z, or an age such as 2h
	After                             int64  // the Sequence of the last entry of the page before
}

// ListAudit lists entries, oldest first.
func (p *Project) ListAudit(ctx context.Context, f AuditFilter) (*api.Page[api.AuditEntry], error) {
	after := ""
	if f.After != 0 {
		after = strconv.FormatInt(f.After, 10)
	}
	return read[api.Page[api.AuditEntry]](ctx, p, query("after", after, "run", f.Run, "task", f.Task, "action", f.Action, "actor", f.Actor, "outcome", f.Outcome, "since", f.Since, "until", f.Until), "audit")
}

func (p *Project) GetAuditEntry(ctx context.Context, id string) (*api.AuditEntry, error) {
	return read[api.AuditEntry](ctx, p, nil, "audit", id)
}
