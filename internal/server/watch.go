package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"specter/api"
	"specter/internal/control"
	"specter/internal/spec"
)

// watches are the answers that go on. They only read, and hold no connection
// to the database between two looks, so no run ever waits for one.
type watches struct {
	most   int           // at a time
	apart  time.Duration // from one look to the next, at least
	poll   time.Duration // for changes that nothing signals
	quiet  time.Duration // after which a bookmark shows that the connection works
	unread time.Duration // how long a reader may take nothing
	looks  chan struct{} // has room for the looks at a time: agents use the same connections to the database

	mu     sync.Mutex
	open   int
	lines  map[*http.ResponseController]bool // that are being written
	ending chan struct{}

	looking func(int32) // for tests: one look more or less, if set
}

func newWatches() watches {
	return watches{most: 100, apart: 250 * time.Millisecond, poll: 500 * time.Millisecond, quiet: 15 * time.Second, unread: 30 * time.Second,
		looks: make(chan struct{}, 2), lines: map[*http.ResponseController]bool{}, ending: make(chan struct{})}
}

func (w *watches) begin() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.open >= w.most {
		return &control.Error{Code: api.RateLimited, Message: "too many watches are open. Close one, or try again later", Retry: api.RetryAfter}
	}
	w.open++
	return nil
}

func (w *watches) done() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.open--
}

func (w *watches) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.open
}

func (w *watches) end() {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.ending:
	default:
		close(w.ending)
	}
	for l := range w.lines { // a reader that takes nothing does not hold up the end
		l.SetWriteDeadline(time.Now())
	}
}

// writing gives the next line its time, and reports whether there may be one.
func (w *watches) writing(l *http.ResponseController) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	select {
	case <-w.ending:
		return false
	default:
	}
	w.lines[l] = true
	l.SetWriteDeadline(time.Now().Add(w.unread))
	return true
}

func (w *watches) written(l *http.ResponseController) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.lines, l)
	l.SetWriteDeadline(time.Time{}) // the connection may serve other requests
}

// inTurn lets only some looks happen at a time.
func (w *watches) inTurn(l look) look {
	return func(ctx context.Context, position string) ([]any, string, bool, error) {
		select {
		case w.looks <- struct{}{}:
			defer func() { <-w.looks }()
		case <-ctx.Done():
			return nil, "", false, ctx.Err()
		case <-w.ending:
			return nil, "", false, &control.Error{Code: api.Unavailable, Message: "the server is stopping", Retry: api.RetrySameKey}
		}
		if w.looking != nil {
			w.looking(1)
			defer w.looking(-1)
		}
		return l(ctx, position)
	}
}

// look finds what to tell since a position, and the next position. Without a
// position it finds everything. It is called by one goroutine, and may remember
// what it told. last is true if nothing more can come.
type look func(ctx context.Context, position string) (events []any, next string, last bool, err error)

// watchAnswer is an answer that goes on until the reader or the server ends it.
type watchAnswer struct {
	c        *call
	look     look
	bookmark func(position string) any
	events   []any // of the first look
	position string
	last     bool
}

// watch takes the first look before the answer begins, so that what is wrong
// with the request still gets its status.
func (c *call) watch(ctx context.Context, reset any, bookmark func(string) any, l look) (any, error) {
	w := &c.srv.watches
	if err := w.begin(); err != nil {
		return nil, err
	}
	after := c.URL.Query().Get("after")
	l = w.inTurn(l)
	events, next, last, err := l(ctx, after)
	if err != nil {
		w.done()
		return nil, err
	}
	if after == "" {
		events = append([]any{reset}, events...)
	}
	return &watchAnswer{c, l, bookmark, events, next, last}, nil
}

func (a *watchAnswer) send(out http.ResponseWriter) {
	w, ctx := &a.c.srv.watches, a.c.Context()
	defer w.done()
	h := out.Header()
	h.Set("Content-Type", "application/x-ndjson")
	h.Set("Cache-Control", "no-store")
	lines, flush := json.NewEncoder(out), http.NewResponseController(out)
	defer w.written(flush)
	tell := func(events []any, position string) bool {
		for _, e := range append(events, a.bookmark(position)) {
			if !w.writing(flush) || lines.Encode(e) != nil {
				return false
			}
		}
		return flush.Flush() == nil
	}
	if !tell(a.events, a.position) {
		return
	}
	a.events = nil
	told := time.Now()
	for changed := a.c.control.Changed(); !a.last; {
		select {
		case <-ctx.Done():
			return
		case <-w.ending:
			return
		case <-time.After(w.apart):
		}
		select {
		case <-ctx.Done():
			return
		case <-w.ending:
			return
		case <-changed:
		case <-time.After(w.poll - w.apart):
		}
		changed = a.c.control.Changed() // before looking, so that nothing is missed
		events, next, last, err := a.look(ctx, a.position)
		if err != nil {
			// The reader asks again, and is told then.
			if ctx.Err() == nil && control.Code(err) == "" {
				a.c.srv.log.Error("a watch ends early", "request", a.c.by.RequestID, "error", err)
			}
			return
		}
		a.position, a.last = next, last
		if len(events) > 0 || time.Since(told) >= w.quiet {
			if !tell(events, next) {
				return
			}
			told = time.Now()
		}
	}
}

func digest(v any) [32]byte {
	b, _ := json.Marshal(v)
	return sha256.Sum256(b)
}

func watchAll(ctx context.Context, c *call) (any, error) {
	project := c.URL.Query().Get("project")
	if project != "" && !spec.ValidName(project) {
		return nil, invalid("project is not a name")
	}
	told := map[string][32]byte{} // what was told last, by UID
	var gone []string             // told in the last look
	return c.watch(ctx, api.Event{Type: api.EventReset}, func(p string) any { return api.Event{Type: api.EventBookmark, Position: p} },
		func(ctx context.Context, position string) (events []any, next string, last bool, err error) {
			all, next, err := c.control.ChangesSince(ctx, position, project)
			if err != nil {
				return nil, "", false, err
			}
			uids, deleted := []string{}, []string(nil)
			for _, o := range all {
				if o.Key.Kind == "TeamRun" && !o.Deleted {
					uids = append(uids, o.UID)
				}
			}
			runs := map[string]*api.RunSummary{}
			if len(uids) > 0 {
				found, _, err := c.control.Runs(ctx, control.FleetFilter{UIDs: uids})
				if err != nil {
					return nil, "", false, err
				}
				for i := range found {
					runs[found[i].UID] = &found[i]
				}
			}
			for _, o := range all {
				e := api.Event{Type: api.EventChanged, Object: &api.ObjectRef{UID: o.UID, Project: o.Key.Project, Kind: o.Key.Kind, Name: o.Key.Name, Revision: o.Revision}}
				if o.Deleted {
					deleted = append(deleted, o.UID)
					delete(told, o.UID)
					if e.Type = api.EventDeleted; !slices.Contains(gone, o.UID) {
						events = append(events, e)
					}
					continue
				}
				if o.Key.Kind == "TeamRun" {
					if e.Run = runs[o.UID]; e.Run == nil {
						continue // deleted meanwhile, which the next look finds
					}
				}
				now := digest(e)
				if e.Run == nil { // a secret's values can change without its revision
					now = digest([]any{e, o.Change})
				}
				if told[o.UID] != now {
					told[o.UID] = now
					events = append(events, e)
				}
			}
			gone = deleted
			return events, next, false, nil
		})
}

func watchRun(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	first := true
	var uid, gone string // of the run that was told last, and of the one whose end was
	var told [32]byte
	return c.watch(ctx, api.RunEvent{Type: api.EventReset}, func(p string) any { return api.RunEvent{Type: api.EventBookmark, Position: p} },
		func(ctx context.Context, position string) (events []any, next string, last bool, err error) {
			all, next, err := c.control.ChangesSince(ctx, position, k.Project)
			if err != nil {
				return nil, "", false, err
			}
			changed := false
			for _, o := range all {
				if o.Key != k {
					continue
				}
				changed = true
				if o.Deleted && o.UID != gone {
					gone = o.UID
					events = append(events, api.RunEvent{Type: api.EventDeleted})
				}
			}
			if !changed && !first {
				return nil, next, false, nil
			}
			s, err := c.control.Get(ctx, k)
			if control.Code(err) == api.NotFound && (!first || len(events) > 0) {
				first = false
				return events, next, false, nil // it may come back
			}
			if err != nil {
				return nil, "", false, err
			}
			first = false
			if position != "" && !changed {
				return nil, next, false, nil
			}
			run, err := publicRun(s)
			if err != nil {
				return nil, "", false, err
			}
			if now := digest(run); s.UID != uid || now != told {
				uid, told = s.UID, now
				events = append(events, api.RunEvent{Type: api.EventChanged, Run: run})
			}
			return events, next, false, nil
		})
}

func publicRun(s control.Stored) (*api.Run, error) {
	o, err := public(s)
	if err != nil {
		return nil, err
	}
	r := &api.Run{APIVersion: o.APIVersion, Kind: o.Kind, Metadata: o.Metadata, Spec: o.Spec}
	return r, json.Unmarshal(o.Status, &r.Status)
}

func watchTranscript(ctx context.Context, c *call) (any, error) {
	k, err := c.key()
	if err != nil {
		return nil, err
	}
	agent := ""
	told := map[string]int64{} // the last number, by conversation
	return c.watch(ctx, api.TurnEvent{Type: api.EventReset}, func(p string) any { return api.TurnEvent{Type: api.EventBookmark, Position: p} },
		func(ctx context.Context, position string) (events []any, next string, last bool, err error) {
			if agent == "" {
				if agent, err = c.control.OpenTranscript(ctx, c.by, k, c.PathValue("agent")); err != nil {
					return nil, "", false, err
				}
			}
			all, next, exists, err := c.control.TurnsSince(ctx, agent, position)
			if err != nil {
				return nil, "", false, err
			}
			for _, t := range all {
				if t.Number <= told[t.Conversation] {
					continue
				}
				told[t.Conversation] = t.Number
				shown := turn(t.Turn)
				events = append(events, api.TurnEvent{Type: api.EventChanged, Conversation: t.Conversation, Kind: t.Kind, Task: t.Task, Number: t.Number, Turn: &shown})
			}
			if !exists {
				events = append(events, api.TurnEvent{Type: api.EventDeleted})
			}
			return events, next, !exists, nil
		})
}
