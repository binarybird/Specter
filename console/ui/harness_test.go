package ui

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"specter/api"
	"specter/client"
)

// world is a small server that speaks the API. Its watches begin with what
// first gives, and go on with what tell is given.
type world struct {
	t     *testing.T
	s     *httptest.Server
	mu    sync.Mutex
	first map[string][]any                      // the events of a new watch, by path
	get   map[string]func(*http.Request) any    // other answers, by path
	raw   map[string]func(*http.Request) string // and those that are no JSON
	open  map[string][]chan any
	calls []string // what was asked to change, with the body
	deny  map[string]*api.Error
	asked map[string]int
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, first: map[string][]any{"/v1/watch": nil}, get: map[string]func(*http.Request) any{}, raw: map[string]func(*http.Request) string{}, open: map[string][]chan any{}, deny: map[string]*api.Error{}, asked: map[string]int{}}
	w.get["/v1/version"] = func(*http.Request) any {
		return api.Version{Version: "1", API: "v1", Features: []string{"watch", "operator-messages"}}
	}
	w.s = httptest.NewServer(w)
	t.Cleanup(func() { w.s.CloseClientConnections(); w.s.Close() })
	return w
}

func (w *world) ServeHTTP(out http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	body, _ := io.ReadAll(r.Body)
	w.mu.Lock()
	w.asked[path]++
	if e := w.deny[path]; e != nil {
		w.mu.Unlock()
		out.WriteHeader(400)
		json.NewEncoder(out).Encode(e)
		return
	}
	if r.Method != http.MethodGet {
		w.calls = append(w.calls, strings.TrimSpace(r.Method+" "+strings.TrimPrefix(path, "/v1/projects/")+" "+string(body)))
	}
	first, watched := w.first[path]
	answer := w.get[path]
	if !watched {
		w.mu.Unlock()
		switch {
		case w.raw[path] != nil:
			io.WriteString(out, w.raw[path](r))
		case answer != nil:
			json.NewEncoder(out).Encode(answer(r))
		case r.Method != http.MethodGet:
			io.WriteString(out, "{}")
		default:
			out.WriteHeader(404)
			json.NewEncoder(out).Encode(api.Error{Code: api.NotFound, Message: "there is no " + path, Retry: api.RetryNo})
		}
		return
	}
	ch := make(chan any, 10_000)
	w.open[path] = append(w.open[path], ch)
	w.mu.Unlock()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.open[path] = slices.DeleteFunc(w.open[path], func(c chan any) bool { return c == ch })
	}()
	lines := json.NewEncoder(out)
	mark := map[string]string{"type": api.EventBookmark, "position": "p"}
	lines.Encode(map[string]string{"type": api.EventReset})
	for _, e := range first {
		lines.Encode(e)
	}
	lines.Encode(mark)
	out.(http.Flusher).Flush()
	for {
		select {
		case e := <-ch:
			lines.Encode(e)
			lines.Encode(mark)
			out.(http.Flusher).Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// tell sends an event to all watches of a path.
func (w *world) tell(path string, e any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, ch := range w.open[path] {
		ch <- e
	}
}

func (w *world) watches(path string) int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.open[path])
}

func (w *world) changes() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.calls)
}

func (w *world) set(fn func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	fn()
}

// terminal runs the console without a terminal: it does what Bubble Tea does,
// one message at a time.
type terminal struct {
	t    *testing.T
	u    *ui
	msgs chan tea.Msg
	quit bool
}

func (w *world) console(project string, width, height int) *terminal {
	w.t.Helper()
	c := client.New(w.s.URL, "tok")
	v, err := c.GetVersion(w.t.Context())
	if err != nil {
		w.t.Fatal(err)
	}
	term := &terminal{t: w.t, u: newUI(w.t.Context(), c, v, project), msgs: make(chan tea.Msg, 10_000)}
	term.do(term.u.Init())
	term.send(tea.WindowSizeMsg{Width: width, Height: height})
	return term
}

func (x *terminal) do(cmd tea.Cmd) {
	if cmd != nil {
		go func() { x.msgs <- cmd() }()
	}
}

func (x *terminal) send(m tea.Msg) {
	switch m := m.(type) {
	case nil:
		return
	case tea.BatchMsg:
		for _, c := range m {
			x.do(c)
		}
		return
	case tea.QuitMsg:
		x.quit = true
		return
	}
	_, cmd := x.u.Update(m)
	x.do(cmd)
}

// screen is what one sees, and checks that it fits the terminal.
func (x *terminal) screen() string {
	x.t.Helper()
	s := x.u.View().Content
	all := strings.Split(s, "\n")
	if len(all) != x.u.height {
		x.t.Fatalf("%d lines in a terminal of %d:\n%s", len(all), x.u.height, ansi.Strip(s))
	}
	for _, l := range all {
		if got := ansi.StringWidth(l); got > x.u.width {
			x.t.Fatalf("a line is %d wide, in a terminal of %d:\n%s", got, x.u.width, ansi.Strip(l))
		}
	}
	return ansi.Strip(s)
}

func (x *terminal) until(what string, ok func() bool) {
	x.t.Helper()
	for end := time.After(10 * time.Second); !ok(); {
		select {
		case m := <-x.msgs:
			x.send(m)
		case <-time.After(20 * time.Millisecond):
		case <-end:
			x.t.Fatalf("never %s:\n%s", what, x.screen())
		}
	}
}

// shows waits until all of these are on the screen.
func (x *terminal) shows(parts ...string) {
	x.t.Helper()
	for _, p := range parts {
		x.until(fmt.Sprintf("shows %q", p), func() bool { return strings.Contains(x.screen(), p) })
	}
}

func (x *terminal) lacks(parts ...string) {
	x.t.Helper()
	for _, p := range parts {
		x.until(fmt.Sprintf("hides %q", p), func() bool { return !strings.Contains(x.screen(), p) })
	}
}

var codes = map[string]tea.KeyPressMsg{
	"enter": {Code: tea.KeyEnter}, "esc": {Code: tea.KeyEscape}, "tab": {Code: tea.KeyTab}, "up": {Code: tea.KeyUp}, "down": {Code: tea.KeyDown},
	"pgup": {Code: tea.KeyPgUp}, "pgdown": {Code: tea.KeyPgDown}, "backspace": {Code: tea.KeyBackspace}, "ctrl+c": {Code: 'c', Mod: tea.ModCtrl},
}

// press presses keys, which are named as in codes, or are one character.
func (x *terminal) press(keys ...string) {
	for _, k := range keys {
		m, ok := codes[k]
		if !ok {
			m = tea.KeyPressMsg{Code: []rune(k)[0], Text: k}
		}
		x.send(m)
	}
}

// enter types a line into the prompt, with its first character as the key.
func (x *terminal) enter(s string) {
	for _, r := range s {
		x.send(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	x.press("enter")
}

func summary(project, name, phase string, age time.Duration) api.RunSummary {
	return api.RunSummary{UID: project + "-" + name, Project: project, Name: name, Team: "small", Phase: phase, CreatedAt: time.Now().Add(-age),
		Used: api.Budget{Tokens: 412_000}, Budget: api.Budget{Tokens: 1_000_000}, Tasks: api.TaskCounts{Total: 5, Ended: 3}, Agents: api.AgentCounts{Total: 4, Active: 2}}
}

func changed(r api.RunSummary) api.Event {
	return api.Event{Type: api.EventChanged, Run: &r, Object: &api.ObjectRef{UID: r.UID, Project: r.Project, Kind: "TeamRun", Name: r.Name}}
}

func items[T any](all ...T) func(*http.Request) any {
	return func(*http.Request) any { return api.Page[T]{Items: all} }
}
