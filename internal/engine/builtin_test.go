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
	return ToolResult{Task: "t", Result: model.ToolResult{CallID: id, Text: "ok"}}
}
func results(id string) model.Message {
	return model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: id}}}
}

var reminder = model.Message{Role: "user", Text: Reminder}

func TestHappyPath(t *testing.T) {
	r := start(t)
	r.in <- TaskAssigned{Task: "t"}
	r.want(ModelCall{Task: "t"})
	r.in <- ModelResult{Task: "t", Reply: use("1")}
	r.want(ToolCall{Task: "t", Call: call("1")})
	end := result("1")
	end.TaskEnded = true
	r.in <- end
	r.quiet()
}

func TestTwoTools(t *testing.T) {
	r := start(t)
	r.in <- TaskAssigned{Task: "t"}
	r.want(ModelCall{Task: "t"})
	r.in <- ModelResult{Task: "t", Reply: use("1", "2")}
	r.want(ToolCall{Task: "t", Call: call("1")}, ToolCall{Task: "t", Call: call("2")})
	r.in <- result("2")
	r.quiet()
	r.in <- result("1")
	r.want(ModelCall{Task: "t"})
}

func TestRemindOnce(t *testing.T) {
	r := start(t)
	r.in <- TaskAssigned{Task: "t"}
	r.want(ModelCall{Task: "t"})
	r.in <- ModelResult{Task: "t", Reply: say("hm")}
	r.want(ModelCall{Task: "t", Append: []model.Message{reminder}})
	r.in <- ModelResult{Task: "t", Reply: say("hm")}
	r.want(TaskUpdate{Task: "t", State: "Blocked", Reason: "NoProgress"})
	r.quiet()
}

func TestResume(t *testing.T) {
	for name, tt := range map[string]struct {
		history []model.Message
		want    FromEngine
	}{
		"unanswered call":        {[]model.Message{say("a"), use("1", "2"), results("1")}, ToolCall{Task: "t", Call: call("2")}},
		"answered":               {[]model.Message{use("1"), results("1")}, ModelCall{Task: "t"}},
		"stopped":                {[]model.Message{say("a")}, ModelCall{Task: "t", Append: []model.Message{reminder}}},
		"stopped after reminder": {[]model.Message{say("a"), reminder, say("b")}, TaskUpdate{Task: "t", State: "Blocked", Reason: "NoProgress"}},
		"progress since":         {[]model.Message{say("a"), reminder, use("1"), results("1"), say("b")}, ModelCall{Task: "t", Append: []model.Message{reminder}}},
	} {
		t.Run(name, func(t *testing.T) {
			r := start(t)
			r.in <- TaskAssigned{Task: "t", History: tt.history}
			r.want(tt.want)
			r.quiet()
		})
	}
}

func TestCancel(t *testing.T) {
	r := start(t)
	r.in <- TaskAssigned{Task: "t"}
	r.want(ModelCall{Task: "t"})
	r.in <- TaskCancelled{Task: "t"}
	r.in <- ModelResult{Task: "t", Reply: use("1")}
	r.quiet()
}

func TestModelError(t *testing.T) {
	r := start(t)
	r.in <- TaskAssigned{Task: "t"}
	r.want(ModelCall{Task: "t"})
	r.in <- ModelResult{Task: "t", Err: &Error{Code: "ModelError"}}
	r.quiet()
}

func TestTwoTasks(t *testing.T) {
	r := start(t)
	r.in <- TaskAssigned{Task: "t"}
	r.in <- TaskAssigned{Task: "u", History: []model.Message{use("9")}}
	r.want(ModelCall{Task: "t"}, ToolCall{Task: "u", Call: call("9")})
	r.in <- ModelResult{Task: "t", Reply: use("1")}
	r.want(ToolCall{Task: "t", Call: call("1")})
}
