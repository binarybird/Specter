package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"

	"specter/api"
	"specter/client"
)

// objects lists the objects of a kind, which the watch of everything names.
func objects(title, kind, empty string, open func(u *ui, at target, name string) screen) *table {
	return &table{
		title:   title,
		columns: []column{{title: "NAME"}, {title: "PROJECT", auto: true}, {title: "REVISION", right: true, extra: true}},
		empty:   empty,
		local: func(u *ui) (rows []row) {
			for _, o := range u.state.ofKind(u.project, kind) {
				at := target{project: o.Project}
				rows = append(rows, row{id: o.UID, about: at, cells: []string{line(o.Name), line(o.Project), fmt.Sprint(o.Revision)},
					enter: func(u *ui) tea.Cmd { return u.push(open(u, at, o.Name)) }})
			}
			return rows
		},
	}
}

// text opens a text that is there already.
func text(title string, about target, body func(width int) []string) func(*ui) tea.Cmd {
	return func(u *ui) tea.Cmd { return u.push(&reader{title: title, about: about, body: body}) }
}

// asRun are the flags with which a command of specter sees the same.
func asRun(at target) string {
	s := " --project " + at.project
	if at.run != "" {
		s += " --run " + at.run
	}
	return s
}

func size(n int64) string {
	for _, u := range []struct {
		name string
		n    int64
	}{{"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}} {
		if n >= u.n {
			return fmt.Sprintf("%.1f %s", float64(n)/float64(u.n), u.name)
		}
	}
	return fmt.Sprintf("%d B", n)
}

func workspaces() *table {
	return objects("Workspaces", "Workspace", "No workspaces yet. They come with specter apply.", workspace)
}

// workspace lists the parts of a workspace, which depend on its spec. If at
// has a run, all is as that run sees it, with what it has not merged yet.
func workspace(u *ui, at target, name string) screen {
	p := u.client.Project(at.project)
	t := &table{title: line(name), columns: []column{{title: "PART"}, {title: "WHAT IT HOLDS"}}}
	t.load = func(ctx context.Context, _ string) (rows []row, _ string, err error) {
		o, err := p.GetObject(ctx, "Workspace", name)
		if err != nil {
			return nil, "", err
		}
		var spec struct {
			Collections []struct {
				Name string `json:"name"`
			} `json:"collections"`
		}
		json.Unmarshal(o.Spec, &spec) // another form of spec has no collections to show
		add := func(part, what string, open func() screen) {
			rows = append(rows, row{id: part, about: at, cells: []string{line(part), what}, enter: func(u *ui) tea.Cmd { return u.push(open()) }})
		}
		whose := "the files on main"
		if at.run != "" {
			whose = "the files as the run sees them"
			add("changes", "what the run has changed in the files", func() screen {
				return &reader{title: "changes", about: at, load: func(ctx context.Context) (string, error) { return diff(ctx, p, name, client.DiffOptions{Run: at.run}) }}
			})
		}
		add("files", whose, func() screen { return files(p, at, name) })
		add("history", "the commits, and what each changed", func() screen { return history(p, at, name) })
		for _, c := range spec.Collections {
			add("records in "+c.Name, "what agents have noted down", func() screen { return records(p, at, name, c.Name) })
		}
		add("artifacts", "files that never change", func() screen { return artifacts(p, at, name) })
		add("work", "who has claimed or finished what", func() screen { return work(p, at, name) })
		add("size", "how much it holds", func() screen {
			return &reader{title: "size", about: at, load: func(ctx context.Context) (string, error) {
				s, err := p.GetUsage(ctx, name)
				if err != nil {
					return "", err
				}
				return fmt.Sprintf("files      %s of %s, with all history\ncommits    %d\nbranches   %d\nrecords    %d, %s\nartifacts  %d, %s\nwork       %d claimed, %d done\n",
					size(s.Files), s.MaxFiles, s.Commits, s.Branches, s.Records, size(s.RecordBytes), s.Artifacts, size(s.ArtifactBytes), s.Claimed, s.Done), nil
			}}
		})
		return rows, "", nil
	}
	return t
}

func diff(ctx context.Context, p *client.Project, ws string, o client.DiffOptions) (string, error) {
	d, err := p.GetDiff(ctx, ws, o)
	switch {
	case err != nil:
		return "", err
	case d.Text == "":
		return "Nothing was changed.", nil
	case d.More:
		return d.Text + "\n… The rest is left out.", nil
	}
	return d.Text, nil
}

// most is how much of a file is shown.
const most = 1 << 20

// limited keeps the beginning of what is written to it.
type limited struct {
	b    bytes.Buffer // not embedded, because io.Copy would fill it without Write
	more bool
}

func (l *limited) Write(b []byte) (int, error) {
	if room := most - l.b.Len(); len(b) > room {
		l.more = true
		l.b.Write(b[:room])
		return room, io.ErrShortWrite // so that the rest is not sent
	}
	return l.b.Write(b)
}

func files(p *client.Project, at target, ws string) screen {
	return &table{title: "files", columns: []column{{title: "FILE"}, {title: "SIZE", right: true}}, empty: "No files yet. Put some there with specter workspace push " + line(ws) + " DIR",
		load: func(ctx context.Context, _ string) (rows []row, _ string, err error) {
			all, err := p.ListFiles(ctx, ws, client.View{Run: at.run})
			for _, f := range all {
				rows = append(rows, row{id: f.Path, about: at, cells: []string{line(f.Path), size(f.Size)}, enter: func(u *ui) tea.Cmd {
					return u.push(&reader{title: line(f.Path), about: at, load: func(ctx context.Context) (string, error) {
						var b limited
						if err := p.ReadFile(ctx, ws, f.Path, client.View{Run: at.run}, &b); err != nil && !b.more {
							return "", err
						}
						if s := b.b.Bytes(); bytes.IndexByte(s, 0) >= 0 || !b.more && !utf8.Valid(s) {
							return "This is not a text. Save it with: specter workspace cat " + ws + " " + f.Path + asRun(at) + " > FILE", nil
						}
						if b.more {
							return b.b.String() + "\n… This is the first MiB.", nil
						}
						return b.b.String(), nil
					}})
				}})
			}
			return rows, "", err
		}}
}

func history(p *client.Project, at target, ws string) screen {
	return &table{title: "history", columns: []column{{title: "COMMIT"}, {title: "AGE", right: true, extra: true, age: true}, {title: "AUTHOR"}, {title: "MESSAGE"}}, empty: "No commits yet.",
		load: func(ctx context.Context, _ string) (rows []row, _ string, err error) {
			page, err := p.GetHistory(ctx, ws, client.View{Run: at.run})
			if err != nil {
				return nil, "", err
			}
			for i, c := range page.Items {
				before := ""
				if i+1 < len(page.Items) {
					before = page.Items[i+1].Commit
				}
				first, _, _ := strings.Cut(c.Message, "\n")
				id := c.Commit[:min(len(c.Commit), 10)]
				rows = append(rows, row{id: c.Commit, about: at, age: c.Time, cells: []string{line(id), "", line(c.Author), line(first)}, enter: func(u *ui) tea.Cmd {
					return u.push(&reader{title: line(id), about: at, load: func(ctx context.Context) (string, error) {
						if before == "" {
							return c.Message + "\n\nThis is the first commit in the list, so there is nothing to compare it with.", nil
						}
						s, err := diff(ctx, p, ws, client.DiffOptions{Run: at.run, From: before, To: c.Commit})
						return c.Message + "\n\n" + s, err
					}})
				}})
			}
			if page.More {
				rows = append(rows, row{id: "more", head: true, cells: []string{"Older ones: specter workspace log"}})
			}
			return rows, "", nil
		}}
}

func records(p *client.Project, at target, ws, collection string) screen {
	return &table{title: line(collection), columns: []column{{title: "ID"}, {title: "AGE", right: true, extra: true, age: true}, {title: "AUTHOR"}, {title: "DATA"}}, empty: "No records yet.",
		load: func(ctx context.Context, after string) (rows []row, next string, err error) {
			offset := 0
			fmt.Sscan(after, &offset)
			page, err := p.ListRecords(ctx, ws, collection, client.RecordOptions{Run: at.run, Offset: offset})
			if err != nil {
				return nil, "", err
			}
			for _, r := range page.Items {
				body := func(width int) []string {
					return append(facts(width, "id", r.ID, "author", r.Author, "changed by", r.Editor, "task", r.Task, "revision", fmt.Sprint(r.Revision)), part(width, "Data", pretty(r.Data))...)
				}
				rows = append(rows, row{id: r.ID, about: at, age: r.UpdatedAt, cells: []string{line(r.ID), "", line(r.Author), line(string(r.Data))}, detail: body, enter: text(line(r.ID), at, body)})
			}
			if page.More && len(page.Items) > 0 {
				next = fmt.Sprint(offset + len(page.Items))
			}
			return rows, next, nil
		}}
}

func artifacts(p *client.Project, at target, ws string) screen {
	return &table{title: "artifacts", columns: []column{{title: "ID"}, {title: "NAME"}, {title: "TYPE", extra: true}, {title: "SIZE", right: true}, {title: "AGE", right: true, extra: true, age: true}, {title: "AUTHOR"}}, empty: "No artifacts yet.",
		load: func(ctx context.Context, _ string) (rows []row, _ string, err error) {
			all, err := p.ListArtifacts(ctx, ws, at.run)
			for _, a := range all {
				body := func(width int) []string {
					return append(facts(width, "name", a.Name, "type", a.Type, "size", size(a.Size), "author", a.Author, "task", a.Task, "made", a.CreatedAt.Local().Format(time.DateTime), "hash", a.Hash),
						part(width, "To save it", "specter workspace artifact "+ws+" "+a.ID+" -o FILE --project "+at.project)...)
				}
				rows = append(rows, row{id: a.ID, about: at, age: a.CreatedAt, cells: []string{line(a.ID), line(a.Name), line(a.Type), size(a.Size), "", line(a.Author)}, detail: body, enter: text(line(a.ID), at, body)})
			}
			return rows, "", err
		}}
}

func work(p *client.Project, at target, ws string) screen {
	return &table{title: "work", columns: []column{{title: "WORK"}, {title: "STATE", toned: true}, {title: "HOLDER"}, {title: "AGE", right: true, extra: true, age: true}}, empty: "No work was claimed yet.",
		load: func(ctx context.Context, after string) (rows []row, next string, err error) {
			page, err := p.ListWork(ctx, ws, client.WorkOptions{Run: at.run, After: after})
			if err != nil {
				return nil, "", err
			}
			for _, i := range page.Items {
				body := func(width int) []string {
					return append(facts(width, "work", i.Name, "state", i.State, "holder", i.Holder, "task", i.Task), part(width, "Result", i.Result)...)
				}
				rows = append(rows, row{id: i.Name, about: at, age: i.ClaimedAt, cells: []string{line(i.Name), line(i.State), line(i.Holder)}, detail: body, enter: text("work", at, body)})
			}
			if n := len(page.Items); page.More && n > 0 {
				next = page.Items[n-1].Name
			}
			return rows, next, nil
		}}
}

func toolServers() *table {
	return objects("Tool servers", "ToolServer", "No tool servers yet. They come with specter apply.", func(u *ui, at target, name string) screen {
		p := u.client.Project(at.project)
		return &table{title: line(name), columns: []column{{title: "TOOL"}, {title: "STATE", toned: true}, {title: "EFFECT", extra: true}, {title: "DESCRIPTION"}}, empty: "Its tools are not known yet. Look with specter tools test " + line(name),
			load: func(ctx context.Context, _ string) (rows []row, _ string, err error) {
				all, err := p.ListTools(ctx, name)
				for _, s := range all {
					body := func(width int) []string {
						lines := append(facts(width, "tool", s.Name, "state", s.State, "effect", s.Effect), part(width, "Description", s.Description)...)
						if s.Waiting != "" || s.NewSchema != nil {
							lines = append(lines, part(width, "It now says", s.Waiting+"\n"+schema(s.NewSchema))...)
							lines = append(lines, part(width, "To accept that", "specter tools accept "+name+" "+s.Name+" --project "+at.project)...)
						}
						return append(lines, part(width, "Input", schema(s.Schema))...)
					}
					rows = append(rows, row{id: s.Name, about: at, cells: []string{line(s.Name), line(s.State), line(s.Effect), line(s.Description)}, detail: body, enter: text(line(s.Name), at, body)})
				}
				return rows, "", err
			}}
	})
}

func schema(v any) string {
	if v == nil {
		return ""
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return pretty(b)
}

// secrets shows whether keys have a value. The API gives no values.
func secrets() *table {
	return objects("Secrets", "Secret", "No secrets yet. They come with specter apply.", func(u *ui, at target, name string) screen {
		p := u.client.Project(at.project)
		t := &table{title: line(name), columns: []column{{title: "KEY"}, {title: "VALUE", toned: true}}, empty: "It has no keys."}
		t.load = func(ctx context.Context, _ string) (rows []row, _ string, err error) {
			o, err := p.GetObject(ctx, "Secret", name)
			if err != nil {
				return nil, "", err
			}
			var s api.SecretStatus
			if len(o.Status) > 0 {
				if err := json.Unmarshal(o.Status, &s); err != nil {
					return nil, "", err
				}
			}
			body := func(width int) []string {
				lines := facts(width, "used by", strings.Join(s.UsedBy, "\n"))
				for _, c := range s.Conditions {
					state := "yes"
					if !c.Status {
						state = withReason("no", c.Reason)
					}
					lines = append(lines, facts(width, c.Type, state)...)
				}
				return append(lines, part(width, "To set a value", "specter secret set "+name+" KEY --project "+at.project)...)
			}
			for _, k := range slices.Sorted(maps.Keys(s.Keys)) {
				value := "missing"
				if s.Keys[k] {
					value = "set"
				}
				rows = append(rows, row{id: k, about: at, cells: []string{line(k), value}, detail: body, enter: text(line(k), at, body)})
			}
			return rows, "", nil
		}
		return t
	})
}

// audit lists the entries of a run, or of the last day in a project.
func audit(u *ui, project, run string) *table {
	f := client.AuditFilter{Run: run}
	t := &table{title: "Audit of " + line(project), newest: true, empty: "Nothing happened.",
		columns: []column{{title: "TIME"}, {title: "ACTOR"}, {title: "ACTION"}, {title: "OUTCOME", toned: true}, {title: "TARGET"}}}
	if run != "" {
		t.title += "/" + line(run)
	} else {
		f.Since = "24h"
		t.title += " since yesterday"
	}
	p := u.client.Project(project)
	t.load = func(ctx context.Context, after string) (rows []row, next string, err error) {
		f := f
		fmt.Sscan(after, &f.After)
		page, err := p.ListAudit(ctx, f)
		if err != nil {
			return nil, "", err
		}
		for _, e := range page.Items {
			at := target{project: project, run: run}
			b, _ := json.Marshal(e) // it came from JSON
			body := func(width int) []string { return wrap(clean(pretty(b)), width) }
			rows = append(rows, row{id: e.ID, about: at, cells: []string{e.Time.Local().Format(time.DateTime), line(e.Actor.Name), line(e.Action), line(e.Outcome), line(e.Target.Kind + " " + e.Target.Name)},
				detail: body, enter: text(line(e.ID), at, body)})
		}
		if n := len(page.Items); page.More && n > 0 {
			next = fmt.Sprint(page.Items[n-1].Sequence)
		}
		return rows, next, nil
	}
	return t
}
