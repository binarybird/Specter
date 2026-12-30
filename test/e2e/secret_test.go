package e2e

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"specter.dev/specter/internal/model"
	"specter.dev/specter/internal/spec"
)

// ordersTeam has three agents, each with an endpoint whose key is built from
// the same password in another way.
func ordersTeam(s *modelServer) string {
	text := `apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: orders-db}
spec:
  keys: [password]
  values: {user: "o'reilly", host: db.internal}
  derived:
    url: "postgres://{{user | urlencode}}:{{password | urlencode}}@{{host}}/orders"
    basicAuth: "Basic {{concat(user, ':', password) | base64}}"
    config: '{"user": {{user | json}}, "password": {{password | json}}}'
`
	members := ""
	for _, key := range []string{"url", "basicAuth", "config"} {
		name := strings.ToLower(key)
		text += "---\napiVersion: specter/v1alpha1\nkind: ModelEndpoint\nmetadata: {name: " + name + "}\n" +
			s.endpoint("openai-compatible", "  auth: {secretRef: {name: orders-db, key: "+key+"}}\n  models: [{name: m, contextWindow: 100000}]\n") +
			"---\napiVersion: specter/v1alpha1\nkind: Role\nmetadata: {name: " + name + "}\nspec:\n  description: Talks.\n  prompt: {text: Talk.}\n  model: {endpointRef: " + name + ", name: m}\n"
		members += "    - {name: " + name + ", roleRef: " + name + "}\n"
	}
	return text + "---\napiVersion: specter/v1alpha1\nkind: Team\nmetadata: {name: orders}\nspec:\n  entrypoint: url\n  members:\n" + members +
		"  plan:\n    - {name: a, assignee: basicauth, input: A}\n    - {name: b, assignee: config, input: B}\n"
}

// passwordIn undoes each of the three templates.
func passwordIn(key string) (kind, password string) {
	if u, err := url.Parse(key); err == nil && u.Scheme == "postgres" && u.User.Username() == "o'reilly" && u.Path == "/orders" {
		password, _ = u.User.Password()
		return "url", password
	}
	if b, ok := strings.CutPrefix(key, "Basic "); ok {
		plain, _ := base64.StdEncoding.DecodeString(b)
		password, _ = strings.CutPrefix(string(plain), "o'reilly:")
		return "basicAuth", password
	}
	var c struct{ User, Password string }
	json.Unmarshal([]byte(key), &c)
	return "config", c.Password
}

// A13, as far as it needs no tool servers.
func TestSecretTemplates(t *testing.T) {
	t.Parallel()
	const before, after = `p@ss/w"ö rd:1`, `n%w&<p>\ass?2`
	s := serveModel(t, "")
	changed := make(chan struct{})
	s.reply = func(key string, r model.Request) model.Message {
		_, password := passwordIn(key)
		m := model.Message{Text: "The password is " + password + ", and all of it: " + key}
		switch len(r.Messages) {
		case 1:
			m.ToolCalls = []model.ToolCall{{ID: "1", Name: "contacts", Args: "{}"}}
		case 3: // this call began with the old key, so another has to show the change
			<-changed
			// The old value would be stored, because it is not known any more.
			m = model.Message{ToolCalls: []model.ToolCall{{ID: "2", Name: "contacts", Args: "{}"}}}
		default:
			m.ToolCalls = []model.ToolCall{{ID: "3", Name: "task_complete", Args: `{"text":"Done."}`}}
		}
		return m
	}
	data := t.TempDir()
	d := specterd(t, data, "")
	team := ordersTeam(s)
	d.apply(team)
	d.set("orders-db", "password", before)
	d.applyRun(team, "orders")
	d.wait("called twice by two agents", func() bool { return len(s.seen()) >= 4 })
	d.set("orders-db", "password", after)
	close(changed)
	d.ended()
	if p := fetch[run](d, r1).Status.Phase; p != "Succeeded" {
		t.Fatal(p)
	}

	used := map[string]map[string]int{}
	for _, q := range s.seen() {
		kind, password := passwordIn(q.key)
		if used[kind] == nil {
			used[kind] = map[string]int{}
		}
		used[kind][password]++
	}
	for _, kind := range []string{"basicAuth", "config"} {
		if used[kind][before] != 2 || used[kind][after] != 1 || len(used[kind]) != 2 {
			t.Errorf("%s: %v", kind, used[kind])
		}
	}
	if used["url"][after] != 3 || len(used["url"]) != 1 { // it starts after the plan
		t.Errorf("url: %v", used["url"])
	}
	for _, agent := range []string{"url-0", "basicauth-0", "config-0"} {
		for _, v := range d.transcripts(agent) {
			for _, m := range v.Turns {
				if m.Text != "" && m.Role == "assistant" && strings.Count(m.Text, "[secret:orders-db]") < 2 {
					t.Errorf("%s said %q", agent, m.Text)
				}
			}
		}
	}

	for _, template := range []string{"{{provider.apiKey}}", "{{passwort}}"} {
		bad := strings.Replace(team, `"Basic {{concat(user, ':', password) | base64}}"`, `"`+template+`"`, 1)
		if status, body := d.try(bad); status == 200 || !strings.Contains(body, "spec.derived") {
			t.Errorf("%s: %d %s", template, status, body)
		}
	}
	d.stop()
	nowhere(t, data, d, before, after)
}

// try applies definitions that may be refused.
func (d *daemon) try(definitions string) (int, string) {
	d.Helper()
	objs, problems := spec.Decode("x", strings.NewReader(definitions))
	if len(problems) != 0 {
		return 422, fmt.Sprint(problems)
	}
	body, _ := json.Marshal(map[string]any{"objects": objs})
	req, _ := http.NewRequest("POST", d.url+"/v1/apply", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+d.token)
	req.Header.Set("Idempotency-Key", fmt.Sprintf("%x", sha256.Sum256(body)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		d.Fatal(err)
	}
	defer res.Body.Close()
	var b bytes.Buffer
	b.ReadFrom(res.Body)
	return res.StatusCode, b.String()
}

// nowhere checks that no file of the data folder and nothing printed holds a
// value, as it is or encoded.
func nowhere(t *testing.T, data string, d *daemon, values ...string) {
	t.Helper()
	var forms [][]byte
	for _, v := range values {
		quoted, _ := json.Marshal(v)
		for _, f := range []string{v, url.QueryEscape(v), url.PathEscape(v), base64.StdEncoding.EncodeToString([]byte(v)), base64.URLEncoding.EncodeToString([]byte(v)), strings.Trim(string(quoted), `"`)} {
			forms = append(forms, []byte(f))
		}
	}
	check := func(where string, b []byte) {
		for _, f := range forms {
			if bytes.Contains(b, f) {
				t.Errorf("%s holds %q", where, f)
			}
		}
	}
	files := 0
	err := filepath.WalkDir(data, func(path string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		files++
		b, err := os.ReadFile(path)
		check(path, b)
		return err
	})
	if err != nil || files < 100 {
		t.Errorf("%d files, %v", files, err)
	}
	check("the output", []byte(d.printed()))
}

// Everything that an agent and a provider can do with a secret's value, a crash
// in the middle, and then a search through every byte.
func TestNothingLeaks(t *testing.T) {
	t.Parallel()
	const value = "correct-horse-battery"
	s := serveModel(t, "")
	arrived, crashed := make(chan struct{}, 10), make(chan struct{})
	s.reply = func(key string, r model.Request) model.Message {
		args := func(v any) string { b, _ := json.Marshal(v); return string(b) }
		type object = map[string]any
		replies := []model.Message{
			{Text: "I know " + value, ToolCalls: []model.ToolCall{
				{ID: "1", Name: "workspace_write", Args: args(object{"path": "/reports/a.md", "text": "It is " + value})},
				{ID: "2", Name: "workspace_write", Args: args(object{"path": "/reports/" + value, "text": "x"})},
				{ID: "3", Name: value, Args: args(object{value: value})},
				{ID: "4", Name: "contacts", Args: `{"broken ` + value}}},
			{ToolCalls: []model.ToolCall{{ID: "5", Name: "workspace_write", Args: args(object{"path": "/reports/a.md", "text": "Fine."})}}},
			{ToolCalls: []model.ToolCall{{ID: "6", Name: "task_complete", Args: args(object{"text": "Done with " + base64.StdEncoding.EncodeToString([]byte(value))})}}},
		}
		n := 0
		for _, m := range r.Messages {
			if m.Role == "assistant" {
				n++
			}
		}
		if n == 1 {
			arrived <- struct{}{}
			<-crashed
		}
		return replies[min(n, 2)]
	}
	team := study(t, s, "anthropic", 200_000)
	plan := strings.Index(team, "  plan:\n")
	rest := strings.Index(team[plan:], "  runBudget")
	team = team[:plan] + team[plan+rest:]

	data := t.TempDir()
	d := specterd(t, data, "")
	d.apply(team)
	d.set("provider", "apiKey", value)
	d.push()
	if status, body := d.try(strings.Replace(team, "Writes the report.", "Writes "+value, 1)); status == 200 || strings.Contains(body, value) {
		t.Errorf("%d %s", status, body)
	}
	d.applyRun(team, "study")
	<-arrived
	d.cmd.Process.Kill()
	d.cmd.Wait()
	close(crashed)
	d = d.again(data)
	d.ended()
	st := fetch[run](d, r1).Status
	if st.Phase != "Succeeded" || st.Result.Text != "Done with [secret:provider]" {
		t.Errorf("%+v", st)
	}
	shown := d.request("GET", r1+"/agents/lead-0/transcript", "") + d.request("GET", "/v1/projects/default/audit", "") + d.request("GET", "/v1/projects/default/secrets/provider", "")
	if strings.Contains(shown, value) || !strings.Contains(shown, "SecretDetected") {
		t.Error(shown)
	}
	d.stop()
	nowhere(t, data, d, value)
}
