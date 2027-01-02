package ui

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// prompt is the line at the bottom. kind is the key that opened it, and how
// its text is meant: a command, a filter, a message, or anything.
type prompt struct {
	input textinput.Model
	kind  string // : / @ or tab, and empty while it is closed
	about target // what was selected when it was opened
	past  []string
	back  int // how far up in past
}

func newPrompt() prompt {
	in := textinput.New()
	in.Prompt = ""
	in.ShowSuggestions = true
	in.CharLimit = 20_000
	in.SetVirtualCursor(false)
	in.KeyMap.Paste.SetEnabled(false) // it would start other programs; terminals paste by themselves
	in.KeyMap.NextSuggestion.SetEnabled(false)
	in.KeyMap.PrevSuggestion.SetEnabled(false)
	return prompt{input: in}
}

func (p *prompt) open() bool { return p.kind != "" }

func (p *prompt) shut() {
	p.kind = ""
	p.input.Blur()
	p.input.Reset()
}

func (p *prompt) sign() string {
	if p.kind == "tab" {
		return "›"
	}
	return p.kind
}

func (p *prompt) view(width int) (string, int) {
	p.input.SetWidth(max(1, width-3))
	at := 0
	if c := p.input.Cursor(); c != nil {
		at = c.X
	}
	return fit(bold.Render(p.sign())+" "+ansi.Truncate(p.input.View(), width-2, ""), width), 2 + at
}

// start opens the prompt with one of its keys.
func (u *ui) start(kind string) tea.Cmd {
	p := &u.prompt
	top := u.top()
	switch kind {
	case "/":
		if _, ok := top.(filterable); !ok {
			u.say("There is no list to filter here.", nil)
			return nil
		}
	case "@":
		if !u.can("operator-messages") {
			u.say("", errText("this version of Specter cannot take messages. Update it first"))
			return nil
		}
	}
	p.kind, p.about, p.back = kind, top.target(), 0
	p.input.Reset()
	p.input.SetSuggestions(u.suggestions(kind))
	switch {
	case kind == "@" && p.about.agent != "":
		p.input.SetValue(p.about.agent + " ")
	case kind == "@" && p.about.run != "":
		p.input.SetValue(p.about.run + "/")
	case kind == "/":
		if f, ok := top.(interface{ filtered() string }); ok {
			p.input.SetValue(f.filtered())
		}
	}
	p.input.CursorEnd()
	return p.input.Focus()
}

func (u *ui) suggestions(kind string) (all []string) {
	if kind != ":" && kind != "tab" {
		return nil
	}
	sign := ""
	if kind == "tab" {
		sign = ":"
	}
	runs := u.state.list(u.project)
	for name, c := range commands {
		all = append(all, sign+name+" ")
		for i := 0; c.names && i < min(len(runs), 200); i++ {
			all = append(all, sign+name+" "+line(runs[i].Name))
		}
	}
	return all
}

// typed takes a key while the prompt is open.
func (u *ui) typed(m tea.KeyPressMsg, k string) tea.Cmd {
	p := &u.prompt
	switch k {
	case "esc", "ctrl+c":
		kind := p.kind
		if p.shut(); kind == "/" {
			return u.top().(filterable).filter(u, "")
		}
		return nil
	case "enter":
		kind, text, about := p.kind, strings.TrimSpace(p.input.Value()), p.about
		p.shut()
		if kind == "tab" && text != "" && strings.Contains(":/@", text[:1]) {
			kind, text = text[:1], strings.TrimSpace(text[1:])
		}
		if text != "" && kind != "/" {
			if p.past = append(p.past, strings.TrimPrefix(kind, "tab")+text); len(p.past) > 100 {
				p.past = p.past[1:]
			}
		}
		return u.submit(kind, text, about)
	case "up", "down":
		if p.kind == "/" || len(p.past) == 0 {
			return nil
		}
		if k == "up" {
			p.back = min(p.back+1, len(p.past))
		} else {
			p.back = max(p.back-1, 0)
		}
		text := ""
		if p.back > 0 {
			text = p.past[len(p.past)-p.back]
		}
		p.kind = "tab" // what it was before may be of any kind
		p.input.SetValue(text)
		p.input.CursorEnd()
		return nil
	case "backspace":
		if p.input.Value() == "" {
			p.shut()
			return nil
		}
	}
	return u.input(m)
}

func (u *ui) input(m tea.Msg) tea.Cmd {
	p := &u.prompt
	var cmd tea.Cmd
	p.input, cmd = p.input.Update(m)
	if p.kind == "/" {
		return tea.Batch(cmd, u.top().(filterable).filter(u, p.input.Value()))
	}
	return cmd
}

func (u *ui) paste(m tea.PasteMsg) tea.Cmd {
	if !u.prompt.open() {
		return nil
	}
	m.Content = line(m.Content)
	return u.input(m)
}

func (u *ui) submit(kind, text string, about target) tea.Cmd {
	switch {
	case kind == "/":
		if f, ok := u.top().(filterable); ok {
			return f.filter(u, text)
		}
	case kind == "@":
		return u.message(text, about)
	case kind == ":" && text != "":
		return u.command(text, about)
	case text != "":
		u.say("There is no assistant yet, so nobody reads this. Commands begin with : and messages to an agent with @", nil)
	}
	return nil
}
