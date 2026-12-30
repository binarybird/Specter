package controller

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type fake struct {
	mu       sync.Mutex
	done     map[string]int
	changed  chan struct{}
	cleaned  int
	retained int
}

func (f *fake) Changed() <-chan struct{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.changed
}
func (f *fake) ActiveRuns(context.Context) ([]string, error) { return []string{"bad", "good"}, nil }
func (f *fake) DeleteOldOperations(context.Context, time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cleaned++
	return nil
}
func (f *fake) Retain(context.Context, time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retained++
	return errors.New("no space")
}
func (f *fake) Reconcile(_ context.Context, run string, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.done[run]++
	if run == "bad" {
		return errors.New("broken")
	}
	return nil
}

func (f *fake) count(run string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.done[run]
}

func TestControllerKeepsGoing(t *testing.T) {
	f := &fake{done: map[string]int{}, changed: make(chan struct{})}
	var log bytes.Buffer
	c, cancel := context.WithCancel(context.Background())
	ended := make(chan error)
	go func() { ended <- New(f, slog.New(slog.NewTextHandler(&log, nil))).Run(c) }()
	for i := 1; i <= 5; i++ {
		for f.count("good") < i {
			time.Sleep(time.Millisecond)
		}
		f.mu.Lock()
		close(f.changed) // it looks again at once
		f.changed = make(chan struct{})
		f.mu.Unlock()
	}
	cancel()
	if err := <-ended; err != nil {
		t.Error(err)
	}
	if n := strings.Count(log.String(), "broken"); n != 1 || f.count("bad") < 5 || f.cleaned != 1 {
		t.Errorf("logged %d times, tried %d times, cleaned %d times", n, f.count("bad"), f.cleaned)
	}
}

func TestRetentionLoop(t *testing.T) {
	for _, tt := range []struct {
		every time.Duration
		want  func(n int) bool
	}{{0, func(n int) bool { return n == 1 }}, {time.Millisecond, func(n int) bool { return n > 1 }}} {
		f := &fake{done: map[string]int{}, changed: make(chan struct{})}
		var log bytes.Buffer
		c := New(f, slog.New(slog.NewTextHandler(&log, nil)))
		if c.retainEvery != time.Hour {
			t.Errorf("every %s", c.retainEvery)
		}
		if tt.every != 0 {
			c.retainEvery = tt.every
		}
		limited, stop := context.WithTimeout(context.Background(), 700*time.Millisecond)
		if err := c.Run(limited); err != nil {
			t.Error(err)
		}
		stop()
		if !tt.want(f.retained) || !strings.Contains(log.String(), "no space") || f.count("good") < 2 {
			t.Errorf("every %s: retained %d times, reconciled %d times\n%s", tt.every, f.retained, f.count("good"), log.String())
		}
	}
}
