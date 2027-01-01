package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"specter/api"
	"specter/internal/audit"
	"specter/internal/control"
	"specter/internal/db/dbtest"
	"specter/internal/model"
	"specter/internal/spec"
)

// open starts a watch. next gives the next line, and fails after a while.
func open[T any](r *rig, path string) (next func() T, end func()) {
	r.Helper()
	ctx, cancel := context.WithCancel(r.Context())
	req, _ := http.NewRequestWithContext(ctx, "GET", r.url+path, nil)
	req.Header.Set("Authorization", "Bearer secret-token")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Fatal(err)
	}
	if res.StatusCode != 200 {
		r.Fatalf("%s: status %d", path, res.StatusCode)
	}
	lines := make(chan []byte)
	go func() {
		defer close(lines)
		for s := bufio.NewReader(res.Body); ; {
			b, err := s.ReadBytes('\n')
			if err != nil {
				return
			}
			select {
			case lines <- b:
			case <-ctx.Done():
				return
			}
		}
	}()
	end = func() { cancel(); res.Body.Close() }
	r.Cleanup(end)
	return func() (v T) {
		r.Helper()
		select {
		case b, ok := <-lines:
			if !ok {
				r.Fatalf("%s has ended", path)
			}
			if err := json.Unmarshal(b, &v); err != nil {
				r.Fatalf("%s: %v", b, err)
			}
		case <-time.After(10 * time.Second):
			r.Fatalf("%s tells nothing", path)
		}
		return v
	}, end
}

// batch reads up to the next bookmark.
func batch(r *rig, next func() api.Event) (all []api.Event, position string) {
	r.Helper()
	for {
		e := next()
		if e.Type == api.EventBookmark {
			return all, e.Position
		}
		all = append(all, e)
	}
}

func runBatch(r *rig, next func() api.RunEvent) (all []api.RunEvent, position string) {
	r.Helper()
	for {
		e := next()
		if e.Type == api.EventBookmark {
			return all, e.Position
		}
		all = append(all, e)
	}
}

const r1 = "/v1/projects/default/teamruns/r1"

func applied(t *testing.T) *rig {
	t.Helper()
	r := start(t)
	r.want(r.do("POST", "/v1/apply", "1", applyBody(t)), 200)
	return r
}

func TestWatchAll(t *testing.T) {
	r := applied(t)
	next, _ := open[api.Event](r, "/v1/watch")
	all, _ := batch(r, next)
	if len(all) < 2 || all[0].Type != api.EventReset || all[0].Object != nil {
		t.Fatalf("%+v", all)
	}
	kinds := map[string]bool{}
	for _, e := range all[1:] {
		kinds[e.Object.Kind] = true
		if e.Type != api.EventChanged || (e.Run != nil) != (e.Object.Kind == "TeamRun") {
			t.Errorf("%+v", e)
		}
	}
	if len(kinds) != 5 {
		t.Errorf("kinds %v", kinds)
	}
	elsewhere, _ := open[api.Event](r, "/v1/watch?project=elsewhere")
	if all, _ := batch(r, elsewhere); len(all) != 1 {
		t.Errorf("of another project: %+v", all)
	}

	// until waits for an event, and returns it.
	until := func(what string, ok func(api.Event) bool) api.Event {
		t.Helper()
		for range 50 {
			if e := next(); ok(e) {
				return e
			}
		}
		t.Fatalf("no event: %s", what)
		return api.Event{}
	}
	r.want(r.do("POST", r1+"/pause", "2", ""), 200)
	e := until("paused", func(e api.Event) bool { return e.Run != nil && e.Run.Paused })
	r.want(r.do("POST", r1+"/cancel", "3", ""), 200)
	until("cancelled", func(e api.Event) bool { return e.Run != nil && e.Run.Phase == "Cancelled" })
	r.want(r.do("DELETE", r1, "4", ""), 200)
	until("deleted", func(d api.Event) bool {
		return d.Type == api.EventDeleted && *d.Object == api.ObjectRef{UID: e.Object.UID, Project: "default", Kind: "TeamRun", Name: "r1"}
	})
	r.want(r.do("POST", "/v1/apply", "5", strings.ReplaceAll(applyBody(t), `"project":"default"`, `"project":"elsewhere"`)), 200)
	for range 5 {
		if e := elsewhere(); e.Object != nil && e.Object.Project != "elsewhere" {
			t.Errorf("%+v", e)
		}
	}
}

func TestWatchRunMatchesGet(t *testing.T) {
	r := full(t)
	next, _ := open[api.RunEvent](r, r1+"/watch")
	same := func() {
		t.Helper()
		want := r.do("GET", r1, "", "")
		r.want(want, 200)
		var got []byte
		for range 20 {
			all, _ := runBatch(r, next)
			if len(all) == 0 {
				continue
			}
			got, _ = json.Marshal(all[len(all)-1].Run)
			var a, b any
			json.Unmarshal(got, &a)
			json.Unmarshal([]byte(want.body), &b)
			x, _ := json.Marshal(a)
			y, _ := json.Marshal(b)
			if bytes.Equal(x, y) {
				return
			}
		}
		t.Fatalf("the watch says\n%s\nand a read\n%s", got, want.body)
	}
	same()
	ctx := t.Context()
	res, err := r.control.Reserve(ctx, r.ref, r.conv, spec.Budget{Tokens: 100, Turns: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.control.CommitReply(ctx, r.ref, res.ID, nil, nil, model.Message{Role: "assistant", Text: "Next."}, &model.Usage{Tokens: 42}, time.Second); err != nil {
		t.Fatal(err)
	}
	same()
	r.want(r.do("POST", r1+"/agents/lead-0/pause", "p", ""), 200)
	same()
	r.want(r.do("POST", r1+"/cancel", "c", ""), 200)
	same()
}

func TestWatchRunGone(t *testing.T) {
	r := applied(t)
	r.want(r.do("GET", "/v1/projects/default/teamruns/r2/watch", "", ""), 404, "NotFound")
	next, _ := open[api.RunEvent](r, r1+"/watch")
	all, at := runBatch(r, next)
	if len(all) != 2 || all[0].Type != api.EventReset || all[1].Run.Metadata.Name != "r1" {
		t.Fatalf("%+v", all)
	}
	r.want(r.do("POST", r1+"/cancel", "2", ""), 200)
	r.want(r.do("DELETE", r1, "3", ""), 200)
	for e := next(); e.Type != api.EventDeleted; e = next() {
	}
	r.want(r.do("POST", "/v1/apply", "4", applyBody(t)), 200)
	e := next()
	for ; e.Type != api.EventChanged; e = next() {
	}
	if e.Run.Metadata.UID == all[1].Run.Metadata.UID || e.Run.Status.Phase != "Running" {
		t.Errorf("%+v", e.Run)
	}
	later, _ := open[api.RunEvent](r, r1+"/watch?after="+at)
	if all, _ := runBatch(r, later); len(all) != 2 || all[0].Type != api.EventDeleted || all[1].Run.Metadata.UID != e.Run.Metadata.UID {
		t.Errorf("after a break: %+v", all)
	}
}

func TestWatchGoesOn(t *testing.T) {
	r := applied(t)
	next, end := open[api.Event](r, "/v1/watch")
	_, at := batch(r, next)
	end()
	r.want(r.do("POST", r1+"/pause", "2", ""), 200)
	next, _ = open[api.Event](r, "/v1/watch?after="+at)
	all, _ := batch(r, next)
	if !slices.ContainsFunc(all, func(e api.Event) bool { return e.Run != nil && e.Run.Paused }) || slices.ContainsFunc(all, func(e api.Event) bool { return e.Type == api.EventReset }) {
		t.Errorf("%+v", all)
	}
	if err := r.control.DeleteOldOperations(t.Context(), time.Now().Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/watch", r1 + "/watch"} {
		r.want(r.do("GET", path+"?after="+at, "", ""), 410, `"RevisionExpired"`)
	}
	r.want(r.do("GET", r1+"/agents/writer-0/transcript/watch?after=x", "", ""), 410, `"RevisionExpired"`)
	r.want(r.do("GET", "/v1/watch?project=A_B", "", ""), 400, "InvalidRequest")
	if n := r.server.watches.count(); n != 1 {
		t.Errorf("%d watches are open after refusals", n)
	}
}

func TestWatchTranscript(t *testing.T) {
	r := full(t)
	reads := func() int {
		es, _, err := r.control.QueryAudit(t.Context(), control.Caller{Actor: admin}, audit.Filter{Stream: "default", Action: "transcript.read"})
		if err != nil {
			t.Fatal(err)
		}
		return len(es)
	}
	const path = r1 + "/agents/lead-0/transcript/watch"
	r.want(r.do("GET", r1+"/agents/nobody-0/transcript/watch", "", ""), 404)
	next, end := open[api.TurnEvent](r, path)
	var numbers []int64
	var at string
	read := func(until int64) {
		t.Helper()
		for e := next(); ; e = next() {
			if b, _ := json.Marshal(e); strings.Contains(string(b), "private") || strings.Contains(string(b), "a-long-secret-value") {
				t.Errorf("%s", b)
			}
			switch {
			case e.Type == api.EventBookmark:
				if at = e.Position; len(numbers) > 0 && numbers[len(numbers)-1] >= until {
					return
				}
			case e.Conversation == r.conv:
				if numbers = append(numbers, e.Number); e.Kind != "task" || e.Task != "a" || e.Turn.Role == "" {
					t.Errorf("%+v", e)
				}
			}
		}
	}
	read(1)
	say := func(text string) {
		t.Helper()
		res, err := r.control.Reserve(t.Context(), r.ref, r.conv, spec.Budget{Tokens: 100, Turns: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.control.CommitReply(t.Context(), r.ref, res.ID, nil, nil, model.Message{Role: "assistant", Text: text}, nil, time.Second); err != nil {
			t.Fatal(err)
		}
	}
	was := numbers[len(numbers)-1]
	say("It is a-long-secret-value.")
	read(was + 1)
	for i, n := range numbers {
		if n != int64(i+1) {
			t.Fatalf("turns %v", numbers)
		}
	}
	if n := reads(); n != 1 {
		t.Errorf("%d entries for one reader", n)
	}
	end()
	say("After the break.")
	numbers = nil
	next, _ = open[api.TurnEvent](r, path+"?after="+at)
	read(was + 2)
	if !slices.Contains(numbers, was+2) || slices.Contains(numbers, 1) {
		t.Errorf("after a break: turns %v", numbers)
	}
	r.want(r.do("POST", r1+"/cancel", "c", ""), 200)
	r.want(r.do("DELETE", r1, "d", ""), 200)
	for e := next(); e.Type != api.EventDeleted; e = next() {
	}
}

func TestWatchEnds(t *testing.T) {
	r := applied(t)
	w := &r.server.watches
	w.unread, w.quiet, w.most = 200*time.Millisecond, 50*time.Millisecond, 3
	closed := func(want int) {
		t.Helper()
		for end := time.Now().Add(10 * time.Second); w.count() != want; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("%d watches are open, not %d", w.count(), want)
			}
		}
	}
	next, end := open[api.Event](r, "/v1/watch")
	batch(r, next)
	if _, at := batch(r, next); at == "" { // though nothing changed
		t.Error("no bookmark")
	}
	closed(1)
	end()
	closed(0)

	w.quiet = time.Minute
	for range 3 {
		n, _ := open[api.Event](r, "/v1/watch")
		batch(r, n)
	}
	r.want(r.do("GET", "/v1/watch", "", ""), 429, "RateLimited")
	r.server.watches.end()
	closed(0)
}

// A reader that takes nothing does not hold the server up, also when it stops.
func TestWatchUnread(t *testing.T) {
	r := full(t)
	w := &r.server.watches
	w.unread = 200 * time.Millisecond
	gone := stalled(r)
	gone()
	w.unread = time.Hour
	gone = stalled(r)
	time.Sleep(50 * time.Millisecond) // so that it is writing
	w.end()
	gone()
}

// stalled starts a watch that is never read. gone waits for its end.
func stalled(r *rig) (gone func()) {
	t := r.T
	t.Helper()
	w := &r.server.watches
	res, err := r.control.Reserve(t.Context(), r.ref, r.conv, spec.Budget{Tokens: 100, Turns: 1})
	if err != nil {
		t.Fatal(err)
	}
	long := model.Message{Role: "assistant", Text: strings.Repeat("more than a connection holds ", 1<<19)}
	if _, err := r.control.CommitReply(t.Context(), r.ref, res.ID, nil, nil, long, nil, time.Second); err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("tcp", strings.TrimPrefix(r.url, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.Write([]byte("GET " + r1 + "/agents/lead-0/transcript/watch HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer secret-token\r\n\r\n"))
	for w.count() == 0 {
		time.Sleep(time.Millisecond)
	}
	return func() {
		t.Helper()
		for began := time.Now(); w.count() != 0; time.Sleep(time.Millisecond) {
			if time.Since(began) > 10*time.Second {
				t.Fatal("the watch stays open")
			}
		}
	}
}

// Agents use the same connections to the database, and come first.
func TestWatchesLookInTurn(t *testing.T) {
	r := applied(t)
	w := &r.server.watches
	var now, most atomic.Int32
	w.looking = func(d int32) {
		if n := now.Add(d); n > most.Load() {
			most.Store(n)
		}
	}
	for range 30 {
		next, _ := open[api.RunEvent](r, r1+"/watch")
		runBatch(r, next)
	}
	for i := range 20 {
		r.want(r.do("POST", r1+[]string{"/pause", "/resume"}[i%2], fmt.Sprint("k", i), ""), 200)
		time.Sleep(30 * time.Millisecond)
	}
	if most.Load() != 2 {
		t.Errorf("%d looks at a time", most.Load())
	}
}

// A server that stops does not wait for those who watch.
func TestDevStopsWhileWatched(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	ctx, cancel := context.WithCancel(t.Context())
	data := t.TempDir()
	ended := make(chan error, 1)
	go func() {
		ended <- Dev(ctx, DevOptions{Data: data, Listen: "127.0.0.1:0", Database: dbtest.OwnerURL(dbtest.New(t)), Script: strings.NewReader("replies: [{text: a}]"), Log: io.Discard})
	}()
	read := func(name string) string {
		for range 1000 {
			if b, err := os.ReadFile(filepath.Join(data, name)); err == nil && len(b) > 0 {
				return strings.TrimSpace(string(b))
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("there is no %s", name)
		return ""
	}
	req, _ := http.NewRequest("GET", read("address")+"/v1/watch", nil)
	req.Header.Set("Authorization", "Bearer "+read("token"))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if _, err := bufio.NewReader(res.Body).ReadBytes('\n'); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	cancel()
	if err := <-ended; err != nil || time.Since(began) > 4*time.Second {
		t.Errorf("it stopped after %v: %v", time.Since(began), err)
	}
}
