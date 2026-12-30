package server

import (
	"context"
	"strconv"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/spec"
)

func (c *call) workspace() (spec.Key, error) {
	k, err := c.key()
	k.Kind = "Workspace"
	return k, err
}

// looking reads what a request wants to see of a workspace.
func (c *call) looking() (control.Looking, error) {
	k, err := c.workspace()
	q := c.URL.Query()
	l := control.Looking{Workspace: k, Run: q.Get("run"), Path: q.Get("path"), Commit: q.Get("commit"), From: q.Get("from"), To: q.Get("to"),
		Collection: q.Get("collection"), After: q.Get("after")}
	if err != nil {
		return l, err
	}
	if l.Run != "" && !spec.ValidName(l.Run) {
		return l, invalid("run must be the name of a run")
	}
	if s := q.Get("offset"); s != "" {
		if l.Offset, err = strconv.Atoi(s); err != nil || l.Offset < 0 {
			return l, invalid("offset must be a number")
		}
	}
	return l, nil
}

// page is a list that may go on.
type page[T any] struct {
	items[T]
	More bool `json:"more"`
}

func files(ctx context.Context, c *call) (any, error) {
	l, err := c.looking()
	if err != nil {
		return nil, err
	}
	all, err := c.control.ViewFiles(ctx, l)
	return listOf(all), err
}

func push(ctx context.Context, c *call) (any, error) {
	k, err := c.workspace()
	if err != nil {
		return nil, err
	}
	q := c.URL.Query()
	return c.control.PushFiles(ctx, c.by, k, c.Body, q.Get("message"), q.Get("delete") == "true")
}

func readFile(ctx context.Context, c *call) (any, error) {
	l, err := c.looking()
	if err != nil {
		return nil, err
	}
	f, content, err := c.control.ViewFile(ctx, c.by, l)
	return raw{content, f.Size}, err
}

func history(ctx context.Context, c *call) (any, error) {
	l, err := c.looking()
	if err != nil {
		return nil, err
	}
	all, err := c.control.ViewHistory(ctx, c.by, l)
	return listOf(all), err
}

func diff(ctx context.Context, c *call) (any, error) {
	l, err := c.looking()
	if err != nil {
		return nil, err
	}
	text, more, err := c.control.ViewDiff(ctx, c.by, l)
	return map[string]any{"text": text, "more": more}, err
}

func records(ctx context.Context, c *call) (any, error) {
	l, err := c.looking()
	if err != nil {
		return nil, err
	}
	all, more, err := c.control.ViewRecords(ctx, c.by, l)
	return page[control.StoredRecord]{listOf(all), more}, err
}

func artifacts(ctx context.Context, c *call) (any, error) {
	l, err := c.looking()
	if err != nil {
		return nil, err
	}
	all, err := c.control.ViewArtifacts(ctx, c.by, l)
	return listOf(all), err
}

func artifact(ctx context.Context, c *call) (any, error) {
	k, err := c.workspace()
	if err != nil {
		return nil, err
	}
	a, content, err := c.control.ViewArtifact(ctx, c.by, k, c.PathValue("id"))
	return raw{content, a.Size}, err
}

func work(ctx context.Context, c *call) (any, error) {
	l, err := c.looking()
	if err != nil {
		return nil, err
	}
	all, more, err := c.control.ViewWork(ctx, c.by, l)
	return page[control.WorkItem]{listOf(all), more}, err
}

func usage(ctx context.Context, c *call) (any, error) {
	k, err := c.workspace()
	if err != nil {
		return nil, err
	}
	return c.control.WorkspaceUsage(ctx, k)
}
