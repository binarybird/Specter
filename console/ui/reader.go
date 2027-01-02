package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// scroller is the place in a long text.
type scroller struct {
	top, most, page int
	end             bool // stay at the end
}

func (s *scroller) key(k string) {
	switch k {
	case "down", "j":
		s.top++
	case "up", "k":
		s.top--
	case "pgdown", "ctrl+d", "space":
		s.top += max(1, s.page-1)
	case "pgup", "ctrl+u":
		s.top -= max(1, s.page-1)
	case "home", "g":
		s.top = 0
	case "end", "G":
		s.top = s.most
	default:
		return
	}
	s.top = max(0, min(s.top, s.most))
	s.end = s.top == s.most && k != "up" && k != "k" && k != "pgup" && k != "ctrl+u" && k != "home" && k != "g"
}

// window says which lines to show. It does not forget a place that is missing
// only for a moment.
func (s *scroller) window(lines, height int) (from, to int) {
	s.page, s.most = height, max(0, lines-height)
	from = min(s.top, s.most)
	if s.end {
		s.top, from = s.most, s.most
	}
	return from, min(lines, from+height)
}

func (s *scroller) place() string {
	if s.most == 0 {
		return ""
	}
	return fmt.Sprintf(" %d%%", 100*min(s.top, s.most)/s.most)
}

// reader is a screen with a text.
type reader struct {
	title string
	about target
	body  func(width int) []string              // what to show now
	load  func(context.Context) (string, error) // or where the text comes from

	text    string
	loading bool
	err     error
	failed  time.Time
	scroll  scroller
	width   int
	lines   []string // of a text that was loaded, at this width
}

type read struct {
	by   *reader
	text string
	err  error
}

func (r *reader) name() string             { return r.title + r.scroll.place() }
func (r *reader) close()                   {}
func (r *reader) target() target           { return r.about }
func (r *reader) lost() (error, time.Time) { return nil, time.Time{} }

func (r *reader) hints() string {
	if r.load != nil {
		return "↑↓ scroll · Esc back · r reload"
	}
	return "↑↓ scroll · Esc back"
}

func (r *reader) open(u *ui) tea.Cmd {
	if r.load == nil {
		return nil
	}
	r.loading = true
	ctx, load := u.ctx, r.load
	return func() tea.Msg {
		text, err := load(ctx)
		return read{r, text, err}
	}
}

func (r *reader) update(u *ui, m tea.Msg) tea.Cmd {
	if m, ok := m.(read); ok && m.by == r {
		r.loading, r.text, r.err, r.lines, r.failed = false, clean(m.text), m.err, nil, u.now()
	}
	if _, ok := m.(tick); ok && temporary(r.err) && !r.loading && u.now().Sub(r.failed) >= again {
		return r.open(u)
	}
	return nil
}

func (r *reader) key(u *ui, k string) tea.Cmd {
	if k == "r" && !r.loading {
		return r.open(u)
	}
	r.scroll.key(k)
	return nil
}

func (r *reader) view(_ *ui, width, height int) []string {
	lines := r.lines
	switch {
	case r.err != nil:
		lines = wrap(line(r.err.Error()), width)
	case r.loading:
		lines = []string{"", faint.Render("  Loading…")}
	case r.body != nil:
		lines = r.body(width)
	case lines == nil || r.width != width:
		lines = wrap(strings.TrimRight(r.text, "\n"), width)
		r.lines, r.width = lines, width
	}
	from, to := r.scroll.window(len(lines), height)
	return lines[from:to]
}
