package host

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

const (
	hard   = `p@s:s/w"rd-1`
	hidden = "[secret:orders-db]"
)

// startSecret runs the shared team without an entrypoint, but with a plan and a
// secret. In the script, VALUE stands for the secret's value.
func startSecret(t *testing.T, script, plan string, edit func(*Options)) (*rig, *safeBuffer) {
	t.Helper()
	var log safeBuffer
	defs := sharedYAML(t, "  entrypoint: lead\n", "  communication: {allow: [{from: [lead], to: [reader], kinds: [tell], types: [text]}]}\n  plan:\n"+plan)
	r := startDefs(t, strings.ReplaceAll(script, "VALUE", hard), defs+"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: shared, task: {input: {text: Share}}}\n", func(o *Options) {
		c := o.Control.(*control.Control)
		o.Log = slog.New(c.LogHandler(slog.NewTextHandler(&log, nil)))
		if err := c.Open(ctx); err != nil {
			t.Fatal(err)
		}
		if err := c.SetSecret(ctx, by("secret"), spec.Key{Project: "default", Kind: "Secret", Name: "orders-db"}, "password", []byte(hard), false); err != nil {
			t.Fatal(err)
		}
		edit(o)
	})
	return r, &log
}

func taskOf(s *control.RunStatus, name string) control.Task {
	for _, k := range s.Tasks {
		if k.Name == name {
			return k
		}
	}
	return control.Task{}
}

func TestNoSecretIsStored(t *testing.T) {
	r, log := startSecret(t, `  - match: You are r1/lead-0
    text: 'I found VALUE'
    toolCalls:
      - {name: workspace_write, args: {path: reports/a.md, text: fine, message: 'without VALUE'}}
      - {name: send, args: {to: reader-0, text: 'use VALUE'}}
      - {name: 'fly VALUE', args: {to: 'VALUE'}}
      - {name: task_complete, raw: '{"text": "VALUE'}
  - {match: You are r1/lead-0, toolCalls: [{name: task_complete, args: {text: 'It is VALUE', data: {is: 'VALUE'}}}]}
  - match: You are r1/reader-0
    toolCalls:
      - {name: workspace_append, args: {collection: findings, record: {claim: 'VALUE', source: s}}}
      - {name: work_claim, args: {names: ['try VALUE']}}
      - {name: work_done, args: {items: [{name: 'try VALUE', result: 'VALUE works'}]}}
  - {match: You are r1/reader-0, toolCalls: [{name: task_complete, args: {text: Done.}}]}
  - {match: You are r1/reader-0, text: ok}
  - {match: You are r1/reader-0, text: ok}
  - {match: You are r1/checker-0, toolCalls: [{name: task_block, args: {reason: 'I need VALUE'}}]}
  - {match: You are r1/checker-0, error: permanent}
`, "    - {name: l, assignee: lead, input: L}\n    - {name: a, assignee: reader, input: A}\n    - {name: k, assignee: checker, input: K}\n", func(*Options) {})
	s := r.until("done", func(s *control.RunStatus) bool {
		return taskOf(s, "l").Phase == "Succeeded" && taskOf(s, "a").Phase == "Succeeded" && taskOf(s, "k").Phase == "Blocked"
	})
	if got := taskOf(s, "l").Result; got.Text != "It is "+hidden || string(got.Data) != `{"is":"`+hidden+`"}` {
		t.Errorf("result %+v", got)
	}
	r.host.Log.Error("the end", "error", fmt.Errorf("with %s", hard))
	quoted, _ := json.Marshal(hard)
	for _, f := range []string{hard, strings.Trim(string(quoted), `"`), "p%40s%3As"} {
		if found := dbtest.Holding(t, r.pool, f); found != nil || strings.Contains(log.text(), f) {
			t.Errorf("%s is in %v or the log", f, found)
		}
	}
	found := strings.Join(dbtest.Holding(t, r.pool, hidden), " ")
	for _, column := range []string{"turns.body", "inbox.body", "records.data", "work_items.name", "work_items.result", "tasks.result", "tasks.note", "audit_entries.entry"} {
		if !strings.Contains(found, column) {
			t.Errorf("%s does not hold the marker, only %s", column, found)
		}
	}
	for _, q := range r.model.requests() {
		if strings.Contains(textOf(q), hard) {
			t.Errorf("a model was sent the value: %+v", q)
		}
	}
	if h, err := r.ViewHistory(ctx, by("history"), control.Looking{Workspace: spec.Key{Project: "default", Kind: "Workspace", Name: "notes"}, Run: "r1"}); err != nil || len(h) != 1 || h[0].Message != "without "+hidden {
		t.Errorf("%+v %v", h, err)
	}
}

// dying crashes once, after a reply is stored and before its tools run.
type dying struct {
	Control
	once *sync.Once
}

func (d dying) CommitReply(ctx context.Context, ref control.AgentRef, reservation string, added []model.Message, read []string, reply model.Message, u *model.Usage, active time.Duration) (control.Committed, error) {
	out, err := d.Control.CommitReply(ctx, ref, reservation, added, read, reply, u, active)
	d.once.Do(func() { panic("crash before the tool ran") })
	return out, err
}

func TestFileWithSecret(t *testing.T) {
	for name, edit := range map[string]func(*Options){
		"at once":       func(*Options) {},
		"after a crash": func(o *Options) { o.Control = dying{o.Control, &sync.Once{}} },
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := startSecret(t, `  - match: You are r1/lead-0
    toolCalls:
      - {name: workspace_commit, args: {message: Save, changes: [{path: reports/a.md, text: fine}, {path: reports/b.md, text: 'is VALUE'}]}}
      - {name: workspace_write, args: {path: 'reports/VALUE', text: fine}}
  - {match: You are r1/lead-0, toolCalls: [{name: task_complete, args: {text: Done.}}]}
  - match: You are r1/reader-0
    toolCalls:
      - {name: artifact_put, args: {name: x, text: 'is VALUE'}}
      - {name: artifact_put, args: {name: 'not VALUE', text: fine}}
  - {match: You are r1/reader-0, toolCalls: [{name: task_complete, args: {text: Done.}}]}
`, "    - {name: l, assignee: lead, input: L}\n    - {name: a, assignee: reader, input: A}\n", edit)
			r.succeeds()
			lead, reader := r.results("r1/lead-0"), r.results("r1/reader-0")
			for _, res := range []model.ToolResult{lead[0], lead[1], reader[0]} {
				if res.Error != "SecretDetected" || !strings.Contains(res.Text, "orders-db") || strings.Contains(res.Text, hard) {
					t.Errorf("%+v", res)
				}
			}
			if reader[1].Error != "" || !strings.Contains(reader[1].Text, "not "+hidden) {
				t.Errorf("%+v", reader[1])
			}
			k := control.Looking{Workspace: spec.Key{Project: "default", Kind: "Workspace", Name: "notes"}, Run: "r1"}
			if files, err := r.ViewFiles(ctx, k); err != nil || len(files) != 0 {
				t.Errorf("%+v %v", files, err)
			}
		})
	}
}

func TestSentIsWhatIsStored(t *testing.T) {
	r, _ := startSecret(t, `  - {match: You are r1/lead-0, text: 'I found VALUE'}
  - {match: You are r1/lead-0, toolCalls: [{name: workspace_read, args: {path: 'VALUE'}}]}
  - {match: You are r1/lead-0, text: Fine.}
  - {match: You are r1/lead-0, toolCalls: [{name: task_complete, args: {text: Done.}}]}
`, "    - {name: l, assignee: lead, input: L}\n", func(*Options) {})
	r.succeeds()
	var uid string
	if err := r.pool.QueryRow(ctx, `SELECT uid FROM conversations WHERE kind = 'task'`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	stored, err := r.Turns(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	reqs := r.asked("r1/lead-0")
	sent := reqs[len(reqs)-1].Messages[1:] // after the task itself
	a, _ := json.Marshal(sent)
	b, _ := json.Marshal(stored[:len(sent)])
	if string(a) != string(b) || !strings.Contains(string(a), hidden) {
		t.Errorf("sent   %s\nstored %s", a, b)
	}
}
