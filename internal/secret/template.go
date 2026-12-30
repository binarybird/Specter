// Package secret builds derived keys, encrypts stored values, and finds known
// values in text. It knows nothing of the rest of Specter.
package secret

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// MaxSize limits stored values and the results of templates.
const MaxSize = 64 << 10

var ErrTooLarge = errors.New("the result is over 64 KiB")

// ValidName reports whether s may name a key or a plain value.
func ValidName(s string) bool { return validName.MatchString(s) }

var (
	validName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	word      = regexp.MustCompile(`^[A-Za-z0-9_]+`)
)

// Template is the text of a derived key, split into its parts.
type Template struct{ parts []part }

// part is plain text, or names and quoted texts joined together and filtered.
type part struct {
	terms   []term
	filters []string
}

type term struct{ name, text string } // one of them

var filters = map[string]func(string) string{
	"urlencode": func(s string) string { return percent(s, "0123456789ABCDEF") },
	"base64":    func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
	"base64url": func(s string) string { return base64.URLEncoding.EncodeToString([]byte(s)) },
	"json":      func(s string) string { return quote(s, false) },
}

func percent(s, hex string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~", c) >= 0 {
			b.WriteByte(c)
		} else {
			b.Write([]byte{'%', hex[c>>4], hex[c&15]})
		}
	}
	return b.String()
}

func quote(s string, escapeHTML bool) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(escapeHTML)
	e.Encode(s) // a string always encodes
	return strings.TrimSuffix(b.String(), "\n")
}

type parser struct {
	text string
	at   int
}

func (p *parser) fail(format string, args ...any) error {
	return fmt.Errorf("character %d: %s", utf8.RuneCountInString(p.text[:p.at])+1, fmt.Sprintf(format, args...))
}

func (p *parser) space() {
	p.at += len(p.text[p.at:]) - len(strings.TrimLeft(p.text[p.at:], " \t\r\n"))
}

// accept moves past s, and spaces before it, if it comes next.
func (p *parser) accept(s string) bool {
	p.space()
	if !strings.HasPrefix(p.text[p.at:], s) {
		return false
	}
	p.at += len(s)
	return true
}

func (p *parser) word() string {
	p.space()
	w := word.FindString(p.text[p.at:])
	p.at += len(w)
	return w
}

// Parse reads a template. Errors say where the problem is.
func Parse(text string) (*Template, error) {
	t := &Template{}
	p := &parser{text: text}
	for {
		i := strings.Index(text[p.at:], "{{")
		if i < 0 {
			t.parts = append(t.parts, part{terms: []term{{text: text[p.at:]}}})
			return t, nil
		}
		t.parts = append(t.parts, part{terms: []term{{text: text[p.at : p.at+i]}}})
		p.at += i + 2
		e, err := p.expression()
		if err != nil {
			return nil, err
		}
		t.parts = append(t.parts, e)
	}
}

func (p *parser) expression() (e part, err error) {
	first, err := p.term()
	if err != nil {
		return e, err
	}
	if first.name == "concat" && p.accept("(") {
		for {
			next, err := p.term()
			if err != nil {
				return e, err
			}
			e.terms = append(e.terms, next)
			if p.accept(")") {
				break
			}
			if !p.accept(",") {
				return e, p.fail("expected a comma or )")
			}
		}
	} else {
		e.terms = []term{first}
	}
	for p.accept("|") {
		p.space()
		start := p.at
		name := p.word()
		if filters[name] == nil {
			p.at = start
			return e, p.fail("expected urlencode, base64, base64url or json")
		}
		e.filters = append(e.filters, name)
	}
	if !p.accept("}}") {
		return e, p.fail("expected | or }}")
	}
	return e, nil
}

func (p *parser) term() (term, error) {
	p.space()
	start := p.at
	if p.accept("'") {
		end := strings.IndexByte(p.text[p.at:], '\'')
		if end < 0 {
			p.at = start
			return term{}, p.fail("the quoted text has no end")
		}
		text := p.text[p.at : p.at+end]
		p.at += end + 1
		return term{text: text}, nil
	}
	name := p.word()
	if !ValidName(name) {
		p.at = start
		return term{}, p.fail("expected a name or quoted text")
	}
	return term{name: name}, nil
}

// Names lists the names that the template uses.
func (t *Template) Names() []string {
	var names []string
	for _, p := range t.parts {
		for _, x := range p.terms {
			if x.name != "" {
				names = append(names, x.name)
			}
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Build fills in the template.
func (t *Template) Build(value func(name string) string) (string, error) {
	var out strings.Builder
	for _, p := range t.parts {
		s := ""
		for _, x := range p.terms {
			if x.name != "" {
				s += value(x.name)
			} else {
				s += x.text
			}
		}
		for _, f := range p.filters {
			if s = filters[f](s); len(s) > 4*MaxSize { // no filter makes text shorter
				return "", ErrTooLarge
			}
		}
		if out.WriteString(s); out.Len() > MaxSize {
			return "", ErrTooLarge
		}
	}
	return out.String(), nil
}
