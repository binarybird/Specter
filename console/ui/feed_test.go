package ui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"specter/api"
	"specter/client"
)

// told reads a feed until it has seen so many things, or ends.
func told(t *testing.T, f *feed[string], n int) string {
	t.Helper()
	var all []string
	for len(all) < n {
		got := make(chan any, 1)
		go func() { got <- f.next()() }()
		select {
		case m := <-got:
			if m == nil {
				return strings.Join(append(all, "over"), " ")
			}
			for _, s := range m.(fed[string]).news {
				switch {
				case s.end != nil:
					all = append(all, "end:"+s.end.Error())
				case s.lost != nil:
					all = append(all, "lost")
				case s.back:
					all = append(all, "back")
				default:
					all = append(all, s.event)
				}
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("only %q", all)
		}
	}
	return strings.Join(all, " ")
}

func TestFeed(t *testing.T) {
	again = time.Millisecond
	defer func() { again = 5 * time.Second }()
	calls := 0
	f := follow(t.Context(), func(ctx context.Context, o client.WatchOptions, tell func(string) error) error {
		switch calls++; calls {
		case 1: // it cannot start
			return errors.New("connection refused")
		case 2:
			return &api.Error{Code: api.RateLimited, Retry: api.RetryAfter}
		}
		for _, s := range []string{"a", "b"} {
			tell(s)
		}
		o.Connection(errors.New("broken"))
		o.Connection(errors.New("still broken"))
		o.Connection(nil)
		tell("c")
		return &api.Error{Code: api.NotFound, Message: "gone", Retry: api.RetryNo}
	})
	if got := told(t, f, 99); got != "lost lost back a b lost lost back c end:NotFound: gone over" {
		t.Errorf("%s", got)
	}
}

func TestFeedCloses(t *testing.T) {
	ended := make(chan error, 1)
	f := follow(t.Context(), func(ctx context.Context, _ client.WatchOptions, tell func(string) error) error {
		for {
			if err := tell("more"); err != nil { // nobody reads
				ended <- err
				return err
			}
		}
	})
	f.close()
	select {
	case err := <-ended:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the watch goes on")
	}
}
