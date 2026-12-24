package control

import (
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

func lines(t *testing.T, pool *pgxpool.Pool) (states []string) {
	t.Helper()
	rows, _ := pool.Query(ctx, `SELECT state FROM ledger ORDER BY created_at, id`)
	defer rows.Close()
	for rows.Next() {
		var s string
		rows.Scan(&s)
		states = append(states, s)
	}
	return states
}

func reserve(t *testing.T, c *Control, ref AgentRef, task string, tokens int64) string {
	t.Helper()
	id, over, err := c.Reserve(ctx, ref, task, spec.Budget{Tokens: tokens, Turns: 1})
	if err != nil || over != nil {
		t.Fatalf("over %+v, %v", over, err)
	}
	return id
}

func reply(text string) model.Message { return model.Message{Role: "assistant", Text: text} }

func TestLedgerActual(t *testing.T) {
	c, pool, a, ref := started(t, "")
	id := reserve(t, c, ref, a.Task.UID, 500)
	if u := status(t, c, "r1").Used; u.Tokens != 500 {
		t.Errorf("reserved %+v", u)
	}
	if err := c.CommitReply(ctx, ref, id, nil, reply("hi"), &model.Usage{Tokens: 100, CachedTokens: 7}, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	u := status(t, c, "r1").Used
	if u != (spec.Budget{Tokens: 100, CachedTokens: 7, Turns: 1, ActiveTime: spec.Duration(2 * time.Second)}) {
		t.Errorf("used %+v", u)
	}
	if l := lines(t, pool); !reflect.DeepEqual(l, []string{"actual"}) {
		t.Errorf("lines %v", l)
	}
	wantCode(t, c.CommitReply(ctx, ref, id, nil, reply("twice"), nil, 0), "InvalidRequest")
}

func TestUsageMissing(t *testing.T) {
	c, pool, a, ref := started(t, "")
	id := reserve(t, c, ref, a.Task.UID, 500)
	if err := c.CommitReply(ctx, ref, id, nil, reply("hi"), nil, 0); err != nil {
		t.Fatal(err)
	}
	if u, l := status(t, c, "r1").Used, lines(t, pool); u.Tokens != 500 || l[0] != "estimated" {
		t.Errorf("used %+v, lines %v", u, l)
	}
}

func TestFailedCalls(t *testing.T) {
	c, _, a, ref := started(t, "")
	if err := c.CommitFailure(ctx, ref, reserve(t, c, ref, a.Task.UID, 500), false, 0); err != nil {
		t.Fatal(err)
	}
	if u := status(t, c, "r1").Used; u != (spec.Budget{}) {
		t.Errorf("a refused call used %+v", u)
	}
	if err := c.CommitFailure(ctx, ref, reserve(t, c, ref, a.Task.UID, 500), true, 0); err != nil {
		t.Fatal(err)
	}
	if u := status(t, c, "r1").Used; u.Tokens != 500 || u.Turns != 1 {
		t.Errorf("a lost call used %+v", u)
	}
}

func TestReserveOverLimit(t *testing.T) {
	c, pool, a, ref := started(t, "")
	c.SetRunBudget(ctx, by("b"), runKey("r1"), spec.Budget{Tokens: 1000})
	id := reserve(t, c, ref, a.Task.UID, 900)
	c.CommitReply(ctx, ref, id, nil, reply("hi"), &model.Usage{Tokens: 900}, 0)
	_, over, err := c.Reserve(ctx, ref, a.Task.UID, spec.Budget{Tokens: 200, Turns: 1})
	if err != nil || over == nil || *over != (Limit{Level: "run", Field: "tokens", Used: 900, Max: 1000}) {
		t.Errorf("over %+v, %v", over, err)
	}
	if l := lines(t, pool); len(l) != 1 {
		t.Errorf("lines %v", l)
	}
}

func TestTightestWins(t *testing.T) {
	c, _, a, ref := started(t, "")
	c.SetRunBudget(ctx, by("b"), runKey("r1"), spec.Budget{Turns: 50}) // the role allows 10
	for range 10 {
		c.CommitReply(ctx, ref, reserve(t, c, ref, a.Task.UID, 1), nil, reply("x"), &model.Usage{Tokens: 1}, 0)
	}
	_, over, err := c.Reserve(ctx, ref, a.Task.UID, spec.Budget{Tokens: 1, Turns: 1})
	if err != nil || over == nil || over.Level != "role" || over.Field != "turns" {
		t.Errorf("over %+v, %v", over, err)
	}
}

func TestRecoverReservations(t *testing.T) {
	c, pool, a, ref := started(t, "")
	reserve(t, c, ref, a.Task.UID, 500)
	if err := c.RecoverReservations(ctx, a.AgentUID); err != nil {
		t.Fatal(err)
	}
	if u, l := status(t, c, "r1").Used, lines(t, pool); u.Tokens != 500 || l[0] != "estimated" {
		t.Errorf("used %+v, lines %v", u, l)
	}
}

func TestConversationOrder(t *testing.T) {
	c, _, a, ref := started(t, "")
	ask := model.Message{Role: "user", Text: "go on"}
	call := model.Message{Role: "assistant", ToolCalls: []model.ToolCall{{ID: "c1", Name: "x", Args: `{"a":1}`}, {ID: "c2", Name: "x", Args: "not json\x00"}}}
	result := model.Message{Role: "tool", ToolResults: []model.ToolResult{{CallID: "c1", Text: "ok"}}}
	if err := c.CommitReply(ctx, ref, reserve(t, c, ref, a.Task.UID, 1), []model.Message{ask}, call, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.CommitResult(ctx, ref, a.Task.UID, result); err != nil {
		t.Fatal(err)
	}
	c.StartAgent(ctx, a.AgentUID)
	wantCode(t, c.CommitResult(ctx, ref, a.Task.UID, result), "StaleEpoch")
	got, err := c.Conversation(ctx, a.Task.UID)
	if want := []model.Message{ask, call, result}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
}
