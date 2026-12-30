package secret

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
)

// Known is a value to look for, and the name of its secret.
type Known struct{ Name, Value string }

// MinLength is the length of the shortest value that is looked for. Shorter
// ones would match ordinary text.
const MinLength = 8

// Scrubber finds known values, also when they are encoded. It never changes. A
// nil Scrubber knows nothing.
type Scrubber struct {
	starts  [1 << 16 / 64]uint64 // a bit for the first two bytes of each pattern, which rules out most text quickly
	at      map[string][]pattern // by the first MinLength bytes, the longest first
	longest int                  // as text, with every byte percent-encoded
}

type pattern struct{ text, name string }

// forms lists the ways in which a value may be written.
func forms(v string) []string {
	plain, escaped := quote(v, false), quote(v, true)
	return []string{v, strings.ReplaceAll(v, " ", "+"), // percent-encoding is undone while comparing
		base64.StdEncoding.EncodeToString([]byte(v)), base64.RawStdEncoding.EncodeToString([]byte(v)),
		base64.URLEncoding.EncodeToString([]byte(v)), base64.RawURLEncoding.EncodeToString([]byte(v)),
		plain[1 : len(plain)-1], escaped[1 : len(escaped)-1]}
}

func NewScrubber(all []Known) *Scrubber {
	s := &Scrubber{at: map[string][]pattern{}}
	names := map[string]string{}
	for _, k := range all {
		if len(k.Value) < MinLength {
			continue
		}
		for _, f := range forms(k.Value) {
			if name, ok := names[f]; !ok || k.Name < name {
				names[f] = k.Name
			}
		}
	}
	for text, name := range names {
		n := int(text[0]) | int(text[1])<<8
		s.starts[n/64] |= 1 << (n % 64)
		s.at[text[:MinLength]] = append(s.at[text[:MinLength]], pattern{text, name})
		s.longest = max(s.longest, 3*len(text))
	}
	for _, ps := range s.at {
		slices.SortFunc(ps, func(a, b pattern) int { return len(b.text) - len(a.text) })
	}
	return s
}

// next finds the first known value at or after a position, and where it ends.
func (s *Scrubber) next(in string, from int) (at, end int, name string, found bool) {
	if s == nil || s.longest == 0 {
		return 0, 0, "", false
	}
	for i := from; i+MinLength <= len(in); i++ {
		if s.starting(in[i], in[i+1]) {
			for _, p := range s.at[in[i:i+MinLength]] {
				if strings.HasPrefix(in[i:], p.text) {
					end, name = i+len(p.text), p.name
					break
				}
			}
		}
		// The same with percent-encoding undone, wherever there is any.
		a, next := unescape(in, i)
		if b, after := unescape(in, next); s.starting(a, b) && (after > i+2 || strings.IndexByte(in[i:min(len(in), i+3*MinLength)], '%') >= 0) {
			var first [MinLength]byte
			n, j := 0, i
			for ; n < MinLength && j < len(in); n++ {
				first[n], j = unescape(in, j)
			}
			if n == MinLength {
				for _, p := range s.at[string(first[:])] {
					if e, ok := matches(in, i, p.text); ok {
						if e > end {
							end, name = e, p.name
						}
						break
					}
				}
			}
		}
		if end > 0 {
			return i, end, name, true
		}
	}
	return 0, 0, "", false
}

func (s *Scrubber) starting(a, b byte) bool {
	n := int(a) | int(b)<<8
	return s.starts[n/64]&(1<<(n%64)) != 0
}

// unescape gives the byte at a position, which %XX may stand for, and where
// the next one begins. After the end there are zeros.
func unescape(in string, i int) (byte, int) {
	if i >= len(in) {
		return 0, i
	}
	if in[i] == '%' && i+2 < len(in) {
		if a, b := unhex(in[i+1]), unhex(in[i+2]); a >= 0 && b >= 0 {
			return byte(a<<4 | b), i + 3
		}
	}
	return in[i], i + 1
}

func unhex(c byte) int {
	switch {
	case '0' <= c && c <= '9':
		return int(c - '0')
	case 'a' <= c|0x20 && c|0x20 <= 'f':
		return int(c|0x20-'a') + 10
	}
	return -1
}

// matches compares with percent-encoding undone.
func matches(in string, i int, text string) (end int, ok bool) {
	for n := range len(text) {
		if i >= len(in) {
			return 0, false
		}
		c, next := unescape(in, i)
		if c != text[n] {
			return 0, false
		}
		i = next
	}
	return i, true
}

// Longest is how many bytes a known value can take up, in any form.
func (s *Scrubber) Longest() int {
	if s == nil {
		return 0
	}
	return s.longest
}

// Find names the secret of the first known value in a text.
func (s *Scrubber) Find(in string) (name string, found bool) {
	_, _, name, found = s.next(in, 0)
	return name, found
}

// Text replaces known values. At any position the longest one counts.
func (s *Scrubber) Text(in string) (out string, changed bool) {
	var b strings.Builder
	done := 0
	for {
		i, end, name, found := s.next(in, done)
		if !found {
			break
		}
		b.WriteString(in[done:i] + "[secret:" + name + "]")
		done, changed = end, true
	}
	if !changed {
		return in, false
	}
	b.WriteString(in[done:])
	return b.String(), true
}

// JSON replaces known values in strings, names and numbers. A number that holds
// one becomes a string. All else stays as it was written.
func (s *Scrubber) JSON(in json.RawMessage) (out json.RawMessage, changed bool, err error) {
	if s == nil || len(in) == 0 {
		return in, false, nil
	}
	if !json.Valid(in) {
		return nil, false, errors.New("it is not valid JSON")
	}
	var b bytes.Buffer
	for i := 0; i < len(in); {
		end := i + 1
		text := ""
		switch c := in[i]; {
		case c == '"':
			for ; in[end] != '"'; end++ {
				if in[end] == '\\' {
					end++
				}
			}
			end++
			if err := json.Unmarshal(in[i:end], &text); err != nil {
				return nil, false, err
			}
		case c == '-' || '0' <= c && c <= '9':
			for end < len(in) && strings.IndexByte("0123456789+-.eE", in[end]) >= 0 {
				end++
			}
			text = string(in[i:end])
		}
		if clean, found := s.Text(text); found {
			b.WriteString(quote(clean, false))
			changed = true
		} else {
			b.Write(in[i:end])
		}
		i = end
	}
	if !changed {
		return in, false, nil
	}
	return b.Bytes(), true, nil
}

// ErrFound means that content held a known value. The error adds the secret's name.
var ErrFound = errors.New("a known value of the secret")

const chunk = 64 << 10

// Reader passes content on, and fails if a known value is in it.
func (s *Scrubber) Reader(r io.Reader) io.Reader {
	if s == nil || s.longest == 0 {
		return r
	}
	return &reader{s: s, r: r}
}

type reader struct {
	s    *Scrubber
	r    io.Reader
	buf  []byte // the end of what was passed on, and what comes next
	next int
	err  error
}

func (r *reader) Read(p []byte) (int, error) {
	for r.next == len(r.buf) {
		if r.err != nil {
			return 0, r.err
		}
		r.fill()
	}
	n := copy(p, r.buf[r.next:])
	r.next += n
	return n, nil
}

// fill reads and checks more, with enough of what came before to find a value
// that lies across the border.
func (r *reader) fill() {
	kept := copy(r.buf, r.buf[max(0, len(r.buf)-r.s.longest+1):])
	size := kept + max(chunk, 2*r.s.longest)
	if cap(r.buf) < size {
		r.buf = append(make([]byte, 0, size), r.buf[:kept]...)
	}
	r.buf = r.buf[:size]
	n, err := io.ReadFull(r.r, r.buf[kept:])
	if err == io.ErrUnexpectedEOF {
		err = io.EOF
	}
	r.buf, r.next, r.err = r.buf[:kept+n], kept, err
	if name, found := r.s.Find(string(r.buf)); found {
		r.next, r.err = len(r.buf), fmt.Errorf("%w %s", ErrFound, name)
	}
}
