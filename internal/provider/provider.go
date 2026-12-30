// Package provider calls real models. Each adapter speaks one wire format. An
// adapter takes its address from the ModelEndpoint and its key from each
// request, and nothing from the environment.
package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// New returns the adapter for an endpoint.
func New(e spec.ModelEndpoint) (model.Provider, error) {
	switch e.Provider {
	case "anthropic":
		return newAnthropic(e), nil
	case "openai-compatible":
		return newOpenAI(e)
	}
	return nil, fmt.Errorf("unknown provider %q", e.Provider)
}

// silence is how long a provider may send nothing. A whole call has no limit,
// because a long reply is not a fault.
var silence = 5 * time.Minute

var (
	errSilent   = errors.New("the provider sent nothing")
	errRedirect = errors.New("the provider answered with a redirect")
)

// client is an HTTP client that gives up on silence, and does not follow
// redirects, because the key would go along.
type client struct{ *http.Client }

func newClient() client {
	return client{&http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}}
}

func (c client) Do(r *http.Request) (*http.Response, error) {
	res, err := c.Client.Do(r)
	if w, _ := r.Context().Value(watchKey{}).(*watch); w != nil && res != nil {
		w.timer.Reset(w.limit)
		res.Body = watched{res.Body, w}
	}
	return res, err
}

// watch follows one call.
type watch struct {
	limit time.Duration
	timer *time.Timer
	sent  atomic.Bool // the provider may have begun to work
	ctx   context.Context
}

type watchKey struct{}

func newWatch(ctx context.Context) (context.Context, *watch) {
	w := &watch{limit: silence}
	ctx, cancel := context.WithCancelCause(ctx)
	w.timer = time.AfterFunc(w.limit, func() { cancel(errSilent) })
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteHeaders: func() { w.sent.Store(true) }})
	w.ctx = context.WithValue(ctx, watchKey{}, w)
	return w.ctx, w
}

type watched struct {
	io.ReadCloser
	w *watch
}

func (b watched) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.w.timer.Reset(b.w.limit)
	}
	return n, err
}

// failed explains a call that ended without a proper answer.
func (w *watch) failed(address string, err error) *model.Failure {
	f := &model.Failure{Kind: model.Temporary, Lost: w.sent.Load(), Err: err}
	switch {
	case context.Cause(w.ctx) == errSilent:
		f.Message = fmt.Sprintf("the provider sent nothing for %s", w.limit)
	case errors.Is(err, errRedirect):
		f.Kind, f.Lost = model.Permanent, false
		f.Message = "the provider answered with a redirect, which is not followed because the key would go along. Check the endpoint's url"
	default:
		f.Message = "the connection to " + hostOf(address) + " failed"
	}
	return f
}

func hostOf(address string) string {
	if u, err := url.Parse(address); err == nil && u.Host != "" {
		return u.Host
	}
	return "the provider"
}

func ended() *model.Failure {
	return &model.Failure{Kind: model.Temporary, Lost: true, Message: "the reply ended before it was complete"}
}

// answer is an error that the provider reported.
type answer struct {
	status              int // under 400 if the error came inside a reply
	kind, code, message string
	header              http.Header
	raw                 bool // the request held Raw parts
	size, window        int64
}

// statuses gives the usual status for errors that come inside a reply.
var statuses = map[string]int{"invalid_request_error": 400, "authentication_error": 401, "billing_error": 402, "permission_error": 403,
	"not_found_error": 404, "timeout_error": 408, "conflict_error": 409, "request_too_large": 413, "rate_limit_error": 429, "overloaded_error": 529}

// noMoney lists the codes and types of answers that waiting does not change.
var noMoney = map[string]bool{"enforced_spend_limit_reached": true, "contract_spend_limit_reached": true, "linked_organization_spend_limit_reached": true,
	"insufficient_quota": true, "exceeded_current_quota_error": true, "billing_error": true}

// failure sorts an answer by its status and codes. Texts are never matched,
// because providers change them.
func (a answer) failure(err error) *model.Failure {
	status := a.status
	if status < 400 {
		if status = statuses[a.kind]; status == 0 {
			status = 500
		}
	}
	f := &model.Failure{Lost: a.status < 400, Message: a.message, Err: err}
	if f.Message == "" {
		f.Message = strings.TrimSpace(fmt.Sprintf("the provider answered with status %d %s", status, http.StatusText(status)))
	}
	switch {
	case noMoney[a.code] || noMoney[a.kind]:
	case a.kind == "content_filter" || a.code == "content_filter":
		f.Kind = model.Refused
	case status == 408 || status == 409 || status == 429 || status >= 500:
		f.Kind, f.After = model.Temporary, retryAfter(a.header)
	case status == 413 || a.code == "context_length_exceeded" || status == 400 && a.window > 0 && a.size/4 > a.window/2:
		f.Kind = model.TooLong
	case status == 400 && a.raw:
		f.Kind = model.BadHistory
	}
	return f
}

func retryAfter(h http.Header) time.Duration {
	text := h.Get("Retry-After")
	if n, err := strconv.ParseFloat(text, 64); err == nil && n > 0 && n < 1e6 {
		return time.Duration(n * float64(time.Second))
	}
	if at, err := http.ParseTime(text); err == nil {
		return max(0, time.Until(at))
	}
	return 0
}

// badKey refuses a key that cannot be a header, before anything quotes it.
func badKey(k model.Key) error {
	if strings.ContainsFunc(k.Value(), unicode.IsControl) {
		return &model.Failure{Message: "SecretInvalid: the key has a line break or another control character inside"}
	}
	return nil
}

// turn is a reply and what followed it. The first one has no reply.
type turn struct {
	reply   *model.Message
	results []model.ToolResult // with the provider's own call IDs
	texts   []string
}

// turns groups a conversation, so that results come right after their calls.
func turns(ms []model.Message) []turn {
	all := []turn{{}}
	wire := map[string]string{}
	for i, m := range ms {
		if m.Role == "assistant" {
			all = append(all, turn{reply: &ms[i]})
			for _, c := range m.ToolCalls {
				wire[c.ID] = wireID(c)
			}
			continue
		}
		t := &all[len(all)-1]
		for _, r := range m.ToolResults {
			if id := wire[r.CallID]; id != "" {
				r.CallID = id
			}
			if r.Error != "" {
				r.Text = strings.TrimSuffix(r.Error+": "+r.Text, ": ")
			}
			t.results = append(t.results, r)
		}
		if m.Text != "" {
			t.texts = append(t.texts, m.Text)
		}
	}
	return all
}

func wireID(c model.ToolCall) string {
	if c.WireID != "" {
		return c.WireID
	}
	return c.ID
}

// noText stands for a reply without content, which providers do not accept.
const noText = "(no text)"

// object returns a call's arguments, or {} if they are not a JSON object. The
// model was told what was wrong with them.
func object(args string) json.RawMessage {
	b := []byte(args)
	if json.Valid(b) && bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		return b
	}
	return json.RawMessage("{}")
}

var notInNames = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// toolName makes a name fit to send, even if the model made it up.
func toolName(name string) string {
	if name = notInNames.ReplaceAllString(name, "_"); name == "" {
		return "_"
	}
	return name[:min(len(name), 64)]
}
