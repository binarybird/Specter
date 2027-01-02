package server

import (
	"context"
	"strconv"
	"strings"
	"unicode/utf8"

	"specter/api"
	"specter/internal/control"
	"specter/internal/spec"
)

// fleet reads what a list across projects is asked for.
func (c *call) fleet() (control.FleetFilter, error) {
	q := c.URL.Query()
	f := control.FleetFilter{Project: q.Get("project"), Run: q.Get("run"), Phase: q.Get("phase"), State: q.Get("state"), Word: q.Get("word"), After: q.Get("after")}
	for name := range q {
		if text := q.Get(name); !utf8.ValidString(text) || strings.Contains(text, "\x00") {
			return f, invalid(name + " is not a text")
		}
	}
	for name, value := range map[string]string{"project": f.Project, "run": f.Run} {
		if value != "" && !spec.ValidName(value) {
			return f, invalid(name + " is not a name")
		}
	}
	if q.Has("limit") {
		var err error
		if f.Limit, err = strconv.Atoi(q.Get("limit")); err != nil || f.Limit < 1 || f.Limit > control.MaxPage {
			return f, invalid("limit must be a number from 1 to " + strconv.Itoa(control.MaxPage))
		}
	}
	return f, nil
}

func listProjects(ctx context.Context, c *call) (any, error) {
	all, err := c.control.Projects(ctx)
	return listOf(all), err
}

func listRuns(ctx context.Context, c *call) (any, error) { return fleetPage(ctx, c, c.control.Runs) }

func listAgents(ctx context.Context, c *call) (any, error) {
	return fleetPage(ctx, c, c.control.Agents)
}

func fleetPage[T any](ctx context.Context, c *call, list func(context.Context, control.FleetFilter) ([]T, string, error)) (any, error) {
	f, err := c.fleet()
	if err != nil {
		return nil, err
	}
	all, next, err := list(ctx, f)
	return api.Page[T]{Items: listOf(all).Items, More: next != "", Next: next}, err
}
