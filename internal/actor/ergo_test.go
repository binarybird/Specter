package actor

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type handler func(any) error

func (h handler) Handle(m any) error { return h(m) }

func system(t *testing.T, mailbox int64) System {
	t.Helper()
	s, err := NewErgo("test", mailbox)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := s.Stop(ctx); err != nil {
			t.Error(err)
		}
	})
	return s
}

func TestOrder(t *testing.T) {
	s := system(t, 1000)
	got := make(chan int, 500)
	ref, err := s.Start("a", handler(func(m any) error { got <- m.(int); return nil }), func(error) {})
	if err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		if err := s.Send(ref, i); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 500 {
		if n := <-got; n != i {
			t.Fatalf("got %d, want %d", n, i)
		}
	}
}

func TestExit(t *testing.T) {
	boom := errors.New("boom")
	for name, tt := range map[string]struct {
		end  func(System, Ref)
		want error
	}{
		"error":     {func(s System, r Ref) { s.Send(r, boom) }, boom},
		"panic":     {func(s System, r Ref) { s.Send(r, "panic") }, nil},
		"kill":      {func(s System, r Ref) { s.Kill(r) }, nil},
		"immediate": {nil, boom},
	} {
		t.Run(name, func(t *testing.T) {
			s := system(t, 10)
			var exits atomic.Int32
			reason := make(chan error, 5)
			r, err := s.Start("a", handler(func(m any) error {
				if m == "panic" {
					panic("oh no")
				}
				return m.(error)
			}), func(err error) { exits.Add(1); reason <- err })
			if err != nil {
				t.Fatal(err)
			}
			if tt.end == nil {
				s.Send(r, boom)
			} else {
				tt.end(s, r)
			}
			select {
			case err := <-reason:
				if err == nil || tt.want != nil && !errors.Is(err, tt.want) {
					t.Errorf("reason %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("onExit was not called")
			}
			time.Sleep(50 * time.Millisecond)
			if n := exits.Load(); n != 1 {
				t.Errorf("onExit called %d times", n)
			}
			if err := s.Send(r, 1); !errors.Is(err, ErrGone) {
				t.Errorf("send after exit: %v", err)
			}
		})
	}
}

func TestFull(t *testing.T) {
	s := system(t, 2)
	release := make(chan bool)
	r, _ := s.Start("a", handler(func(any) error { <-release; return nil }), func(error) {})
	var err error
	for range 10 {
		if err = s.Send(r, 1); err != nil {
			break
		}
	}
	if !errors.Is(err, ErrFull) {
		t.Errorf("got %v", err)
	}
	close(release)
}
