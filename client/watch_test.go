package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"specter/api"
)

const (
	resetLine = `{"type":"reset"}` + "\n"
	runLine   = `{"type":"changed","run":{"name":"r1"}}` + "\n"
	markLine  = `{"type":"bookmark","position":"p1"}` + "\n"
)

var errEnough = errors.New("enough")

// types follows everything until so many events have come.
func types(t *testing.T, c *Client, o WatchOptions, n int) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var got []string
	err := c.WatchAll(ctx, o, func(e api.Event) error {
		if got = append(got, e.Type); len(got) == n {
			return errEnough
		}
		return nil
	})
	return strings.Join(got, " "), err
}

func queries(all []seen) (out []string) {
	for _, s := range all {
		out = append(out, s.query)
	}
	return out
}

func TestWatchReconnects(t *testing.T) {
	c, all := fake(t, says(200, resetLine+runLine+markLine+runLine), lost, says(503, refusal("Unavailable", "sameKey")), says(200, runLine+markLine))
	got, err := types(t, c, WatchOptions{Project: "p"}, 6)
	if got != "reset changed bookmark changed changed bookmark" || !errors.Is(err, errEnough) {
		t.Errorf("%s, %v", got, err)
	}
	if q := queries(all()); !slices.Equal(q, []string{"project=p", "after=p1&project=p", "after=p1&project=p", "after=p1&project=p"}) {
		t.Errorf("%q", q)
	}
}

func TestWatchStartsAnew(t *testing.T) {
	expired := says(410, refusal(api.RevisionExpired, "no"))
	c, all := fake(t, expired, says(200, resetLine))
	if got, err := types(t, c, WatchOptions{After: "old"}, 1); got != "reset" || !errors.Is(err, errEnough) {
		t.Errorf("%s, %v", got, err)
	}
	if q := queries(all()); !slices.Equal(q, []string{"after=old", ""}) {
		t.Errorf("%q", q)
	}
	c, all = fake(t, expired)
	if _, err := types(t, c, WatchOptions{}, 1); api.Code(err) != api.RevisionExpired || len(all()) != 1 {
		t.Errorf("%d calls, %v", len(all()), err)
	}
}

func TestWatchSilence(t *testing.T) {
	silent := func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, resetLine+markLine)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
	c, all := fake(t, silent, says(200, runLine))
	c.silence = 50 * time.Millisecond
	if got, err := types(t, c, WatchOptions{}, 3); got != "reset bookmark changed" || !errors.Is(err, errEnough) || len(all()) != 2 {
		t.Errorf("%s, %v, %d calls", got, err, len(all()))
	}
	// A reader that takes its time is no silence.
	c, all = fake(t, says(200, resetLine+runLine+markLine))
	c.silence = 50 * time.Millisecond
	n := 0
	err := c.WatchAll(t.Context(), WatchOptions{}, func(api.Event) error {
		if time.Sleep(100 * time.Millisecond); n == 2 {
			return errEnough
		}
		n++
		return nil
	})
	if !errors.Is(err, errEnough) || len(all()) != 1 {
		t.Errorf("%v, %d calls", err, len(all()))
	}
}

func TestWatchStops(t *testing.T) {
	for code, status := range map[string]int{api.NotFound: 404, api.Unauthenticated: 401} {
		for _, first := range []http.HandlerFunc{nil, says(200, resetLine)} {
			answers := []http.HandlerFunc{says(status, refusal(code, "no"))}
			if first != nil {
				answers = append([]http.HandlerFunc{first}, answers...)
			}
			c, all := fake(t, answers...)
			if _, err := types(t, c, WatchOptions{}, 9); api.Code(err) != code || len(all()) != len(answers) {
				t.Errorf("%s: %d calls, %v", code, len(all()), err)
			}
		}
	}
	c, all := fake(t, says(429, refusal(api.RateLimited, "after")))
	if _, err := types(t, c, WatchOptions{}, 1); api.Code(err) != api.RateLimited || len(all()) != attempts {
		t.Errorf("%d calls, %v", len(all()), err)
	}
	c, all = fake(t, says(502, "<html>"))
	if _, err := types(t, c, WatchOptions{}, 1); err == nil || len(all()) != 1 {
		t.Errorf("%d calls, %v", len(all()), err)
	}
	for _, line := range []string{"", resetLine + `{"type":7}`} {
		c, all = fake(t, says(200, line))
		if _, err := types(t, c, WatchOptions{}, 9); err == nil || errors.Is(err, context.DeadlineExceeded) || len(all()) != 1 {
			t.Errorf("%q: %d calls, %v", line, len(all()), err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	c, _ = fake(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, resetLine)
		w.(http.Flusher).Flush()
		cancel()
		<-r.Context().Done()
	})
	if err := c.WatchAll(ctx, WatchOptions{}, func(api.Event) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
}

func TestWatchLongOutage(t *testing.T) {
	began := time.Now()
	if _, err := types(t, New("http://127.0.0.1:1", "tok"), WatchOptions{}, 1); err == nil || !strings.Contains(err.Error(), "Cannot reach") || time.Since(began) > time.Second {
		t.Errorf("after %v: %v", time.Since(began), err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &http.Server{Handler: says(200, resetLine+markLine)}
	go s.Serve(l)
	c := New("http://"+l.Addr().String(), "tok")
	c.wait, c.longest = time.Millisecond, 5*time.Millisecond
	again := &http.Server{Handler: says(200, runLine)}
	defer again.Close()
	n := 0
	err = c.WatchAll(t.Context(), WatchOptions{}, func(e api.Event) error {
		if n++; n == 2 { // gone for more than the attempts of another call
			s.Close()
			time.AfterFunc(300*time.Millisecond, func() {
				l, err := net.Listen("tcp", l.Addr().String())
				if err != nil {
					t.Error(err)
					return
				}
				again.Serve(l)
			})
		}
		if e.Type == api.EventChanged {
			return errEnough
		}
		return nil
	})
	if !errors.Is(err, errEnough) {
		t.Error(err)
	}
}

func TestWatchParts(t *testing.T) {
	c, all := fake(t, says(200, `{"type":"changed","run":{"metadata":{"name":"r1"},"status":{"phase":"Running"}}}`), says(200, `{"type":"changed","number":3,"turn":{"role":"user"}}`))
	err := c.Project("p").WatchRun(t.Context(), "r1", WatchOptions{}, func(e api.RunEvent) error {
		if e.Run.Status.Phase != "Running" {
			t.Errorf("%+v", e)
		}
		return errEnough
	})
	if !errors.Is(err, errEnough) {
		t.Error(err)
	}
	err = c.Project("p").WatchTranscript(t.Context(), "r1", "lead-0", WatchOptions{After: "p7"}, func(e api.TurnEvent) error {
		if e.Number != 3 || e.Turn.Role != "user" {
			t.Errorf("%+v", e)
		}
		return errEnough
	})
	if got := all(); !errors.Is(err, errEnough) || got[0].path != "/v1/projects/p/teamruns/r1/watch" || got[1].path != "/v1/projects/p/teamruns/r1/agents/lead-0/transcript/watch" || got[1].query != "after=p7" {
		t.Errorf("%+v, %v", got, err)
	}
	if err := c.Project("p").WatchRun(t.Context(), "..", WatchOptions{}, nil); api.Code(err) != api.InvalidRequest {
		t.Error(err)
	}
}

func TestWatchConnection(t *testing.T) {
	var told []string
	o := WatchOptions{Connection: func(err error) {
		if err == nil {
			told = append(told, "back")
		} else {
			told = append(told, "lost")
		}
	}}
	c, _ := fake(t, says(200, resetLine+markLine), says(503, refusal("Unavailable", "sameKey")), says(200, runLine+runLine))
	if _, err := types(t, c, o, 4); !errors.Is(err, errEnough) || strings.Join(told, " ") != "lost lost back" {
		t.Errorf("%q, %v", told, err)
	}
	// Nothing was lost by a watch that never broke, never started, or starts anew.
	for name, answers := range map[string][]http.HandlerFunc{
		"steady":  {says(200, resetLine+runLine+markLine+runLine)},
		"refused": {says(404, refusal(api.NotFound, "no"))},
	} {
		told = nil
		c, _ = fake(t, answers...)
		if types(t, c, o, 4); len(told) != 0 {
			t.Errorf("%s: %q", name, told)
		}
	}
}
