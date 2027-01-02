package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"specter/api"
	"specter/client"
)

// transcript is what an agent was told, said and did, as it grows.
type transcript struct {
	at   target
	feed *feed[api.TurnEvent]
	talk
	fresh  *talk // takes what is told after a reset, until all of it is
	ready  bool
	gone   bool
	all    bool // of long tool results
	scroll scroller
	width  int // for which the turns were drawn last, like long
	long   bool
}

type talk struct {
	entries []*entry
	places  map[string]int // by conversation and number
}

type entry struct {
	api.TurnEvent
	head  bool // it begins another conversation than the one before
	width int
	all   bool
	lines []string // at this width
}

func (t *talk) add(e api.TurnEvent) {
	if t.places == nil {
		t.places = map[string]int{}
	}
	id := fmt.Sprint(e.Conversation, " ", e.Number)
	if i, ok := t.places[id]; ok {
		t.entries[i] = &entry{TurnEvent: e, head: t.entries[i].head}
		return
	}
	n := len(t.entries)
	t.places[id] = n
	t.entries = append(t.entries, &entry{TurnEvent: e, head: n == 0 || t.entries[n-1].Conversation != e.Conversation})
}

func newTranscript(at target) *transcript {
	return &transcript{at: at, scroll: scroller{end: true}}
}

func (t *transcript) open(u *ui) tea.Cmd {
	p := u.client.Project(t.at.project)
	t.feed = follow(u.ctx, func(ctx context.Context, o client.WatchOptions, fn func(api.TurnEvent) error) error {
		return p.WatchTranscript(ctx, t.at.run, t.at.agent, o, fn)
	})
	return t.feed.next()
}

func (t *transcript) close()                   { t.feed.close() }
func (t *transcript) target() target           { return t.at }
func (t *transcript) lost() (error, time.Time) { return t.feed.lost, t.feed.since }

func (t *transcript) name() string {
	if t.scroll.end {
		return line(t.at.agent) + " (following)"
	}
	return line(t.at.agent) + t.scroll.place()
}

func (t *transcript) hints() string {
	s := "↑↓ scroll · x long results · @ message"
	if !t.scroll.end {
		s = "G follow · " + s
	}
	return s
}

func (t *transcript) update(u *ui, m tea.Msg) tea.Cmd {
	f, ok := m.(fed[api.TurnEvent])
	if !ok || f.from != t.feed {
		return nil
	}
	t.feed.take(f.news, u.now(), func(e api.TurnEvent) {
		at := &t.talk
		if t.fresh != nil {
			at = t.fresh
		}
		switch {
		case e.Type == api.EventReset:
			t.fresh = &talk{}
		case e.Type == api.EventBookmark:
			if t.ready = true; t.fresh != nil {
				t.talk, t.fresh = *t.fresh, nil
			}
		case e.Type == api.EventDeleted:
			t.gone = true
		case e.Turn != nil:
			at.add(e)
		}
	})
	return t.feed.next()
}

func (t *transcript) key(_ *ui, k string) tea.Cmd {
	if k == "x" {
		t.all = !t.all
	}
	t.scroll.key(k)
	return nil
}

func (t *transcript) view(_ *ui, width, height int) (lines []string) {
	switch {
	case t.feed.end != nil:
		lines = append(lines, red.Render(fit(line(t.feed.end.Error()), width)))
	case t.gone:
		lines = append(lines, red.Render("This run was deleted."))
	case !t.ready:
		lines = append(lines, "", faint.Render("  Loading…"))
	case len(t.entries) == 0:
		lines = append(lines, "", faint.Render("  Nothing yet. What the agent does appears here."))
	}
	// Turns that get another height must not move the reader to another turn.
	moved := !t.scroll.end && (t.width != width || t.long != t.all)
	top, within := 0, t.scroll.top
	for moved && top < len(t.entries)-1 && within >= len(t.entries[top].lines) {
		within -= len(t.entries[top].lines)
		top++
	}
	t.width, t.long = width, t.all
	total := 0
	for i, e := range t.entries {
		e.draw(width, t.all)
		if moved && i == top {
			t.scroll.top = total + max(0, min(within, len(e.lines)-1))
		}
		total += len(e.lines)
	}
	from, to := t.scroll.window(total, max(1, height-len(lines)))
	at := 0
	for _, e := range t.entries {
		if n := len(e.lines); at < to && at+n > from {
			lines = append(lines, e.lines[max(0, from-at):min(n, to-at)]...)
		}
		at += len(e.lines)
	}
	return lines
}

// fewLines is how much of a tool result is shown at first.
const fewLines = 12

// draw makes the lines of a turn, unless they are made already.
func (e *entry) draw(width int, all bool) {
	if e.lines != nil && e.width == width && e.all == all {
		return
	}
	e.width, e.all, e.lines = width, all, []string{}
	add := func(indent string, style interface{ Render(...string) string }, text string) {
		for _, l := range wrap(strings.Trim(clean(text), "\n"), width-len(indent)) {
			e.lines = append(e.lines, indent+style.Render(l))
		}
	}
	if e.head {
		title := e.Kind
		if e.Task != "" {
			title += " " + e.Task
		}
		e.lines = append(e.lines, cyan.Render(ansi.Truncate("── "+line(title)+" "+strings.Repeat("─", width), width, "")), "")
	}
	turn := e.Turn
	if turn.Summary {
		add("", faint, "Summary of everything before, which the model sees instead:")
	}
	if turn.Text != "" {
		switch turn.Role {
		case "user":
			add("  ", yellow, turn.Text)
		default:
			add("", plain, turn.Text)
		}
	}
	if turn.Cut {
		add("", yellow, "The reply was too long, and was cut off here.")
	}
	for _, c := range turn.ToolCalls {
		args := clean(c.Args)
		if !all {
			args = line(args)
			args = fit(args, min(len(args), max(10, 2*width)))
		}
		add("  ", cyan, "→ "+line(c.Name)+" "+strings.TrimSpace(args))
	}
	for _, r := range turn.ToolResults {
		if r.Error != "" {
			add("    ", red, r.Error)
		}
		before := len(e.lines)
		if r.Text != "" {
			add("    ", faint, r.Text)
		}
		if more := len(e.lines) - before - fewLines; !all && more > 1 {
			e.lines = append(e.lines[:before+fewLines], "    "+faint.Render(fmt.Sprintf("… %d more lines (x shows them)", more)))
		}
		for _, i := range r.Images {
			add("    ", faint, "[a picture, "+i.Type+"]")
		}
	}
	e.lines = append(e.lines, "")
}
