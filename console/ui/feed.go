package ui

import (
	"context"
	"errors"
	"time"

	tea "charm.land/bubbletea/v2"

	"specter/api"
	"specter/client"
)

// again is how long to wait before a watch that could not begin is tried again.
var again = 5 * time.Second

// temporary reports whether something may work later without any change.
func temporary(err error) bool {
	var refused *api.Error
	return err != nil && (!errors.As(err, &refused) || refused.Retry == api.RetrySameKey || refused.Retry == api.RetryAfter)
}

// feed follows one watch, in a goroutine of its own, until it is closed.
type feed[T any] struct {
	news  chan news[T]
	close context.CancelFunc

	lost  error     // why there is no connection, if so
	since time.Time // when it was lost
	end   error     // why the watch is over, if so
}

// news is an event, or something about the watch itself.
type news[T any] struct {
	event T
	lost  error
	back  bool
	end   error
}

// fed is the message that brings news. Everything there is comes at once, so
// that a thousand events do not mean a thousand updates.
type fed[T any] struct {
	from *feed[T]
	news []news[T]
}

func follow[T any](ctx context.Context, watch func(context.Context, client.WatchOptions, func(T) error) error) *feed[T] {
	ctx, cancel := context.WithCancel(ctx)
	f := &feed[T]{news: make(chan news[T], 1024), close: cancel}
	send := func(n news[T]) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case f.news <- n:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	go func() {
		defer close(f.news)
		broken := false
		o := client.WatchOptions{Connection: func(err error) {
			if err != nil {
				broken = true
				send(news[T]{lost: err})
			}
		}}
		for {
			err := watch(ctx, o, func(e T) error {
				if broken {
					broken = false
					send(news[T]{back: true})
				}
				return send(news[T]{event: e})
			})
			if err != nil && !temporary(err) {
				send(news[T]{end: err})
				return
			}
			if err == nil {
				err = errors.New("the connection has ended")
			}
			broken = true
			if send(news[T]{lost: err}) != nil {
				return
			}
			select {
			case <-time.After(again):
			case <-ctx.Done():
				return
			}
		}
	}()
	return f
}

// next waits for news. It gives nil once the feed is over.
func (f *feed[T]) next() tea.Cmd {
	return func() tea.Msg {
		n, ok := <-f.news
		if !ok {
			return nil
		}
		all := []news[T]{n}
		for len(all) < 5000 {
			select {
			case n, ok := <-f.news:
				if !ok {
					return fed[T]{f, all}
				}
				all = append(all, n)
				continue
			default:
			}
			break
		}
		return fed[T]{f, all}
	}
}

// take gives each event to fn, and notes what happened to the connection.
func (f *feed[T]) take(all []news[T], now time.Time, fn func(T)) {
	for _, n := range all {
		switch {
		case n.end != nil:
			f.end, f.lost = n.end, nil
		case n.lost != nil:
			if f.lost == nil {
				f.since = now
			}
			f.lost = n.lost
		case n.back:
			f.lost = nil
		default:
			fn(n.event)
		}
	}
}
