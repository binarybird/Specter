package ui

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// A row's cells are shown as they are, so they must be clean.
type row struct {
	id     string // which stays the same while the row changes
	cells  []string
	age    time.Time // for the column that shows ages
	about  target
	detail func(width int) []string // beside the list, if there is room
	enter  func(*ui) tea.Cmd
	head   bool // a heading, which cannot be selected
}

type column struct {
	title string
	right bool
	toned bool // has the colour of its state
	age   bool
	auto  bool // hidden if it says the same everywhere
	extra bool // left out first if there is little room
}

// table is a screen with a list. Its rows come from local, which is asked again
// when something changes, from load, a page at a time, or from whoever calls set.
type table struct {
	title   string
	columns []column
	empty   string           // what to say without rows
	nothing func(*ui) string // or what to say instead, if it is not empty
	local   func(*ui) []row
	load    func(ctx context.Context, after string) (rows []row, next string, err error)
	live    bool // load again when a run changes
	newest  bool // load brings the oldest first: show them the other way round, and load all
	banner  func(u *ui, width int) []string
	prefix  string // of the title, such as what it belongs to

	rows, shown  []row
	ready        bool
	words        string
	index, first int
	height       int
	widths       []int
	stamp        string // of what local was asked about

	next     string // the page after what is loaded
	loading  bool
	err      error
	version  int // of the state, when loading began
	loadedAt time.Time
	pause    time.Duration // until it may load again by itself
}

type loaded struct {
	by    *table
	rows  []row
	next  string
	err   error
	fresh bool
	took  time.Duration
}

const (
	pageSize = 500
	mostRows = 20_000
)

func (t *table) name() string {
	s := t.title
	more := ""
	if t.next != "" {
		more = "+"
	}
	switch n := slices.IndexFunc(t.rows, func(r row) bool { return r.head }); {
	case t.words != "":
		s += fmt.Sprintf(" (%d of %d%s: %s)", len(t.shown), len(t.rows), more, line(t.words))
	case t.ready && n < 0 && len(t.rows) > 0:
		s += fmt.Sprintf(" (%d%s)", len(t.rows), more)
	}
	return s
}

func (t *table) close()                   {}
func (t *table) lost() (error, time.Time) { return nil, time.Time{} }
func (t *table) filtered() string         { return t.words }

func (t *table) hints() string {
	s := "↑↓ move · / filter"
	if r := t.current(); r != nil && r.enter != nil {
		s = "Enter open · " + s
	}
	if t.load != nil {
		s += " · r reload"
	}
	return s
}

func (t *table) current() *row {
	if t.index < 0 || t.index >= len(t.shown) || t.shown[t.index].head {
		return nil
	}
	return &t.shown[t.index]
}

func (t *table) target() target {
	if r := t.current(); r != nil {
		return r.about
	}
	return target{}
}

func (t *table) open(u *ui) tea.Cmd {
	if t.load != nil {
		return t.fetch(u, true)
	}
	return nil
}

// set takes new rows, and keeps the selection where it was.
func (t *table) set(rows []row) {
	t.rows, t.ready = rows, true
	t.narrow()
}

func (t *table) narrow() {
	id, at := "", t.index
	if r := t.current(); r != nil {
		id = r.id
	}
	words := strings.Fields(strings.ToLower(t.words))
	t.shown = t.rows
	if len(words) > 0 {
		t.shown = nil
		for _, r := range t.rows {
			text := strings.ToLower(strings.Join(r.cells, " ") + " " + r.about.project + " " + r.about.run)
			if !r.head && !slices.ContainsFunc(words, func(w string) bool { return !strings.Contains(text, w) }) {
				t.shown = append(t.shown, r)
			}
		}
	}
	t.index = at
	if id != "" {
		if i := slices.IndexFunc(t.shown, func(r row) bool { return r.id == id }); i >= 0 {
			t.index = i
		}
	}
	t.index = max(0, min(t.index, len(t.shown)-1))
	t.move(0)
}

// move goes some rows down or up, and past headings.
func (t *table) move(by int) {
	t.index = max(0, min(t.index+by, len(t.shown)-1))
	step := 1
	if by < 0 {
		step = -1
	}
	for _, step := range []int{step, -step} {
		for i := t.index; i >= 0 && i < len(t.shown); i += step {
			if !t.shown[i].head {
				t.index = i
				return
			}
		}
	}
}

// refresh asks local again if what it depends on has changed.
func (t *table) refresh(u *ui) {
	if t.local == nil || !u.state.ready {
		return
	}
	if stamp := fmt.Sprint(u.state.version, " ", u.project); stamp != t.stamp {
		t.stamp = stamp
		t.set(t.local(u))
	}
}

func (t *table) fetch(u *ui, fresh bool) tea.Cmd {
	if t.loading || t.load == nil {
		return nil
	}
	t.loading, t.version = true, u.state.version
	ctx, load, after, least := u.ctx, t.load, t.next, 0
	if fresh {
		after, least = "", len(t.rows)
	}
	all := t.newest
	return func() tea.Msg {
		began := time.Now()
		m := loaded{by: t, fresh: fresh, next: after}
		for {
			var rows []row
			if rows, m.next, m.err = load(ctx, m.next); m.err != nil {
				break
			}
			if m.rows = append(m.rows, rows...); m.next == "" || len(m.rows) >= mostRows || !all && len(m.rows) >= least {
				break
			}
		}
		m.took = time.Since(began)
		return m
	}
}

func (t *table) update(u *ui, m tea.Msg) tea.Cmd {
	switch m := m.(type) {
	case loaded:
		if m.by != t {
			return nil
		}
		t.loading, t.err, t.loadedAt, t.pause = false, m.err, u.now(), max(2*time.Second, 10*m.took)
		if m.err != nil {
			return nil
		}
		if t.next = m.next; t.newest {
			slices.Reverse(m.rows)
		}
		if !m.fresh {
			m.rows = append(slices.Clip(t.rows), m.rows...)
		}
		t.set(m.rows)
		return t.more(u)
	case tick:
		old := t.live && t.version != u.state.version || temporary(t.err)
		if old && t.load != nil && u.now().Sub(t.loadedAt) >= t.pause {
			return t.fetch(u, true)
		}
	}
	return nil
}

// more loads the next page if the user gets near it, or looks for something
// that may be on it.
func (t *table) more(u *ui) tea.Cmd {
	if t.next == "" || len(t.rows) >= mostRows || t.err != nil || t.words == "" && t.index+50 < len(t.shown) {
		return nil
	}
	return t.fetch(u, false)
}

func (t *table) filter(u *ui, words string) tea.Cmd {
	t.words = words
	t.narrow()
	return t.more(u)
}

func (t *table) key(u *ui, k string) tea.Cmd {
	t.refresh(u)
	page := max(1, t.height-1)
	switch k {
	case "down", "j":
		t.move(1)
	case "up", "k":
		t.move(-1)
	case "pgdown", "ctrl+d", "space":
		t.move(page)
	case "pgup", "ctrl+u":
		t.move(-page)
	case "home", "g":
		t.move(-len(t.shown))
	case "end", "G":
		t.move(len(t.shown))
	case "r":
		return t.fetch(u, true)
	case "enter", "right", "l":
		if r := t.current(); r != nil && r.enter != nil {
			return r.enter(u)
		}
	}
	return t.more(u)
}

func (t *table) view(u *ui, width, height int) (lines []string) {
	t.refresh(u)
	if t.banner != nil {
		lines = t.banner(u, width)
		lines = lines[:min(len(lines), height/2)]
	}
	if t.err != nil {
		lines = append(lines, red.Render(fit(line(t.err.Error()), width)))
	}
	height -= len(lines)
	if len(t.shown) == 0 {
		switch {
		case !t.ready && t.err == nil:
			return append(lines, "", faint.Render("  Loading…"))
		case t.ready && t.words != "":
			return append(lines, "", faint.Render(fit("  Nothing matches. Esc shows all.", width)))
		case t.ready:
			why := t.empty
			if t.nothing != nil {
				why = cmp.Or(t.nothing(u), why)
			}
			for _, l := range wrap(why, width-2) {
				lines = append(lines, faint.Render("  "+l))
			}
		}
		return lines
	}
	t.height = max(1, height-1)
	t.first = max(0, min(t.first, t.index, len(t.shown)-t.height))
	t.first = max(t.first, t.index-t.height+1)
	if t.height > 1 && t.first > 0 && t.first == t.index && t.shown[t.first-1].head {
		t.first-- // the heading of what is selected
	}
	rows := t.shown[t.first:min(len(t.shown), t.first+t.height)]

	detail := 0
	r := t.current()
	if width >= 90 && r != nil && r.detail != nil {
		detail = width * 2 / 5
	}
	list := t.list(u, rows, width-detail)
	if detail > 0 {
		side := r.detail(detail - 3)
		for i := range max(len(list), min(height, len(side))) {
			if i == len(list) {
				list = append(list, strings.Repeat(" ", width-detail))
			}
			if list[i] += faint.Render(" │ "); i < len(side) {
				list[i] += ansi.Truncate(side[i], detail-3, "…")
			}
		}
	}
	return append(lines, list...)
}

// list gives the titles and rows, each exactly as wide as asked.
func (t *table) list(u *ui, rows []row, width int) []string {
	cell := func(r row, i int) string {
		if t.columns[i].age {
			if r.age.IsZero() {
				return ""
			}
			return short(u.now().Sub(r.age))
		}
		if i < len(r.cells) {
			return r.cells[i]
		}
		return ""
	}
	show := make([]bool, len(t.columns))
	if len(t.widths) != len(t.columns) {
		t.widths = make([]int, len(t.columns))
	}
	total := 0
	for i, c := range t.columns {
		show[i] = !c.auto || slices.ContainsFunc(t.rows, func(r row) bool { return !r.head && !t.rows[0].head && r.cells[i] != t.rows[0].cells[i] })
		if !show[i] {
			continue
		}
		t.widths[i] = max(t.widths[i], ansi.StringWidth(c.title)) // never less, so that scrolling does not move columns
		for _, r := range rows {
			if !r.head {
				t.widths[i] = max(t.widths[i], ansi.StringWidth(cell(r, i)))
			}
		}
		total += t.widths[i] + 2
	}
	widths := slices.Clone(t.widths)
	shrink := func(least int) {
		for total > width {
			widest := -1
			for i := range widths {
				if show[i] && (widest < 0 || widths[i] > widths[widest]) {
					widest = i
				}
			}
			if widest < 0 || widths[widest] <= least {
				return
			}
			widths[widest]--
			total--
		}
	}
	shrink(16)
	for i := len(show) - 1; i > 0 && total > width; i-- {
		if show[i] && t.columns[i].extra {
			show[i] = false
			total -= widths[i] + 2
		}
	}
	shrink(4)
	join := func(text func(i int) string, toned bool) string {
		var b strings.Builder
		for i, c := range t.columns {
			if !show[i] {
				continue
			}
			s := text(i)
			if c.right && ansi.StringWidth(s) < widths[i] {
				s = strings.Repeat(" ", widths[i]-ansi.StringWidth(s)) + s
			}
			if s = fit(s, widths[i]); c.toned && toned {
				state, _, _ := strings.Cut(strings.TrimSpace(s), " ")
				s = tone(strings.Trim(state, ":,…")).Render(s)
			}
			b.WriteString(" " + s + " ")
		}
		return fit(b.String(), width)
	}
	lines := []string{faint.Render(join(func(i int) string { return t.columns[i].title }, false))}
	for i, r := range rows {
		switch {
		case r.head:
			lines = append(lines, bold.Render(fit(" "+r.cells[0], width)))
		case t.first+i == t.index:
			lines = append(lines, chosen.Render(join(func(i int) string { return cell(r, i) }, false)))
		default:
			lines = append(lines, join(func(i int) string { return cell(r, i) }, true))
		}
	}
	return lines
}

// facts writes names and values below each other, and leaves out empty values.
func facts(width int, pairs ...string) (lines []string) {
	const label = 10
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			continue
		}
		for n, l := range wrap(clean(pairs[i+1]), width-label) {
			name := ""
			if n == 0 {
				name = pairs[i]
			}
			lines = append(lines, faint.Render(fit(name, label))+l)
		}
	}
	return lines
}

// part is a longer text below its title.
func part(width int, title, text string) []string {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	return append([]string{"", bold.Render(title)}, wrap(strings.TrimRight(clean(text), "\n"), width)...)
}
