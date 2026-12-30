package engine

import (
	"context"
	"reflect"
	"testing"
	"time"

	"specter.dev/specter/internal/model"
)

type port struct {
	in  chan ToEngine
	out chan FromEngine
}

func (p port) Send(ctx context.Context, m FromEngine) error { p.out <- m; return nil }
func (p port) Recv(ctx context.Context) (ToEngine, error) {
	select {
	case m := <-p.in:
		return m, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type rig struct {
	*testing.T
	port
}

func start(t *testing.T) rig {
	r := rig{t, port{make(chan ToEngine, 10), make(chan FromEngine, 10)}}
	done := make(chan error, 1)
	go func() { done <- NewBuiltin().Run(context.Background(), r.port) }()
	t.Cleanup(func() {
		r.in <- Stop{}
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	r.want(Hello{Protocol: Protocol})
	r.in <- Welcome{Address: "r/w-0", Epoch: 1}
	return r
}

func (r rig) want(ms ...FromEngine) {
	r.Helper()
	for _, m := range ms {
		select {
		case got := <-r.out:
			if !reflect.DeepEqual(got, m) {
				r.Fatalf("got %#v, want %#v", got, m)
			}
		case <-time.After(2 * time.Second):
			r.Fatalf("nothing sent, want %#v", m)
		}
	}
}

func (r rig) quiet() {
	r.Helper()
	select {
	case m := <-r.out:
		r.Fatalf("unexpected %#v", m)
	case <-time.After(30 * time.Millisecond):
	}
}

func say(text string) model.Message { return model.Message{Role: "assistant", Text: text} }
func use(ids ...string) model.Message {
	m := model.Message{Role: "assistant"}
	for _, id := range ids {
		m.ToolCalls = append(m.ToolCalls, call(id))
	}
	return m
}
func call(id string) model.ToolCall { return model.ToolCall{ID: id, Name: "x", Args: "{}"} }
func result(id string) ToolResult {
	return ToolResult{Conversation: "t", Result: model.ToolResult{CallID: id, Text: "ok"}}
}
func results(id string) model.Message {
	return model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: id}}}
}

const nudge = "Go on."

var reminder = model.Message{Role: "user", Text: nudge}

func TestHappyPath(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- ModelResult{Conversation: "t", Reply: use("1")}
	r.want(ToolCall{Conversation: "t", Call: call("1")})
	r.in <- Closed{Conversation: "t"}
	r.in <- result("1")
	r.quiet()
}

func TestTwoTools(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- ModelResult{Conversation: "t", Reply: use("1", "2")}
	r.want(ToolCall{Conversation: "t", Call: call("1")}, ToolCall{Conversation: "t", Call: call("2")})
	r.in <- result("2")
	r.quiet()
	r.in <- result("1")
	r.want(ModelCall{Conversation: "t"})
}

func TestRemindOnce(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- ModelResult{Conversation: "t", Reply: say("hm"), Reminder: nudge}
	r.want(ModelCall{Conversation: "t", Append: []model.Message{reminder}})
	r.in <- ModelResult{Conversation: "t", Reply: say("hm"), Reminder: nudge}
	r.want(TaskUpdate{Conversation: "t", State: "Blocked", Reason: "NoProgress"})
	r.quiet()
}

func TestResume(t *testing.T) {
	for name, tt := range map[string]struct {
		history []model.Message
		want    FromEngine
	}{
		"unanswered call":        {[]model.Message{say("a"), use("1", "2"), results("1")}, ToolCall{Conversation: "t", Call: call("2")}},
		"answered":               {[]model.Message{use("1"), results("1")}, ModelCall{Conversation: "t"}},
		"stopped":                {[]model.Message{say("a")}, ModelCall{Conversation: "t", Append: []model.Message{reminder}}},
		"after a summary":        {[]model.Message{{Role: "user", Text: "s", Summary: true}}, ModelCall{Conversation: "t"}},
		"stopped after reminder": {[]model.Message{say("a"), reminder, say("b")}, TaskUpdate{Conversation: "t", State: "Blocked", Reason: "NoProgress"}},
		"progress since":         {[]model.Message{say("a"), reminder, use("1"), results("1"), say("b")}, ModelCall{Conversation: "t", Append: []model.Message{reminder}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			r.in <- Opened{Conversation: "t", History: tt.history, Reminder: nudge}
			r.want(tt.want)
			r.quiet()
		})
	}
}

func cut(text string) model.Message {
	return model.Message{Role: "assistant", Text: text, Cut: true}
}

var goOn = model.Message{Role: "user", Text: cutNotice}

func TestCutReplies(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	again := ModelCall{Conversation: "t", Append: []model.Message{goOn}}
	r.in <- ModelResult{Conversation: "t", Reply: cut("a")}
	r.want(again)
	r.in <- ModelResult{Conversation: "t", Reply: cut("b"), Reminder: nudge}
	r.want(again)
	r.in <- ModelResult{Conversation: "t", Reply: use("1")} // some progress
	r.want(ToolCall{Conversation: "t", Call: call("1")})
	r.in <- result("1")
	r.want(ModelCall{Conversation: "t"})
	for range 2 {
		r.in <- ModelResult{Conversation: "t", Reply: cut("c")}
		r.want(again)
	}
	blocked := TaskUpdate{Conversation: "t", State: "Blocked", Reason: "ReplyTooLong"}
	r.in <- ModelResult{Conversation: "t", Reply: cut("c")}
	r.want(blocked)
	r.quiet()
	help := model.Message{Role: "user", Text: "shorter"}
	r.in <- Deliver{Conversation: "t", ID: "m1", Message: help}
	r.want(ModelCall{Conversation: "t", Append: []model.Message{help}, Read: []string{"m1"}})
	r.in <- ModelResult{Conversation: "t", Reply: cut("d")}
	r.want(again)
}

func TestResumeAfterCut(t *testing.T) {
	again := ModelCall{Conversation: "t", Append: []model.Message{goOn}}
	for name, tt := range map[string]struct {
		history []model.Message
		want    FromEngine
	}{
		"one":        {[]model.Message{cut("a")}, again},
		"two":        {[]model.Message{cut("a"), goOn, cut("b")}, again},
		"three":      {[]model.Message{cut("a"), goOn, cut("b"), reminder, goOn, cut("c")}, TaskUpdate{Conversation: "t", State: "Blocked", Reason: "ReplyTooLong"}},
		"after help": {[]model.Message{cut("a"), goOn, cut("b"), goOn, cut("c"), reminder, cut("d")}, again},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			r.in <- Opened{Conversation: "t", History: tt.history, Reminder: nudge}
			r.want(tt.want)
			r.quiet()
		})
	}
}

func TestCancel(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- Closed{Conversation: "t"}
	r.in <- ModelResult{Conversation: "t", Reply: use("1")}
	r.quiet()
}

func TestModelError(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- ModelResult{Conversation: "t", Err: &Error{Code: "ModelError"}}
	r.quiet()
}

func TestTwoTasks(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.in <- Opened{Conversation: "u", History: []model.Message{use("9")}}
	r.want(ModelCall{Conversation: "t"}, ToolCall{Conversation: "u", Call: call("9")})
	r.in <- ModelResult{Conversation: "t", Reply: use("1")}
	r.want(ToolCall{Conversation: "t", Call: call("1")})
}

func deliver(id string) Deliver {
	return Deliver{Conversation: "t", ID: id, Message: model.Message{Role: "user", Text: "message " + id}}
}

func readCall(ids ...string) ModelCall {
	c := ModelCall{Conversation: "t"}
	for _, id := range ids {
		c.Append, c.Read = append(c.Append, deliver(id).Message), append(c.Read, id)
	}
	return c
}

func TestRestAllowed(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- ModelResult{Conversation: "t", Reply: say("waiting for the others")}
	r.quiet()
	r.in <- deliver("a")
	r.want(readCall("a"))
}

func TestDeliverWakes(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t", Resting: true, History: []model.Message{use("1"), results("1")}, Reminder: nudge}
	r.quiet()
	r.in <- deliver("a")
	r.want(readCall("a"))
}

func TestDeliverDuringCall(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- deliver("a")
	r.in <- deliver("b")
	r.quiet()
	r.in <- ModelResult{Conversation: "t", Reply: say("done"), Reminder: nudge}
	r.want(readCall("a", "b")) // the messages come first; there is no reminder
}

func TestDeliverDuringTools(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- ModelResult{Conversation: "t", Reply: use("1", "2")}
	r.want(ToolCall{Conversation: "t", Call: call("1")}, ToolCall{Conversation: "t", Call: call("2")})
	r.in <- deliver("a")
	r.in <- result("1")
	r.quiet()
	r.in <- result("2")
	r.want(readCall("a"))
}

func TestRestAfterTool(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t"}
	r.want(ModelCall{Conversation: "t"})
	r.in <- ModelResult{Conversation: "t", Reply: use("1")}
	r.want(ToolCall{Conversation: "t", Call: call("1")})
	rest := result("1")
	rest.Rest = true
	r.in <- rest
	r.quiet()
	r.in <- deliver("a")
	r.want(readCall("a"))
}

func TestFailedCallKeepsMessages(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t", Resting: true}
	r.in <- deliver("a")
	r.want(readCall("a"))
	r.in <- ModelResult{Conversation: "t", Err: &Error{Code: "BudgetExceeded"}}
	r.quiet()
	r.in <- deliver("b")
	r.want(readCall("a", "b"))
}

// A general conversation begins with a message, so after a crash in its first
// call it waits until that is delivered again.
func TestGeneralWaitsForMessage(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t", Kind: "general"}
	r.quiet()
	r.in <- deliver("a")
	r.want(readCall("a"))
}

// After a crash between two calls of one reply, the second still needs a result.
func TestRestingWithOpenCall(t *testing.T) {
	r := start(t)
	r.in <- Opened{Conversation: "t", Resting: true, History: []model.Message{use("1", "2"), results("1")}}
	r.want(ToolCall{Conversation: "t", Call: call("2")})
	r.in <- result("2")
	r.quiet()
	r.in <- deliver("a")
	r.want(readCall("a"))
}

// After a crash, a call must not be repeated without the messages it had read.
func TestOpenedWithUnread(t *testing.T) {
	for name, m := range map[string]Opened{
		"during a call": {History: []model.Message{use("1"), results("1")}},
		"at rest":       {History: []model.Message{use("1"), results("1")}, Resting: true},
		"after text":    {History: []model.Message{say("a")}, Reminder: nudge},
		"first call":    {Kind: "general"},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			m.Conversation, m.Unread = "t", []Deliver{deliver("a")}
			r.in <- m
			r.want(readCall("a"))
			r.quiet()
		})
	}
}
