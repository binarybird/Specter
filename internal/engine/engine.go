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
	// ModelCall adds messages to a task's conversation and asks for the next reply.
	ModelCall struct {
		Task   string
		Append []model.Message
	}
	ToolCall struct {
		Task string
		Call model.ToolCall
	}
	TaskUpdate struct{ Task, State, Reason string }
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
	// TaskAssigned starts a task, or continues one from its stored conversation.
	TaskAssigned struct {
		Task    string
		History []model.Message
	}
	ModelResult struct {
		Task  string
		Reply model.Message
		Err   *Error
	}
	ToolResult struct {
		Task      string
		Result    model.ToolResult
		TaskEnded bool
	}
	TaskCancelled struct{ Task string }
	Stop          struct{}
)

func (Welcome) toEngine()       {}
func (TaskAssigned) toEngine()  {}
func (ModelResult) toEngine()   {}
func (ToolResult) toEngine()    {}
func (TaskCancelled) toEngine() {}
func (Stop) toEngine()          {}

type Error struct{ Code, Message string }
