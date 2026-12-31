package control

import (
	"encoding/json"
	"reflect"
	"strings"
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
	r, err := c.Reserve(ctx, ref, task, spec.Budget{Tokens: tokens, Turns: 1})
	if err != nil || r.Over != nil {
		t.Fatalf("over %+v, %v", r.Over, err)
	}
	return r.ID
}

func commit(c *Control, ref AgentRef, id string, add []model.Message, m model.Message, u *model.Usage, active time.Duration) error {
	_, err := c.CommitReply(ctx, ref, id, add, nil, m, u, active)
	return err
}

func reply(text string) model.Message { return model.Message{Role: "assistant", Text: text} }

func TestLedgerActual(t *testing.T) {
	c, pool, a, ref := started(t, "")
	id := reserve(t, c, ref, a.Conv, 500)
	if u := status(t, c, "r1").Used; u.Tokens != 500 {
		t.Errorf("reserved %+v", u)
	}
	if err := commit(c, ref, id, nil, reply("hi"), &model.Usage{Tokens: 100, CachedTokens: 7}, 2*time.Second); err != nil {
		t.Fatal(err)
	}
	u := status(t, c, "r1").Used
	if u != (spec.Budget{Tokens: 100, CachedTokens: 7, Turns: 1, ActiveTime: spec.Duration(2 * time.Second)}) {
		t.Errorf("used %+v", u)
	}
	if l := lines(t, pool); !reflect.DeepEqual(l, []string{"actual"}) {
		t.Errorf("lines %v", l)
	}
	wantCode(t, commit(c, ref, id, nil, reply("twice"), nil, 0), "InvalidRequest")
}

func TestUsageMissing(t *testing.T) {
	c, pool, a, ref := started(t, "")
	id := reserve(t, c, ref, a.Conv, 500)
	if err := commit(c, ref, id, nil, reply("hi"), nil, 0); err != nil {
		t.Fatal(err)
	}
	if u, l := status(t, c, "r1").Used, lines(t, pool); u.Tokens != 500 || l[0] != "estimated" {
		t.Errorf("used %+v, lines %v", u, l)
	}
}

func TestFailedCalls(t *testing.T) {
	c, _, a, ref := started(t, "")
	if err := c.CommitFailure(ctx, ref, reserve(t, c, ref, a.Conv, 500), false, 0); err != nil {
		t.Fatal(err)
	}
	if u := status(t, c, "r1").Used; u != (spec.Budget{}) {
		t.Errorf("a refused call used %+v", u)
	}
	if err := c.CommitFailure(ctx, ref, reserve(t, c, ref, a.Conv, 500), true, 0); err != nil {
		t.Fatal(err)
	}
	if u := status(t, c, "r1").Used; u.Tokens != 500 || u.Turns != 1 {
		t.Errorf("a lost call used %+v", u)
	}
}

func TestReserveOverLimit(t *testing.T) {
	c, pool, a, ref := started(t, "")
	c.SetRunBudget(ctx, by("b"), runKey("r1"), spec.Budget{Tokens: 1000})
	id := reserve(t, c, ref, a.Conv, 900)
	commit(c, ref, id, nil, reply("hi"), &model.Usage{Tokens: 900}, 0)
	r, err := c.Reserve(ctx, ref, a.Conv, spec.Budget{Tokens: 200, Turns: 1})
	if err != nil || r.Over == nil || *r.Over != (Limit{Level: "run", Field: "tokens", Used: 900, Max: 1000}) {
		t.Errorf("over %+v, %v", r.Over, err)
	}
	if l := lines(t, pool); len(l) != 1 {
		t.Errorf("lines %v", l)
	}
}

func TestTightestWins(t *testing.T) {
	c, _, a, ref := started(t, "")
	c.SetRunBudget(ctx, by("b"), runKey("r1"), spec.Budget{Turns: 50}) // the role allows 10
	for range 10 {
		commit(c, ref, reserve(t, c, ref, a.Conv, 1), nil, reply("x"), &model.Usage{Tokens: 1}, 0)
	}
	r, err := c.Reserve(ctx, ref, a.Conv, spec.Budget{Tokens: 1, Turns: 1})
	if err != nil || r.Over == nil || r.Over.Level != "role" || r.Over.Field != "turns" {
		t.Errorf("over %+v, %v", r.Over, err)
	}
}

func TestRecoverReservations(t *testing.T) {
	c, pool, a, ref := started(t, "")
	reserve(t, c, ref, a.Conv, 500)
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
	if err := commit(c, ref, reserve(t, c, ref, a.Conv, 1), []model.Message{ask}, call, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := c.CommitResult(ctx, ref, a.Conv, result); err != nil {
		t.Fatal(err)
	}
	c.StartAgent(ctx, a.AgentUID)
	wantCode(t, c.CommitResult(ctx, ref, a.Conv, result), "StaleEpoch")
	got, err := c.Turns(ctx, a.Conv)
	if want := []model.Message{ask, call, result}; err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
}

func TestNearLimit(t *testing.T) {
	c, _, a, ref := started(t, "")
	c.SetRunBudget(ctx, by("b"), runKey("r1"), spec.Budget{Tokens: 1000})
	for _, tt := range []struct {
		tokens int64
		near   []Limit
	}{{799, nil}, {1, nil}, {1, []Limit{{Level: "run", Field: "tokens", Used: 800, Max: 1000}}}} {
		r, err := c.Reserve(ctx, ref, a.Conv, spec.Budget{Tokens: tt.tokens, Turns: 1})
		if err != nil || !reflect.DeepEqual(r.Near, tt.near) {
			t.Errorf("near %+v, %v", r.Near, err)
		}
		commit(c, ref, r.ID, nil, reply("x"), &model.Usage{Tokens: tt.tokens}, 0)
	}
}

func TestDenyTool(t *testing.T) {
	c, pool, a, ref := started(t, "")
	long := strings.Repeat("x", 100<<10)
	if err := c.DenyTool(ctx, ref, a.Conv, model.ToolCall{ID: "c1", Name: "fly", Args: long}, "ToolDenied", 0); err != nil {
		t.Fatal(err)
	}
	es := entries(t, pool)
	e := es[len(es)-1]
	if e.Action != "tool.denied" || e.Outcome != "denied" || e.Target.Name != "fly" || e.Context.ToolCall != "c1" || e.Details["argumentsSize"] != float64(len(long)) {
		t.Errorf("entry %+v", e)
	}
}

// The audit log holds no message bodies, not even of messages never sent.
func TestDeniedMessageStaysOut(t *testing.T) {
	c, pool := planned(t, delegating, "")
	ref, v := at(t, c, "root")
	for _, name := range []string{"send", "ask", "reply"} {
		if err := c.DenyTool(ctx, ref, v.UID, model.ToolCall{ID: name, Name: name, Args: `{"text":"private words"}`}, "ToolDenied", 0); err != nil {
			t.Fatal(err)
		}
		_, e := countOf(t, pool, "tool.denied")
		b, _ := json.Marshal(e)
		if strings.Contains(string(b), "private") || !strings.Contains(string(b), "argumentsHash") {
			t.Errorf("%s: %s", name, b)
		}
	}
}
