package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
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
}

type route struct {
	pattern string
	audit   []string // what it records; required for every route that changes something
	run     func(context.Context, *call) (any, error)
}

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

var routes = []route{
	{"POST /v1/apply", []string{"object.applied", "run.created", "task.created", "run.paused", "run.resumed", "run.budgetChanged", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, apply},
	{"GET " + project + "/{kind}", nil, list},
	{"GET " + project + "/{kind}/{name}", nil, get},
	{"DELETE " + project + "/{kind}/{name}", []string{"object.deleted"}, remove},
	{"POST " + project + "/teamruns/{name}/pause", []string{"object.applied", "run.paused", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, action((*control.Control).PauseRun)},
	{"POST " + project + "/teamruns/{name}/resume", []string{"object.applied", "run.resumed", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, action((*control.Control).ResumeRun)},
	{"POST " + project + "/teamruns/{name}/cancel", []string{"run.cancelled", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, action((*control.Control).CancelRun)},
	{"POST " + project + "/teamruns/{name}/budget", []string{"object.applied", "run.budgetChanged", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, setBudget},
	{"GET " + project + "/teamruns/{name}/can-send", nil, canSend},
	{"GET " + project + "/teamruns/{name}/agents/{agent}/transcript", []string{"transcript.read"}, transcript},
	{"GET " + project + "/teamruns/{name}/agents/{agent}/contacts", nil, contacts},
	{"POST " + project + "/teamruns/{name}/agents/{agent}/pause", []string{"agent.paused", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, onPart("agent", (*control.Control).PauseAgent)},
	{"POST " + project + "/teamruns/{name}/agents/{agent}/resume", []string{"agent.resumed", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, onPart("agent", (*control.Control).ResumeAgent)},
	{"POST " + project + "/teamruns/{name}/tasks/{task}/cancel", []string{"task.finished", "run.finished", "agent.failed", "failure.escalated"}, onPart("task", (*control.Control).CancelTaskAs)},
	{"POST " + project + "/teamruns/{name}/tasks/{task}/resume", []string{"task.resumed", "task.finished", "run.finished", "agent.failed", "failure.escalated"}, resumeTask},
	{"GET " + project + "/deadletters", nil, deadLetters},
	{"GET " + project + "/teamruns/{name}/deadletters/{letter}", []string{"message.read"}, deadLetter},
	{"POST " + project + "/teamruns/{name}/deadletters/{letter}/resend", []string{"message.resent"}, resend},
	{"POST " + project + "/teamruns/{name}/deadletters/{letter}/discard", []string{"message.discarded"}, discard},
	{"GET " + workspace + "/files", nil, files},
	{"POST " + workspace + "/files", []string{"workspace.pushed"}, push},
	{"GET " + workspace + "/file", []string{"workspace.read"}, readFile},
	{"GET " + workspace + "/history", []string{"workspace.read"}, history},
	{"GET " + workspace + "/diff", []string{"workspace.read"}, diff},
	{"GET " + workspace + "/records", []string{"workspace.read"}, records},
	{"GET " + workspace + "/artifacts", []string{"workspace.read"}, artifacts},
	{"GET " + workspace + "/artifacts/{id}", []string{"artifact.read"}, artifact},
	{"GET " + workspace + "/work", []string{"workspace.read"}, work},
	{"GET " + workspace + "/usage", nil, usage},
	{"PUT " + secrets + "/values/{key}", []string{"secret.set", "object.applied"}, setSecret},
	{"GET " + secrets + "/check", nil, checkSecret},
	{"GET " + servers + "/tools", nil, listTools},
	{"POST " + servers + "/tools", []string{"tool.accepted"}, acceptTools},
	{"POST " + servers + "/test", []string{"tool.tested", "secret.fetched"}, testServer},
	{"GET " + project + "/audit", []string{"audit.queried"}, auditList},
	{"GET " + project + "/audit/{id}", []string{"audit.queried"}, auditGet},
}

func (c *call) key() (spec.Key, error) {
	kind := "TeamRun" // the action routes have no {kind}
	if k := c.PathValue("kind"); k != "" {
		kind = kindOf[k]
	}
	name := c.PathValue("name")
	if kind == "" || !spec.ValidName(c.PathValue("project")) || name != "" && !spec.ValidName(name) {
		return spec.Key{}, notFound()
	}
	return spec.Key{Project: c.PathValue("project"), Kind: kind, Name: name}, nil
}

func notFound() error {
	return &control.Error{Code: "NotFound", Message: "there is nothing at this address", Retry: "no"}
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
	return map[string]any{"changes": changes}, err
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
	var in struct {
		Text string `json:"text"`
	}
	if err := c.body(&in); err != nil {
		return nil, err
	}
	return struct{}{}, c.control.ResumeTask(ctx, c.by, k, c.PathValue("task"), in.Text)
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
	all, err := c.control.DeadLetters(ctx, p, run)
	return listOf(all), err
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
	var in struct {
		Deadline string `json:"deadline"`
	}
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
	es, err := c.control.QueryAudit(ctx, c.by, f)
	return listOf(es), err
}

func auditGet(ctx context.Context, c *call) (any, error) {
	f := audit.Filter{Stream: c.PathValue("project"), ID: c.PathValue("id")}
	if !spec.ValidName(f.Stream) {
		return nil, notFound()
	}
	es, err := c.control.QueryAudit(ctx, c.by, f)
	if err != nil {
		return nil, err
	}
	if len(es) == 0 {
		return nil, notFound()
	}
	return es[0], nil
}
