// Package ui is the console: a stack of screens over what the API tells, and a
// prompt. It uses only the packages api and client, as any other console could.
package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"specter/api"
	"specter/client"
)

// target is what a command is about. Empty parts are not chosen.
type target struct{ project, run, agent, task string }

// screen is what fills the middle of the terminal.
type screen interface {
	name() string
	open(*ui) tea.Cmd
	close()
	update(*ui, tea.Msg) tea.Cmd // for everything but keys
	key(*ui, string) tea.Cmd
	view(u *ui, width, height int) []string
	target() target                    // of what is selected
	lost() (cause error, at time.Time) // its own connection
	hints() string
}

// filterable is a screen with a list that one can narrow down.
type filterable interface {
	filter(*ui, string) tea.Cmd
}

type ui struct {
	ctx      context.Context
	client   *client.Client
	features []string
	now      func() time.Time

	width, height int
	state         *state
	feed          *feed[api.Event]
	project       string // all if empty
	stack         []screen

	prompt  prompt
	asking  *question
	pending int // changes without an answer so far
	said    string
	bad     bool // what was said is an error
	saidAt  time.Time
}

// question is asked before a change. Only y means yes.
type question struct {
	text string
	yes  func() tea.Cmd
}

type tick time.Time

// done is the answer to a change that the user asked for.
type done struct {
	text string
	err  error
	from screen // that was on top when it was asked for
	show screen // instead, if from is still there
}

func newUI(ctx context.Context, c *client.Client, v *api.Version, project string) *ui {
	return &ui{ctx: ctx, client: c, features: v.Features, now: time.Now, state: newState(), project: project, prompt: newPrompt(), width: 80, height: 24}
}

// Run shows the console until the user leaves it.
func Run(ctx context.Context, c *client.Client, project string, in, out *os.File) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	v, err := c.GetVersion(ctx)
	if err != nil {
		return err
	}
	if !slices.Contains(v.Features, "watch") {
		return fmt.Errorf("Specter at %s is version %s, which cannot tell what changes. Update it to use the console", c.Server(), line(v.Version))
	}
	_, err = tea.NewProgram(newUI(ctx, c, v, project), tea.WithContext(ctx), tea.WithInput(in), tea.WithOutput(out)).Run()
	if errors.Is(err, tea.ErrInterrupted) {
		return nil
	}
	return err
}

func (u *ui) Init() tea.Cmd {
	u.feed = follow(u.ctx, func(ctx context.Context, o client.WatchOptions, fn func(api.Event) error) error {
		return u.client.WatchAll(ctx, o, fn)
	})
	return tea.Batch(u.feed.next(), u.push(newRuns()), second())
}

func second() tea.Cmd { return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tick(t) }) }

func (u *ui) top() screen { return u.stack[len(u.stack)-1] }

func (u *ui) push(s screen) tea.Cmd {
	u.stack = append(u.stack, s)
	return s.open(u)
}

// home closes everything but the list of runs, and opens another screen on it.
func (u *ui) home(s screen) tea.Cmd {
	for len(u.stack) > 1 {
		u.pop()
	}
	if f, ok := u.top().(filterable); ok {
		f.filter(u, "") // the runs are all there, so there is nothing to load
	}
	if s == nil {
		return nil
	}
	return u.push(s)
}

func (u *ui) pop() {
	if n := len(u.stack) - 1; n > 0 {
		u.stack[n].close()
		u.stack = u.stack[:n]
	}
}

func (u *ui) say(text string, err error) {
	u.said, u.bad, u.saidAt = line(text), err != nil, u.now()
	if err != nil {
		u.said = line(err.Error())
	}
}

// act makes a change in the background, and says how it went.
func (u *ui) act(doing string, fn func(context.Context) (string, screen, error)) tea.Cmd {
	u.pending++
	u.say(doing, nil)
	from, ctx := u.top(), u.ctx
	return func() tea.Msg {
		text, show, err := fn(ctx)
		return done{text, err, from, show}
	}
}

func (u *ui) Update(m tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd
	switch m := m.(type) {
	case tea.WindowSizeMsg:
		u.width, u.height = m.Width, m.Height
		return u, nil
	case tea.KeyPressMsg:
		return u, u.press(m)
	case tea.PasteMsg:
		return u, u.paste(m)
	case fed[api.Event]:
		if m.from != u.feed {
			return u, nil
		}
		u.feed.take(m.news, u.now(), u.state.apply)
		return u, u.feed.next()
	case tick:
		if u.said != "" && !u.bad && u.pending == 0 && u.now().Sub(u.saidAt) > 10*time.Second {
			u.said = ""
		}
		cmds = append(cmds, second())
	case done:
		u.pending--
		if u.say(m.text, m.err); m.err == nil && m.show != nil && u.top() == m.from && !u.prompt.open() && u.asking == nil {
			cmds = append(cmds, u.push(m.show))
		}
		return u, tea.Batch(cmds...)
	}
	for _, s := range slices.Clone(u.stack) {
		cmds = append(cmds, s.update(u, m))
	}
	return u, tea.Batch(cmds...)
}

func (u *ui) press(m tea.KeyPressMsg) tea.Cmd {
	k := m.String()
	if q := u.asking; q != nil {
		agreed := k == "y" || k == "Y"
		if _, whole := u.question(); agreed && !whole {
			return nil // nobody agrees to what they cannot read
		}
		if u.asking = nil; agreed {
			return q.yes()
		}
		u.say("Nothing was changed.", nil)
		return nil
	}
	if u.prompt.open() {
		return u.typed(m, k)
	}
	if u.bad && u.pending == 0 {
		u.said, u.bad = "", false
	}
	switch k {
	case "ctrl+c", "q":
		if u.pending > 0 {
			u.asking = &question{"Specter has not answered yet, so the last change may not happen. Leave anyway?", func() tea.Cmd { return tea.Quit }}
			return nil
		}
		return tea.Quit
	case ":", "/", "@", "tab":
		return u.start(k)
	case "?":
		return u.push(newHelp())
	case "esc", "left", "h", "backspace":
		if f, ok := u.top().(interface{ filtered() string }); ok && f.filtered() != "" && k == "esc" {
			return u.top().(filterable).filter(u, "")
		}
		u.pop()
		return nil
	}
	return u.top().key(u, k)
}

func (u *ui) View() tea.View {
	v := tea.NewView("")
	v.AltScreen = true
	v.WindowTitle = "specter"
	if u.width < 40 || u.height < 8 {
		lines := make([]string, max(1, u.height))
		lines[0] = fit("The terminal is too small: 40 by 8 is the least.", u.width)
		v.Content = strings.Join(lines, "\n")
		return v
	}
	bottom, cursor := u.bottom()
	body := u.height - 2 - len(bottom)
	cause, at := u.lost()
	lines := []string{u.header(cause, at), u.path()}
	if body > 0 {
		lines = append(lines, u.top().view(u, u.width, body)...)
	}
	lines = lines[:min(len(lines), 2+body)]
	for len(lines) < 2+body {
		lines = append(lines, "")
	}
	for i := range lines {
		if i >= 2 {
			if cause != nil {
				lines[i] = faint.Render(ansi.Strip(lines[i]))
			}
			lines[i] = ansi.Truncate(lines[i], u.width, "")
		}
	}
	v.Content = strings.Join(append(lines, bottom...), "\n")
	if cursor >= 0 {
		v.Cursor = tea.NewCursor(min(cursor, u.width-1), u.height-1)
	}
	return v
}

// lost says why what is shown may be old.
func (u *ui) lost() (error, time.Time) {
	if u.feed != nil && u.feed.end != nil {
		return u.feed.end, u.now()
	}
	if u.feed != nil && u.feed.lost != nil {
		return u.feed.lost, u.feed.since
	}
	return u.top().lost()
}

func (u *ui) header(cause error, at time.Time) string {
	where := "all projects"
	if u.project != "" {
		where = "project " + u.project
	}
	running, active, tokens := 0, 0, int64(0)
	for _, r := range u.state.runs {
		if u.project != "" && r.Project != u.project {
			continue
		}
		if r.Phase == "Running" {
			running++
		}
		active += r.Agents.Active
		tokens += r.Used.Tokens
	}
	right, style := "● live", green
	switch {
	case u.feed.end != nil:
		right, style = "● refused: "+line(cause.Error()), red
	case cause != nil:
		right, style = "● connection lost for "+short(u.now().Sub(at))+", trying again", red
	case !u.state.ready:
		right, style = "● loading", yellow
	}
	right = ansi.Truncate(right, u.width-10, "…")
	left := bold.Render("specter") + "  " + where
	if u.state.ready {
		left += faint.Render(fmt.Sprintf("  %d running · %s active · %s tokens", running, plural(active, "agent"), count(tokens)))
	}
	return fit(left, u.width-ansi.StringWidth(right)-1) + " " + style.Render(right)
}

func (u *ui) path() string {
	var names []string
	for _, s := range u.stack {
		names = append(names, s.name())
	}
	s := strings.Join(names, " › ")
	if extra := ansi.StringWidth(s) - u.width; extra > 0 { // the end matters most
		s = ansi.TruncateLeft(s, extra+1, "…")
	}
	return cyan.Render(ansi.Truncate(s, u.width, "")) // a wide character may have been cut in half
}

// question is what is asked, and whether all of it fits the terminal.
func (u *ui) question() (lines []string, whole bool) {
	lines = wrap(line(u.asking.text), u.width)
	if room := u.height - 3; len(lines) > room {
		lines = append(lines[:room-1], "…")
		return lines, false
	}
	return lines, true
}

// bottom is what was said, and the prompt, a question or the keys. cursor is
// where to type in the last line, or -1.
func (u *ui) bottom() (lines []string, cursor int) {
	most := max(1, u.height/3)
	some := func(s string, style interface{ Render(...string) string }) {
		for i, l := range wrap(s, u.width) {
			if i < most {
				lines = append(lines, style.Render(l))
			}
		}
	}
	if u.asking != nil {
		text, whole := u.question()
		for _, l := range text {
			lines = append(lines, yellow.Render(l))
		}
		if !whole {
			return append(lines, bold.Render(ansi.Truncate("Make the terminal larger, or n = no", u.width, ""))), -1
		}
		return append(lines, bold.Render("y = yes, any other key = no")), -1
	}
	if u.said != "" {
		style := plain
		if u.bad {
			style = red
		}
		some(u.said, style)
	}
	if u.prompt.open() {
		text, at := u.prompt.view(u.width)
		return append(lines, text), at
	}
	return append(lines, faint.Render(ansi.Truncate(u.top().hints()+" · : command · ? help · q quit", u.width, "…"))), -1
}
