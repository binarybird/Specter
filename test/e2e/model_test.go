package e2e

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"specter/internal/db"
	"specter/internal/model"
)

const studyScript = "../../examples/shared-work/script.yaml"

// study is the shared work example, on a real wire format and with a key.
func study(t *testing.T, s *modelServer, provider string, window int) string {
	t.Helper()
	b, err := os.ReadFile("../../examples/shared-work/team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	old := regexp.MustCompile(`(?s)spec:\n  provider: anthropic # not called.*?200000}\n`)
	if !old.Match(b) {
		t.Fatal("the example's endpoint has changed")
	}
	endpoint := s.endpoint(provider, fmt.Sprintf("  auth: {secretRef: {name: provider, key: apiKey}}\n  models: [{name: scripted-model, contextWindow: %d}]\n", window))
	return old.ReplaceAllLiteralString(string(b), endpoint) + "---\napiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: provider}\nspec: {keys: [apiKey]}\n"
}

func (d *daemon) ended() {
	d.Helper()
	d.wait("ended", func() bool {
		s := fetch[run](d, r1).Status
		for _, a := range s.Agents {
			if a.State == "Paused" || a.State == "Failed" {
				d.Fatalf("%s is %s: %s %s", a.Address, a.State, a.Reason, a.Message)
			}
		}
		return s.Phase != "Running" && s.Phase != "Pending"
	})
}

func (d *daemon) set(secret, key, value string) {
	d.Helper()
	d.request("PUT", "/v1/projects/default/secrets/"+secret+"/values/"+key, value)
}

func TestBothFormats(t *testing.T) {
	t.Parallel()
	for _, provider := range []string{"anthropic", "openai-compatible"} {
		t.Run(provider, func(t *testing.T) {
			t.Parallel()
			s := serveModel(t, studyScript)
			key := "key-of-" + provider
			s.accept(key)
			data := t.TempDir()
			d := specterd(t, data, "")
			team := study(t, s, provider, 200_000)
			d.apply(team)
			d.push()
			d.set("provider", "apiKey", key)
			d.applyRun(team, "study")
			d.ended()
			d.checkShared()
			d.stop()
			if n := s.checkGrowth(); n != 0 {
				t.Errorf("%d summaries", n)
			}
			nowhere(t, data, d, key)
		})
	}
}

// Real wire formats, summaries, a crash and a new key, all at random moments.
func TestModelKillAnywhere(t *testing.T) {
	t.Parallel()
	seed := uint64(time.Now().UnixNano())
	t.Logf("seed %d", seed)
	random := rand.New(rand.NewPCG(seed, 0))
	slots := make(chan struct{}, 4) // each has a PostgreSQL of its own
	for i := range 10 {
		provider := []string{"anthropic", "openai-compatible"}[i%2]
		kill, rotate := time.Duration(random.Int64N(int64(4*time.Second))), time.Duration(random.Int64N(int64(4*time.Second)))
		t.Run(fmt.Sprintf("%d %s kill %s rotate %s", i, provider, kill.Round(time.Millisecond), rotate.Round(time.Millisecond)), func(t *testing.T) {
			t.Parallel()
			slots <- struct{}{}
			defer func() { <-slots }()
			s := serveModel(t, studyScript)
			const before, after = "the first key", "the second key"
			s.accept(before)
			s.accept(after)
			data := t.TempDir()
			d := specterd(t, data, "")
			team := study(t, s, provider, smallWindow)
			d.apply(team)
			d.set("provider", "apiKey", before)
			d.push()
			d.applyRun(team, "study")
			first, second := kill, rotate
			crash := func() {
				d.cmd.Process.Kill()
				d.cmd.Wait()
				d = d.again(data)
			}
			change := func() { d.set("provider", "apiKey", after) }
			steps := []func(){crash, change}
			if rotate < kill {
				first, second, steps = rotate, kill, []func(){change, crash}
			}
			time.Sleep(first)
			steps[0]()
			time.Sleep(second - first)
			steps[1]()
			rotated := len(s.seen())
			d.ended()
			heads := d.checkShared()
			d.stop()
			checkGit(t, data, heads)
			if n := s.checkGrowth(); n == 0 {
				t.Error("no summaries")
			}
			for i, q := range s.seen() {
				// Up to 5 agents may have been about to call when the key changed.
				if q.key == before && i > rotated+5 {
					t.Errorf("request %d has the old key", i)
				}
			}
			nowhere(t, data, d, before, after)
		})
	}
}

func TestModelQuickstart(t *testing.T) {
	t.Parallel()
	s := serveModel(t, "")
	s.reply = func(string, model.Request) model.Message {
		return model.Message{ToolCalls: []model.ToolCall{{ID: "1", Name: "task_complete", Args: `{"text":"Tides follow the moon."}`}}}
	}
	s.accept(typed)
	output := quickstartWith(t, "docs/usage/quick-start.md", "", func(examples string) {
		path := filepath.Join(examples, "first-model", "team.yaml")
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		pointed := strings.Replace(string(b), "  provider: anthropic\n", "  provider: anthropic\n  url: "+s.URL+"\n", 1)
		if pointed == string(b) {
			t.Fatal("the example has no Anthropic endpoint")
		}
		if err := os.WriteFile(path, []byte(pointed), 0o600); err != nil {
			t.Fatal(err)
		}
	})
	for command, text := range map[string]string{"secret set": "is set", "run first": "Tides follow the moon.", "usage RUN": " 100 "} {
		if !strings.Contains(output[command], text) {
			t.Errorf("%s lacks %q:\n%s", command, text, output[command])
		}
	}
	if q := s.seen(); len(q) != 1 || q[0].Model != "claude-haiku-5-5" || q[0].path != "/v1/messages" {
		t.Errorf("requests %+v", q)
	}
}

// A data folder of M3, with a run in progress.
func TestDataFolderFromM3(t *testing.T) {
	t.Parallel()
	data := t.TempDir()
	team, err := os.ReadFile("../../examples/shared-work/team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	d := specterd(t, data, studyScript)
	d.apply(string(team))
	d.push()
	d.applyRun(string(team), "study")
	time.Sleep(time.Second)
	d.cmd.Process.Kill()
	d.cmd.Wait()
	inDatabase(t, data, undoM4+`DELETE FROM schema_migrations WHERE name >= '0008'`)
	if err := os.Remove(filepath.Join(data, "master-key")); err != nil {
		t.Fatal(err)
	}

	d = specterd(t, data, studyScript)
	defer d.stop()
	d.ended()
	d.checkShared()
	d.apply("apiVersion: specter/v1alpha1\nkind: Secret\nmetadata: {name: provider}\nspec: {keys: [apiKey]}\n")
	d.set("provider", "apiKey", "a new secret")
	if got := d.request("GET", "/v1/projects/default/secrets/provider", ""); !strings.Contains(got, `"apiKey":true`) {
		t.Error(got)
	}
}

const undoM4 = undoC1b + `DROP TABLE tool_calls, tool_definitions, image_digests, secret_values, secret_versions; ALTER TABLE agents DROP COLUMN message; ALTER TABLE turns DROP COLUMN images;
	ALTER TABLE conversations DROP COLUMN view_from, DROP COLUMN context_tokens, DROP COLUMN edits;
	ALTER TABLE runs DROP COLUMN interactive; ALTER TABLE tasks DROP COLUMN blocks; ALTER TABLE agents DROP COLUMN paused_at;
	DROP TABLE message_failures, escalations; DROP INDEX inbox_reply_to; ALTER TABLE inbox DROP COLUMN rule, DROP COLUMN resend_of, DROP COLUMN dead_at, DROP COLUMN closed_by; `

// Without the functions, their triggers are gone too.
const undoC1b = `DROP FUNCTION object_changed, uid_changed, run_uid_changed, run_changed, timer_changed, review_changed, record_edited CASCADE; DROP FUNCTION note_change;
	DROP TABLE changes, changes_forgotten; ALTER TABLE turns DROP COLUMN xid; ALTER TABLE inbox DROP COLUMN by_operator; DROP INDEX runs_newest; `

// inDatabase runs SQL in the database of a specterd that has stopped.
func inDatabase(t *testing.T, data, sql string) {
	t.Helper()
	ctx := context.Background()
	url, stop, err := db.Embedded(ctx, filepath.Join(data, "postgres"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := stop(); err != nil {
			t.Error(err)
		}
	}()
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	if _, err := conn.Exec(ctx, sql); err != nil {
		t.Fatal(err)
	}
}

// smallWindow makes the example's conversations, which begin at about 2,300
// tokens and grow to 3,500, need a summary on the way.
const smallWindow = 3_700
