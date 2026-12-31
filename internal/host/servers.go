package host

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/mcp"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/sandbox"
	"specter.dev/specter/internal/spec"
)

// Starter makes tool servers ready for use.
type Starter interface {
	Start(ctx context.Context, o StartOptions) (Running, error)
}

type StartOptions struct {
	Name     string
	Server   control.Server
	Secrets  map[spec.SecretRef]model.Key
	Pin      func(ctx context.Context, digest string) (string, error) // remembers the server's image, or tells it if digest is empty
	Progress func(string)
}

// Running is a session with one tool server.
type Running interface {
	Tools(ctx context.Context) ([]mcp.Definition, error)
	Changed() <-chan struct{} // the server says that its tools have changed
	Call(ctx context.Context, tool string, args json.RawMessage) (mcp.Result, error)
	Collect(ctx context.Context, each func(name string, size int64, r io.Reader) error) error
	Events(ctx context.Context) (sandbox.Events, error)
	Log() string
	Done() <-chan struct{}
	Close() error
}

// ErrNoRuntime means that waiting will not make a server start.
var ErrNoRuntime = errors.New("local tool servers cannot run here")

var errHalted = errors.New("the agent is stopping")

const (
	maxFailures   = 5 // of one server, in failureWindow
	failureWindow = 10 * time.Minute
	remoteIdle    = 15 * time.Minute
	sideWork      = time.Minute // for what surrounds a call
)

// servers are the tool servers of one conversation. Only the operation in
// progress uses them, but they may be closed at any time.
type servers struct {
	t       *talk
	secrets int64 // the version of the project's secrets, as of the last model call

	mu       sync.Mutex
	open     map[string]*session
	over     bool
	failures map[string][]time.Time
}

type session struct {
	Running
	version int64
	keys    map[spec.SecretRef]model.Key
	hashes  map[string]string // of its tools
	named   map[string]bool   // refused destinations that the agent knows
	called  bool
	idle    *time.Timer
}

func newServers(t *talk) *servers {
	s := &servers{t: t, open: map[string]*session{}, failures: map[string][]time.Time{}}
	context.AfterFunc(t.ctx, s.close)
	return s
}

func (s *servers) close() {
	s.mu.Lock()
	s.over = true
	open := s.open
	s.open = nil
	s.mu.Unlock()
	for _, x := range open {
		x.Close()
	}
}

// take gives a server that is running, and keeps it from being idle.
func (s *servers) take(name string) *session {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.open[name]
	if x != nil && x.idle != nil {
		x.idle.Stop()
		x.idle = nil // it may have ended already, and wait for the lock
	}
	return x
}

// release starts to wait for the next call.
func (s *servers) release(name string, x *session) {
	wait := remoteIdle
	if p := s.t.a.Servers[name].Profile; p != nil {
		wait = time.Duration(p.Limits.IdleStop)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.open[name] != x {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(wait, func() {
		s.mu.Lock()
		mine := s.open[name] == x && x.idle == timer
		if mine {
			delete(s.open, name)
		}
		s.mu.Unlock()
		if mine {
			x.Close()
		}
	})
	x.idle = timer
}

// drop ends a server, so that the next call starts it again.
func (s *servers) drop(name string, x *session, failed bool) {
	s.mu.Lock()
	if s.open[name] == x {
		delete(s.open, name)
	}
	s.mu.Unlock()
	if failed {
		s.failed(name)
	}
	x.Close()
}

func (s *servers) failed(name string) { s.failures[name] = append(s.failures[name], time.Now()) }

// recent counts the failures of a server that still matter.
func (s *servers) recent(name string) int {
	s.failures[name] = slices.DeleteFunc(s.failures[name], func(t time.Time) bool { return time.Since(t) > failureWindow })
	return len(s.failures[name])
}

// get gives a running server, and starts it if needed. The caller must release
// or drop it.
func (s *servers) get(ctx context.Context, name string) (*session, error) {
	x, a := s.take(name), s.t.a
	if x != nil {
		select {
		case <-x.Done():
			s.drop(name, x, true)
			x = nil
		default:
		}
	}
	if x != nil && x.keys != nil && s.secrets > x.version {
		keys, version, err := a.h.Control.FetchServerSecrets(ctx, a.ref, name)
		if err != nil {
			s.drop(name, x, false)
			return nil, err
		}
		x.version = version
		if !maps.EqualFunc(keys, x.keys, func(a, b model.Key) bool { return a.Value() == b.Value() }) {
			s.drop(name, x, false)
			x = nil
		}
	}
	if x == nil {
		if n := s.recent(name); n >= maxFailures {
			return nil, fmt.Errorf("it failed %d times in %.0f minutes, so it is left alone for a while", n, failureWindow.Minutes())
		} else if n > 0 {
			if err := s.t.wait(a.h.Backoff(n)); err != nil {
				return nil, err
			}
		}
		return s.start(ctx, name)
	}
	select {
	case <-x.Changed():
		if err := s.see(ctx, name, x); err != nil {
			s.drop(name, x, true)
			return nil, err
		}
	default:
	}
	return x, nil
}

func (t *talk) wait(d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-t.a.halt:
		return errHalted
	case <-t.ctx.Done():
		return t.ctx.Err()
	}
}

func (s *servers) start(ctx context.Context, name string) (*session, error) {
	a := s.t.a
	c, server := a.h.Control, a.Servers[name]
	if a.h.Servers == nil {
		return nil, ErrNoRuntime
	}
	x := &session{named: map[string]bool{}}
	if len(spec.SecretUses(&server.Spec)) > 0 {
		var err error
		if x.keys, x.version, err = c.FetchServerSecrets(ctx, a.ref, name); err != nil {
			return nil, err
		}
	}
	told := false
	var err error
	x.Running, err = a.h.Servers.Start(ctx, StartOptions{Name: name, Server: server, Secrets: x.keys,
		Pin: func(ctx context.Context, digest string) (string, error) { return c.PinImage(ctx, a.ref, name, digest) },
		Progress: func(text string) {
			told = true
			if err := c.SetAgentMessage(ctx, a.ref, text); err != nil {
				a.h.Log.Warn("cannot tell what an agent waits for", "agent", a.Address, "error", err)
			}
		}})
	if told {
		if err := c.SetAgentMessage(a.ctx, a.ref, ""); err != nil {
			a.h.Log.Warn("cannot tell that an agent goes on", "agent", a.Address, "error", err)
		}
	}
	if err != nil {
		if ctx.Err() == nil && !errors.Is(err, sandbox.ErrNoRoom) && !errors.Is(err, ErrNoRuntime) && control.Code(err) == "" {
			s.failed(name)
			a.h.Log.Warn("tool server did not start", "agent", a.Address, "server", name, "error", err)
		}
		return nil, err
	}
	if err := s.see(ctx, name, x); err != nil {
		s.failed(name)
		x.Close()
		return nil, err
	}
	s.mu.Lock()
	over := s.over
	if !over {
		s.open[name] = x
	}
	s.mu.Unlock()
	if over {
		x.Close()
		return nil, cmp.Or(ctx.Err(), context.Canceled)
	}
	a.h.Log.Info("tool server started", "agent", a.Address, "server", name)
	return x, nil
}

// see records what the server says about its tools.
func (s *servers) see(ctx context.Context, name string, x *session) error {
	a := s.t.a
	limited, cancel := context.WithTimeout(ctx, time.Duration(a.Servers[name].Spec.StartTimeout))
	defer cancel()
	all, err := x.Tools(limited)
	if err != nil {
		return fmt.Errorf("it does not list its tools: %w", err)
	}
	changed, err := a.h.Control.SawTools(ctx, a.ref, name, all)
	if err != nil {
		return err
	}
	if len(changed) > 0 {
		a.h.Log.Warn("a tool server describes tools differently than before; they cannot be used until they are accepted", "server", name, "tools", changed)
	}
	x.hashes = map[string]string{}
	for _, d := range all {
		x.hashes[d.Name] = d.Hash()
	}
	return nil
}

func secretTrouble(err error) bool { return strings.HasPrefix(control.Code(err), "Secret") }

// prepare completes the list of tools before the first step of a conversation.
// If that does not work, it says how the conversation goes on instead.
func (t *talk) prepare() (any, error) {
	if t.ready || t.Kind != "task" || len(t.a.Role.Tools) == 0 {
		return nil, nil
	}
	a, c := t.a, t.a.h.Control
	for start, n := time.Now(), 1; ; n++ {
		known, err := c.ToolDefinitions(t.ctx, a.ref, t.UID)
		if err != nil {
			return nil, err
		}
		asked := false
		var name string
		for _, u := range a.Role.Tools {
			if _, seen := known[u.ServerRef]; seen {
				continue
			}
			name, asked = u.ServerRef, true
			delete(t.servers.failures, name) // this loop has its own limit
			var x *session
			if x, err = t.servers.get(t.ctx, name); err != nil {
				break
			}
			t.servers.release(name, x)
		}
		if err == nil && asked {
			known, err = c.ToolDefinitions(t.ctx, a.ref, t.UID)
		}
		switch {
		case err == nil:
			t.offer(known)
			return nil, nil
		case t.ctx.Err() != nil:
			return nil, t.ctx.Err()
		case errors.Is(err, errHalted):
			return called{talk: t, failed: true}, nil
		case secretTrouble(err):
			var e *control.Error
			errors.As(err, &e)
			return called{talk: t, pause: e.Code, why: control.Halt{Message: e.Message}}, nil
		case pauseReason(err) != "":
			return called{talk: t, pause: pauseReason(err)}, nil
		case control.Code(err) != "":
			return nil, err
		case time.Since(start) > a.patience() || errors.Is(err, ErrNoRuntime):
			return t.stop(control.ToolUnavailable, nil, model.Failure{Message: fmt.Sprintf("the tool server %s cannot be used: %v", name, err)})
		}
		if err := t.wait(a.h.Backoff(n)); errors.Is(err, errHalted) {
			return called{talk: t, failed: true}, nil
		} else if err != nil {
			return nil, err
		}
	}
}

var notInToolNames = regexp.MustCompile(`[^A-Za-z0-9_-]`)

const maxToolName = 64

// offer adds the tools of servers to those that the conversation has.
func (t *talk) offer(known map[string][]control.Definition) {
	a := t.a
	taken := map[string]bool{}
	for _, b := range t.allowed {
		taken[b.Name] = true
	}
	all := slices.Clone(t.allowed)
	for _, u := range a.Role.Tools {
		for _, d := range known[u.ServerRef] {
			if !slices.Contains(u.Allow, "*") && !slices.Contains(u.Allow, d.Name) {
				continue
			}
			name := notInToolNames.ReplaceAllString(spec.ToolName(u.ServerRef, d.Name), "_")
			if len(name) > maxToolName || taken[name] {
				a.h.Log.Warn("a tool is left out, because its name is too long or taken", "agent", a.Address, "server", u.ServerRef, "tool", d.Name)
				continue
			}
			taken[name] = true
			all = append(all, builtinTool{Tool: model.Tool{Name: name, Description: d.Description, Schema: d.Schema}, server: u.ServerRef, tool: d.Name, hash: d.Hash})
		}
	}
	t.allowed, t.opening, t.ready = all, opening(a.Assignment, t.Kind, all), true
}

const uncertainText = "The tool may or may not have taken effect, because no answer came. Check before you try again."

// callServer runs one checked call of a server's tool, and stores its result.
func (t *talk) callServer(ctx context.Context, u *use, b builtinTool) (outcome, error) {
	a, c := t.a, u.c
	server := a.Servers[b.server]
	what := server.Spec.Tool(b.tool)
	started, err := c.PendingTool(ctx, u.ref, t.UID, u.call.ID)
	if err != nil {
		return outcome{}, err
	}
	finish := func(f control.Finish, r model.ToolResult) (outcome, error) {
		r.Error = f.Code
		// The record is made even if the conversation has just ended.
		return outcome{}, c.FinishTool(a.ctx, u.ref, t.UID, u.call.ID, f, u.keep(r))
	}
	if started && what.OnUncertain != "retry" {
		return finish(control.Finish{Outcome: "unknown", Code: "ToolOutcomeUnknown"}, model.ToolResult{Text: uncertainText})
	}
	// refuse ends a call that does not take place, or not again.
	refuse := func(code, text string) (outcome, error) {
		if started {
			return finish(control.Finish{Outcome: "unknown", Code: code}, model.ToolResult{Text: text})
		}
		return outcome{}, &control.Error{Code: code, Message: text}
	}
	ready := func() (*session, func() (outcome, error), error) {
		x, err := t.servers.get(ctx, b.server)
		switch {
		case err == nil && server.Spec.Pinned() && x.hashes[b.tool] != "" && x.hashes[b.tool] != b.hash:
			t.servers.release(b.server, x)
			return nil, func() (outcome, error) {
				return refuse("ToolChanged", "The server now describes this tool differently. You cannot use it any more in this task. Once a person has accepted the change, new tasks can.")
			}, nil
		case err == nil && x.hashes[b.tool] == "":
			t.servers.release(b.server, x)
			return nil, func() (outcome, error) {
				return refuse("ToolUnavailable", "The server does not have this tool any more.")
			}, nil
		case err == nil:
			return x, nil, nil
		case ctx.Err() != nil || errors.Is(err, errHalted) || control.Code(err) != "":
			return nil, nil, err
		}
		return nil, func() (outcome, error) {
			return refuse("ToolUnavailable", fmt.Sprintf("The tool server %s cannot be used: %v", b.server, err))
		}, nil
	}
	var denied []string // in all tries
	for {
		x, stop, err := ready()
		if err != nil {
			return outcome{}, err
		}
		if stop != nil {
			return stop()
		}
		s, err := c.StartTool(ctx, u.ref, t.UID, u.call, b.server, b.tool)
		if err != nil {
			t.servers.release(b.server, x)
			return outcome{}, err
		}
		if !s.Go {
			t.servers.release(b.server, x)
			return finish(control.Finish{Outcome: "unknown", Code: "ToolTimeout"}, model.ToolResult{Text: fmt.Sprintf("No answer came in %d tries of up to %s each.", s.Attempts, what.Timeout) + unreachable("\n", denied)})
		}
		started = true
		call := func() (mcp.Result, *mcp.Error) {
			limited, cancel := context.WithTimeout(ctx, time.Duration(what.Timeout))
			defer cancel()
			r, err := x.Call(limited, b.tool, json.RawMessage(u.call.Args))
			var lost *mcp.Error
			if err != nil && !errors.As(err, &lost) {
				lost = &mcp.Error{Sent: true, Err: err}
			}
			return r, lost
		}
		res, lost := call()
		if lost != nil && !lost.Sent && ctx.Err() == nil { // it had no effect, so another try is safe
			t.servers.drop(b.server, x, true)
			x, stop, err = ready()
			if err != nil {
				return outcome{}, err
			}
			if stop != nil {
				return finish(control.Finish{Outcome: "failed", Code: "ToolUnavailable"}, model.ToolResult{Text: fmt.Sprintf("The tool server %s cannot be reached: %v", b.server, lost)})
			}
			res, lost = call()
		}
		if lost != nil && ctx.Err() != nil {
			// If the agent only starts again, that start decides what becomes of the call.
			if a.ctx.Err() == nil {
				_, err := finish(control.Finish{Outcome: "unknown", Code: "ToolOutcomeUnknown"}, model.ToolResult{Text: uncertainText})
				if err != nil && control.Code(err) != "ConversationEnded" {
					a.h.Log.Error("cannot record the end of a tool call", "agent", a.Address, "error", err)
				}
			}
			return outcome{}, ctx.Err()
		}
		e := t.events(ctx, x)
		for _, h := range e.Denied {
			if !slices.Contains(denied, h) {
				denied = append(denied, h)
			}
		}
		e.Denied = denied
		dead := lost != nil && !errors.Is(lost, context.DeadlineExceeded)
		if lost != nil && lost.Sent && what.OnUncertain == "retry" && !e.OutOfMemory && !e.DiskFull {
			if dead {
				t.servers.drop(b.server, x, true)
			} else {
				t.servers.release(b.server, x)
			}
			a.h.Log.Warn("a tool gave no answer; trying again", "agent", a.Address, "tool", b.Name, "error", lost)
			continue
		}
		f, r := t.conclude(ctx, b, s, x, res, lost, e)
		x.called = true
		if dead {
			t.servers.drop(b.server, x, true)
		} else {
			t.servers.release(b.server, x)
		}
		return finish(f, r)
	}
}

func (t *talk) events(ctx context.Context, x *session) sandbox.Events {
	limited, cancel := context.WithTimeout(ctx, sideWork)
	defer cancel()
	e, err := x.Events(limited)
	if err != nil {
		t.a.h.Log.Debug("cannot tell what went wrong in a sandbox", "agent", t.a.Address, "error", err)
	}
	return e
}

const (
	maxToolText = 64 << 10
	keptText    = 24 << 10 // of each end of a longer text
	maxListed   = 30       // files named in one result
	maxHosts    = 10
	maxFileName = 300 // bytes, of a file that was not saved
)

// conclude turns what a server did into a result for the agent.
func (t *talk) conclude(ctx context.Context, b builtinTool, s control.Started, x *session, res mcp.Result, lost *mcp.Error, e sandbox.Events) (control.Finish, model.ToolResult) {
	a := t.a
	f, text := control.Finish{Outcome: "succeeded"}, res.Text
	switch {
	case lost != nil && !lost.Sent:
		f.Outcome, f.Code, text = "failed", "ToolUnavailable", fmt.Sprintf("The tool server %s cannot be reached: %v", b.server, lost)
	case lost != nil:
		f.Outcome, f.Code, text = "unknown", "ToolOutcomeUnknown", uncertainText
		if log := lastLines(x.Log()); log != "" && !errors.Is(lost, context.DeadlineExceeded) {
			text += "\nThe server ended. Its log ends with:\n" + log
		}
	case res.Failed:
		f.Outcome, f.Code = "failed", "ToolFailed"
		if strings.TrimSpace(text) == "" {
			text = "The tool failed without saying why."
		}
		if len(e.Denied) > 0 {
			f.Code = "NetworkDenied"
		}
	}
	if f.Outcome != "succeeded" {
		switch {
		case e.OutOfMemory:
			f.Code, text = "OutOfMemory", "The sandbox ran out of memory, and something in it was ended.\n"+text
		case e.DiskFull:
			f.Code, text = "DiskFull", "The sandbox has no space left for files.\n"+text
		}
	}
	limited, cancel := context.WithTimeout(ctx, sideWork)
	defer cancel()
	text, whole := t.shorten(limited, b, text)
	var lines []string
	if whole != "" {
		f.Artifacts = append(f.Artifacts, whole)
	}
	saved, ids := t.collect(limited, x, &lines)
	f.Artifacts = append(f.Artifacts, ids...)
	r := model.ToolResult{}
	for _, i := range res.Images {
		t.keepImage(limited, b, i, saved, &r, &f, &lines)
	}
	if f.Outcome != "succeeded" {
		r.Images = nil // providers take only text for a failure
	}
	var hosts []string
	for _, h := range e.Denied {
		if !x.named[h] || f.Code == "NetworkDenied" {
			x.named[h] = true
			hosts = append(hosts, h)
		}
	}
	if len(hosts) > 0 {
		lines = append(lines, unreachable("", hosts))
	}
	if s.Used && !x.called && a.Servers[b.server].Spec.Local != nil {
		text = "(The server was started again since your last call, so its earlier state is gone.)\n" + text
	}
	r.Text = strings.Join(append([]string{text}, lines...), "\n")
	if strings.TrimSpace(r.Text) == "" {
		r.Text = "Done. The tool returned nothing."
	}
	return f, r
}

// unreachable names refused destinations, if there are any.
func unreachable(before string, hosts []string) string {
	if len(hosts) == 0 {
		return ""
	}
	more := ""
	if len(hosts) > maxHosts {
		hosts, more = hosts[:maxHosts], fmt.Sprintf(" and %d more", len(hosts)-maxHosts)
	}
	return before + "The sandbox may not reach " + strings.Join(hosts, ", ") + more + "."
}

// lastLines gives the end of a server's log, which holds no secrets.
func lastLines(log string) string {
	const kept = 2 << 10
	if len(log) > kept {
		log = log[len(log)-kept:]
		if _, rest, found := strings.Cut(log, "\n"); found && rest != "" {
			log = rest // whole lines
		}
	}
	return strings.TrimSpace(strings.ToValidUTF8(log, "?"))
}

// shorten cuts a long text, and keeps the whole as an artifact. Secrets are
// removed first, because half of one would not be recognized.
func (t *talk) shorten(ctx context.Context, b builtinTool, text string) (short, artifact string) {
	if len(text) <= maxToolText {
		return text, ""
	}
	a := t.a
	clean, err := a.h.Control.Clean(ctx, a.ref, text)
	if err != nil {
		return "(The result is too long, and could not be checked for secrets.)", ""
	}
	note := "It is not kept, because you may not add artifacts."
	if w := a.Team.ArtifactWorkspace(a.Member); w != "" {
		kept, err := a.h.Control.StoreArtifact(ctx, a.ref, t.UID, w, b.tool+".txt", "text/plain", strings.NewReader(clean))
		if err != nil {
			note = "It could not be kept: " + err.Error() + "."
		} else {
			note, artifact = "All of it is in the artifact "+kept.ID+".", kept.ID
		}
	}
	head, tail := strings.ToValidUTF8(clean[:keptText], ""), strings.ToValidUTF8(clean[len(clean)-keptText:], "")
	return fmt.Sprintf("%s\n\n(%d bytes left out. %s)\n\n%s", head, len(clean)-len(head)-len(tail), note, tail), artifact
}

// collect makes artifacts of new files in the sandbox. It returns them by hash.
func (t *talk) collect(ctx context.Context, x *session, lines *[]string) (saved map[string]string, ids []string) {
	a := t.a
	saved = map[string]string{}
	w := a.Team.ArtifactWorkspace(a.Member)
	if w == "" {
		return saved, nil
	}
	n := 0
	say := func(format string, args ...any) {
		if n++; n <= maxListed {
			*lines = append(*lines, fmt.Sprintf(format, args...))
		}
	}
	err := x.Collect(ctx, func(name string, _ int64, r io.Reader) error {
		head := make([]byte, 512)
		k, err := io.ReadFull(r, head)
		if err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return err
		}
		typ := mime.TypeByExtension(path.Ext(name))
		if typ == "" {
			typ = http.DetectContentType(head[:k])
		}
		kept, err := a.h.Control.StoreArtifact(ctx, a.ref, t.UID, w, name, typ, io.MultiReader(bytes.NewReader(head[:k]), r))
		var refused *control.Error
		switch {
		case err == nil:
			saved[kept.Hash] = kept.ID
			ids = append(ids, kept.ID)
			say("saved %s: %s", kept.ID, kept.Name)
			return nil
		case errors.As(err, &refused):
			if len(name) > maxFileName { // not cut, since it could hold a secret
				say("not saved: a file whose name has %d bytes: %s", len(name), refused.Message)
				return nil
			}
			say("not saved: %q: %s", name, refused.Message)
			return nil
		}
		return err
	})
	if n > maxListed {
		*lines = append(*lines, fmt.Sprintf("and %d more files", n-maxListed))
	}
	if err != nil {
		a.h.Log.Warn("cannot collect the files of a tool server", "agent", a.Address, "error", err)
		*lines = append(*lines, "Not all new files could be saved.")
	}
	return saved, ids
}

// keepImage makes an artifact of an image in a result, and shows it to a model
// that can see it.
func (t *talk) keepImage(ctx context.Context, b builtinTool, i mcp.Image, saved map[string]string, r *model.ToolResult, f *control.Finish, lines *[]string) {
	a := t.a
	w := a.Team.ArtifactWorkspace(a.Member)
	if w == "" {
		*lines = append(*lines, "(An image is left out, because you may not add artifacts.)")
		return
	}
	name := b.tool
	typ, unfit := model.ImageType(i.Data)
	if unfit != nil {
		typ = "application/octet-stream"
	} else {
		name += "." + path.Base(typ)
	}
	sum := sha256.Sum256(i.Data)
	hash := hex.EncodeToString(sum[:])
	if saved[hash] == "" { // else the server has also saved it as a file
		kept, err := a.h.Control.StoreArtifact(ctx, a.ref, t.UID, w, name, typ, bytes.NewReader(i.Data))
		if err != nil {
			*lines = append(*lines, "(An image could not be kept: "+err.Error()+")")
			return
		}
		hash = kept.Hash
		saved[hash] = kept.ID
		f.Artifacts = append(f.Artifacts, kept.ID)
		*lines = append(*lines, fmt.Sprintf("image %s: %s", kept.ID, kept.Name))
	}
	switch {
	case unfit != nil:
		*lines = append(*lines, "You cannot see it: "+unfit.Error()+".")
	case a.Endpoint.SeesImages(a.Role.Model.Name):
		r.Images = append(r.Images, model.Image{Type: typ, Hash: hash})
	}
}
