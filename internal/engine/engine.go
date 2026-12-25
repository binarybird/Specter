// Package engine decides what an agent does next. An engine only exchanges
// messages with its agent, which checks and carries out everything it asks for.
// External agents will use the same messages over a network.
package engine

import (
	"context"

	"specter.dev/specter/internal/model"
)

const Protocol = 1

type Engine interface {
	// Run returns nil after Stop, and otherwise the reason it cannot go on.
	Run(ctx context.Context, p Port) error
}

type Port interface {
	Send(ctx context.Context, m FromEngine) error
	Recv(ctx context.Context) (ToEngine, error)
}

type FromEngine interface{ fromEngine() }

type (
	Hello struct{ Protocol int }
	// ModelCall adds messages to a conversation and asks for the next reply.
	// Read names the delivered messages among those added, which come first and
	// in the same order.
	ModelCall struct {
		Conversation string
		Append       []model.Message
		Read         []string
	}
	ToolCall struct {
		Conversation string
		Call         model.ToolCall
	}
	TaskUpdate struct{ Conversation, State, Reason string }
)

func (Hello) fromEngine()      {}
func (ModelCall) fromEngine()  {}
func (ToolCall) fromEngine()   {}
func (TaskUpdate) fromEngine() {}

type ToEngine interface{ toEngine() }

type (
	Welcome struct {
		Address string
		Epoch   int64
	}
	// Opened starts a conversation, or continues one from what is stored.
	Opened struct {
		Conversation, Kind string // Kind is task, review or general
		History            []model.Message
		Resting            bool // there is nothing to do until something is delivered
		// Reminder is what to tell a model that stops now. If empty, it may.
		Reminder string
		Unread   []Deliver // messages that no committed turn has read
	}
	// Deliver hands over a message from outside the conversation. It is
	// delivered again after a restart, until a ModelCall has read it.
	Deliver struct {
		Conversation, ID string
		Message          model.Message
	}
	ModelResult struct {
		Conversation string
		Reply        model.Message
		Reminder     string // as in Opened
		Err          *Error
	}
	ToolResult struct {
		Conversation string
		Result       model.ToolResult
		Rest         bool // wait for a delivery before the next model call
	}
	Closed struct{ Conversation string }
	Stop   struct{}
)

func (Welcome) toEngine()     {}
func (Opened) toEngine()      {}
func (Deliver) toEngine()     {}
func (ModelResult) toEngine() {}
func (ToolResult) toEngine()  {}
func (Closed) toEngine()      {}
func (Stop) toEngine()        {}

type Error struct{ Code, Message string }
