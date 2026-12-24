package actor

import (
	"context"
	"errors"
	"fmt"

	"ergo.services/ergo"
	"ergo.services/ergo/act"
	"ergo.services/ergo/gen"
)

type ergoSystem struct {
	node    gen.Node
	watcher gen.PID
	mailbox int64
}

// NewErgo starts an Ergo node without networking.
func NewErgo(name string, mailbox int64) (System, error) {
	var o gen.NodeOptions
	o.Network.Mode = gen.NetworkModeDisabled
	o.Log.Level = gen.LogLevelDisabled // the host logs what matters
	o.Log.DefaultLogger.Disable = true
	node, err := ergo.StartNode(gen.Atom(name+"@localhost"), o)
	if err != nil {
		return nil, fmt.Errorf("start the actor system: %w", err)
	}
	// The watcher's mailbox has no limit, because it must never miss an exit.
	w, err := node.Spawn(func() gen.ProcessBehavior { return &watcher{} }, gen.ProcessOptions{})
	if err != nil {
		node.StopForce()
		return nil, fmt.Errorf("start the actor system: %w", err)
	}
	return &ergoSystem{node, w, mailbox}, nil
}

type process struct {
	act.Actor
	handler Handler
}

func (p *process) Init(args ...any) error {
	p.handler = args[0].(Handler)
	return nil
}

func (p *process) HandleMessage(_ gen.PID, m any) error { return p.handler.Handle(m) }

type watch struct {
	pid    gen.PID
	onExit func(error)
	ready  chan error
}

// watcher reports each actor's end. Ergo's supervisors are not used: the host
// decides about restarts, and group supervisors can get stuck.
type watcher struct {
	act.Actor
	watched map[gen.PID]func(error)
}

func (w *watcher) Init(...any) error {
	w.watched = map[gen.PID]func(error){}
	return nil
}

func (w *watcher) HandleMessage(_ gen.PID, m any) error {
	switch m := m.(type) {
	case watch:
		err := w.MonitorPID(m.pid)
		if err == nil {
			w.watched[m.pid] = m.onExit
		}
		m.ready <- err
	case gen.MessageDownPID:
		if onExit := w.watched[m.PID]; onExit != nil {
			delete(w.watched, m.PID)
			go onExit(m.Reason)
		}
	}
	return nil
}

func (s *ergoSystem) Start(name string, h Handler, onExit func(error)) (Ref, error) {
	pid, err := s.node.Spawn(func() gen.ProcessBehavior { return &process{} }, gen.ProcessOptions{MailboxSize: s.mailbox}, h)
	if err != nil {
		return Ref{}, fmt.Errorf("start actor %s: %w", name, err)
	}
	// Wait until it is watched, so that no message can end it unnoticed.
	ready := make(chan error, 1)
	if err = s.node.Send(s.watcher, watch{pid, onExit, ready}); err == nil {
		err = <-ready
	}
	if err != nil {
		s.node.Kill(pid)
		return Ref{}, fmt.Errorf("watch actor %s: %w", name, err)
	}
	return Ref{pid}, nil
}

func (s *ergoSystem) Send(r Ref, m any) error {
	err := s.node.Send(r.id, m)
	switch {
	case errors.Is(err, gen.ErrProcessMailboxFull):
		return ErrFull
	case errors.Is(err, gen.ErrProcessUnknown), errors.Is(err, gen.ErrProcessTerminated), errors.Is(err, gen.ErrNodeTerminated):
		return ErrGone
	}
	return err
}

func (s *ergoSystem) Kill(r Ref) error {
	err := s.node.Kill(r.id.(gen.PID))
	if errors.Is(err, gen.ErrProcessUnknown) {
		return nil
	}
	return err
}

func (s *ergoSystem) Stop(ctx context.Context) error {
	done := make(chan struct{})
	go func() { s.node.StopForce(); s.node.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
