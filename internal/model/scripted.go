package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// Scripted gives prepared replies, for tests and for trying Specter without a
// model. The reply is chosen by how many replies the conversation already
// holds, so a restarted run continues at the right place.
type Scripted struct {
	replies []scriptReply
	mu      sync.Mutex
	failed  map[int]bool // errors already given
}

type scriptReply struct {
	Match     texts   `yaml:"match"`   // text that the request must contain, or a list of texts
	Pattern   pattern `yaml:"pattern"` // a regular expression that it must match too
	Text      string  `yaml:"text"`
	ToolCalls []struct {
		ID   string         `yaml:"id"` // made up if empty
		Name string         `yaml:"name"`
		Args map[string]any `yaml:"args"`
		Raw  string         `yaml:"raw"` // used instead of args, to send something malformed
	} `yaml:"toolCalls"`
	Reasoning string `yaml:"reasoning"`
	Cut       bool   `yaml:"cut"`
	Usage     *struct {
		Tokens       int64 `yaml:"tokens"`
		CachedTokens int64 `yaml:"cachedTokens"`
	} `yaml:"usage"`
	Delay time.Duration `yaml:"delay"`
	Error string        `yaml:"error"` // one of failures; given once, then the next reply
}

var failures = map[string]FailureKind{"temporary": Temporary, "permanent": Permanent, "refused": Refused, "tooLong": TooLong, "badHistory": BadHistory}

type texts []string

func (t *texts) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*t = texts{n.Value}
		return nil
	}
	return n.Decode((*[]string)(t))
}

type pattern struct{ *regexp.Regexp }

func (p *pattern) UnmarshalYAML(n *yaml.Node) (err error) {
	p.Regexp, err = regexp.Compile(n.Value)
	return err
}

// newest finds what a request mentions, for words that arguments may hold.
var newest = map[string]*regexp.Regexp{
	"$message":  regexp.MustCompile(`(?:Message|Sent as) (m\d+)`),
	"$artifact": regexp.MustCompile(`"id":"(a\d+)"`),
}

func LoadScript(r io.Reader) (*Scripted, error) {
	var f struct {
		Replies []scriptReply `yaml:"replies"`
	}
	d := yaml.NewDecoder(r)
	d.KnownFields(true)
	if err := d.Decode(&f); err != nil {
		return nil, fmt.Errorf("script: %w", err)
	}
	if len(f.Replies) == 0 {
		return nil, errors.New("script: list at least one reply")
	}
	for i, r := range f.Replies {
		if _, ok := failures[r.Error]; r.Error != "" && !ok {
			return nil, fmt.Errorf("script: reply %d: error must be one of %s", i+1, strings.Join(slices.Sorted(maps.Keys(failures)), ", "))
		}
	}
	return &Scripted{replies: f.Replies, failed: map[int]bool{}}, nil
}

func (s *Scripted) Call(ctx context.Context, r Request) (Message, *Usage, error) {
	n := 0
	text := r.System
	for _, m := range r.Messages {
		text += "\n" + m.Text
		for _, t := range m.ToolResults {
			text += "\n" + t.Error + " " + t.Text
		}
		if m.Role == "assistant" {
			n++
		}
	}
	reply, err := s.choose(n, text)
	if err != nil {
		return Message{}, nil, err
	}
	select {
	case <-time.After(reply.Delay):
	case <-ctx.Done():
		return Message{}, nil, ctx.Err()
	}
	if reply.Error != "" {
		return Message{}, nil, &Failure{Kind: failures[reply.Error], Message: "the script says: " + reply.Error}
	}
	m := Message{Role: "assistant", Text: reply.Text, Reasoning: reply.Reasoning, Cut: reply.Cut}
	for i, c := range reply.ToolCalls {
		args := c.Raw
		if args == "" {
			if c.Args == nil {
				c.Args = map[string]any{}
			}
			b, err := json.Marshal(c.Args)
			if err != nil {
				return Message{}, nil, &Failure{Message: fmt.Sprintf("script: arguments of %s: %v", c.Name, err)}
			}
			args = string(b)
			for word, r := range newest {
				if found := r.FindAllStringSubmatch(text, -1); found != nil {
					args = strings.ReplaceAll(args, word, found[len(found)-1][1])
				}
			}
		}
		if c.ID == "" {
			c.ID = fmt.Sprintf("call-%d-%d", n+1, i+1)
		}
		m.ToolCalls = append(m.ToolCalls, ToolCall{ID: c.ID, Name: c.Name, Args: args})
	}
	if reply.Usage == nil {
		return m, nil, nil
	}
	return m, &Usage{reply.Usage.Tokens, reply.Usage.CachedTokens}, nil
}

// choose finds the nth matching reply, after any errors listed before it that
// have not been given yet.
func (s *Scripted) choose(n int, text string) (scriptReply, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	position := 0
	for i, r := range s.replies {
		if slices.ContainsFunc(r.Match, func(m string) bool { return !strings.Contains(text, m) }) || r.Pattern.Regexp != nil && !r.Pattern.MatchString(text) {
			continue
		}
		if r.Error != "" {
			if position == n && !s.failed[i] {
				s.failed[i] = true
				return r, nil
			}
			continue
		}
		if position == n {
			return r, nil
		}
		position++
	}
	return scriptReply{}, &Failure{Message: fmt.Sprintf("the script has no reply %d for this conversation", n+1)}
}
