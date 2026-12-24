// Package actor runs actors. It is the only package that uses Ergo.
package actor

import (
	"context"
	"errors"
)

// Handler receives an actor's messages, one at a time. It must return quickly:
// slow work belongs in a goroutine that sends its result back. An error or a
// panic ends the actor.
type Handler interface{ Handle(msg any) error }

type Ref struct{ id any }

type System interface {
	// Start runs an actor. onExit is called once, when it ends.
	Start(name string, h Handler, onExit func(error)) (Ref, error)
	Send(Ref, any) error
	Kill(Ref) error
	Stop(context.Context) error
}

var (
	ErrGone = errors.New("the actor has ended")
	ErrFull = errors.New("the actor's mailbox is full")
)
