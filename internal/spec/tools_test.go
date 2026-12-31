package spec

import (
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

const toolTeam = `apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: orders-db}
spec:
  keys: [password]
  usableBy: [{kind: ToolServer, name: browser}, {kind: ToolServer, name: reports}]
---
apiVersion: specter/v1alpha1
kind: SandboxProfile
metadata: {name: box}
spec:
  image: example.com/browser:latest
  resources: {cpu: 500m, memory: 1Gi, disk: 256Mi, pids: 100}
  network: {allow: [{host: www.example.com, port: 443}, {host: 10.0.0.1, port: 80}]}
  env: {MODE: fast}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: browser}
spec:
  local:
    profileRef: box
    args: [--headless]
    artifacts: /artifacts
    secrets:
      - {secretRef: {name: orders-db, key: password}, exposeAs: {env: PASSWORD}}
      - {secretRef: {name: orders-db, key: password}, exposeAs: {file: /secrets/password}}
  tools:
    - {name: look, effect: read, timeout: 1m}
    - {name: click}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: reports}
spec:
  remote:
    url: https://reports.example.com/mcp
    auth: {headers: [{name: X-Api-Key, secretRef: {name: orders-db, key: password}}]}
---
apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: claude}
spec: {provider: anthropic, models: [{name: claude-opus-5-6}]}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: visitor}
spec:
  description: Visits.
  prompt: {text: Visit.}
  model: {endpointRef: claude, name: claude-opus-5-6}
  tools:
    - {serverRef: browser, allow: [look, click]}
    - {serverRef: reports, allow: ["*"]}
---
apiVersion: specter/v1alpha1
kind: Workspace
metadata: {name: notes}
spec: {}
---
apiVersion: specter/v1alpha1
kind: Team
metadata: {name: visit}
spec:
  entrypoint: visitor
  members: [{name: visitor, roleRef: visitor}]
  groups: [{name: all, members: [visitor]}]
  workspaces: [{workspaceRef: notes, access: [{members: [all], artifacts: write}]}]
`

func problemsOf(text string) []Problem {
	objs, problems := Decode("x.yaml", strings.NewReader(text))
	return append(problems, Validate(objs, none)...)
}

func TestDecodeTools(t *testing.T) {
	if p := problemsOf(toolTeam); len(p) != 0 {
		t.Fatal(p)
	}
	objs, _ := Decode("x.yaml", strings.NewReader(toolTeam))
	profile, browser, reports := objs[1].Spec.(*SandboxProfile), objs[2].Spec.(*ToolServer), objs[3].Spec.(*ToolServer)
	if profile.Resources.CPU != 500 || profile.Resources.Disk != 256<<20 || profile.Driver != "container" || profile.Network.Default != "deny" || profile.Limits.IdleStop != Duration(15*time.Minute) {
		t.Errorf("profile %+v", profile)
	}
	if browser.StartTimeout != Duration(time.Minute) || browser.Local.Protocol != "stdio" || browser.Local.Scope != "task" || !browser.Pinned() {
		t.Errorf("server %+v", browser)
	}
	for name, want := range map[string]ServerTool{
		"look":  {"look", "read", "retry", Duration(time.Minute)},
		"click": {"click", "write", "report", Duration(2 * time.Minute)},
		"other": {"other", "write", "report", Duration(2 * time.Minute)},
	} {
		if got := browser.Tool(name); got != want {
			t.Errorf("%s: %+v", name, got)
		}
	}
	if !browser.SendsOut(profile) || !reports.SendsOut(nil) || browser.SendsOut(&SandboxProfile{Network: Network{Default: "deny"}}) {
		t.Error("wrong about sending out")
	}
	for i, want := range [][]string{2: {"SandboxProfile box", "Secret orders-db"}, 3: {"Secret orders-db"}, 5: {"ToolServer browser", "ToolServer reports"}} {
		var got []string
		for _, r := range objs[i].Refs() {
			got = append(got, r.String())
		}
		for _, w := range want {
			if !slices.Contains(got, w) {
				t.Errorf("%s refers to %v, not to %s", objs[i].Key(), got, w)
			}
		}
	}
	// What is stored reads back the same.
	b, err := profile.Resources.CPU.MarshalJSON()
	if err != nil || string(b) != `"500m"` {
		t.Errorf("%s %v", b, err)
	}
}

func TestToolProblems(t *testing.T) {
	long := strings.Repeat("x", 56)
	remote := "auth: {headers: [{name: X-Api-Key, secretRef: {name: orders-db, key: password}}]}"
	profile := "resources: {cpu: 500m, memory: 1Gi, disk: 256Mi, pids: 100}"
	envSecret := "exposeAs: {env: PASSWORD}"
	file := "exposeAs: {file: /secrets/password}"
	allow := "allow: [{host: www.example.com, port: 443}"
	tests := []struct{ name, old, new, code, field string }{
		{"neither", "  remote:\n    url: https://reports.example.com/mcp\n    " + remote, "  startTimeout: 1m", "InvalidValue", "spec"},
		{"both", "  remote:\n", "  local: {profileRef: box}\n  remote:\n", "InvalidValue", "spec"},
		{"unknown profile", "profileRef: box", "profileRef: nope", "NotFound", "spec.local.profileRef"},
		{"unknown server", "serverRef: browser", "serverRef: nope", "NotFound", "spec.tools[0].serverRef"},
		{"server twice", "serverRef: reports", "serverRef: browser", "DuplicateName", "spec.tools[1].serverRef"},
		{"unknown key", "key: password}, " + envSecret, "key: nope}, " + envSecret, "NotFound", "spec.local.secrets[0].secretRef.key"},
		{"not usable", "name: browser}, {", "name: other}, {", "NotAllowed", "spec.local.secrets[0].secretRef"},
		{"http", "https://reports", "http://reports", "InvalidValue", "spec.remote.url"},
		{"header Host", "name: X-Api-Key", "name: host", "InvalidValue", "spec.remote.auth.headers[0].name"},
		{"header of MCP", "name: X-Api-Key", "name: Mcp-Session-Id", "InvalidValue", "spec.remote.auth.headers[0].name"},
		{"header twice", "[{name: X-Api-Key,", "[{name: x-api-key, secretRef: {name: orders-db, key: password}}, {name: X-Api-Key,", "InvalidValue", "spec.remote.auth.headers[1].name"},
		{"auth with both", "auth: {headers", "auth: {secretRef: {name: orders-db, key: password}, headers", "InvalidValue", "spec.remote.auth"},
		{"auth with neither", remote, "auth: {}", "InvalidValue", "spec.remote.auth"},
		{"exposed nowhere", envSecret, "exposeAs: {}", "InvalidValue", "spec.local.secrets[0].exposeAs"},
		{"exposed twice", envSecret, "exposeAs: {env: A, file: /secrets/a}", "InvalidValue", "spec.local.secrets[0].exposeAs"},
		{"same place", file, envSecret, "InvalidValue", "spec.local.secrets[1].exposeAs"},
		{"relative", file, "exposeAs: {file: secrets/a}", "InvalidValue", "spec.local.secrets[1].exposeAs.file"},
		{"in /", file, "exposeAs: {file: /password}", "InvalidValue", "spec.local.secrets[1].exposeAs.file"},
		{"in /etc", file, "exposeAs: {file: /etc/x/password}", "InvalidValue", "spec.local.secrets[1].exposeAs.file"},
		{"in /tmp", file, "exposeAs: {file: /tmp/password}", "InvalidValue", "spec.local.secrets[1].exposeAs.file"},
		{"dots", file, "exposeAs: {file: /secrets/../etc/passwd}", "InvalidValue", "spec.local.secrets[1].exposeAs.file"},
		{"in artifacts", file, "exposeAs: {file: /artifacts/password}", "InvalidValue", "spec.local.secrets[1].exposeAs.file"},
		{"artifacts in /usr", "artifacts: /artifacts", "artifacts: /usr/share", "InvalidValue", "spec.local.artifacts"},
		{"env PATH", envSecret, "exposeAs: {env: PATH}", "InvalidValue", "spec.local.secrets[0].exposeAs.env"},
		{"env proxy", "{MODE: fast}", "{https_proxy: x}", "InvalidValue", "spec.env.https_proxy"},
		{"env name", "{MODE: fast}", "{A-B: x}", "InvalidValue", "spec.env.A-B"},
		{"disk", "disk: 256Mi", "disk: 2Gi", "InvalidValue", "spec.resources.disk"},
		{"shm", "pids: 100", "pids: 100, shm: 2Gi", "InvalidValue", "spec.resources.shm"},
		{"no memory", profile, "resources: {cpu: 500m, disk: 256Mi, pids: 100}", "Required", "spec.resources.memory"},
		{"no pids", profile, "resources: {cpu: 500m, memory: 1Gi, disk: 256Mi}", "Required", "spec.resources.pids"},
		{"no cpu", profile, "resources: {memory: 1Gi, disk: 256Mi, pids: 100}", "Required", "spec.resources.cpu"},
		{"bad cpu", "cpu: 500m", "cpu: lots", "InvalidValue", "spec.resources.cpu"},
		{"no image", "image: example.com/browser:latest", "driver: container", "Required", "spec.image"},
		{"microvm", "image: example", "driver: microvm\n  image: example", "NotYetSupported", "spec.driver"},
		{"network default", "network: {", "network: {default: maybe, ", "InvalidValue", "spec.network.default"},
		{"url", allow, "allow: [{host: \"https://www.example.com\", port: 443}", "InvalidValue", "spec.network.allow[0].host"},
		{"wildcard", allow, "allow: [{host: \"*.example.com\", port: 443}", "InvalidValue", "spec.network.allow[0].host"},
		{"port", allow, "allow: [{host: www.example.com}", "InvalidValue", "spec.network.allow[0].port"},
		{"nothing allowed", "allow: [look, click]", "allow: []", "Required", "spec.tools[0].allow"},
		{"tool name", "allow: [look, click]", "allow: [look, a/b]", "InvalidValue", "spec.tools[0].allow[1]"},
		{"long name", "allow: [look, click]", "allow: [look, " + long + "]", "InvalidValue", "spec.tools[0].allow[1]"},
		{"effect", "effect: read", "effect: none", "InvalidValue", "spec.tools[0].effect"},
		{"tool twice", "name: click", "name: look", "DuplicateName", "spec.tools[1].name"},
		{"uncertain", "effect: read", "onUncertain: guess", "InvalidValue", "spec.tools[0].onUncertain"},
		{"operator", "effect: read", "onUncertain: operator", "NotYetSupported", "spec.tools[0].onUncertain"},
		{"http protocol", "args: [--headless]", "protocol: http", "NotYetSupported", "spec.local.protocol"},
		{"scope", "args: [--headless]", "scope: run", "NotYetSupported", "spec.local.scope"},
		{"checkout", "args: [--headless]", "checkout: read", "NotYetSupported", "spec.local.checkout"},
		{"parallel", "  remote:\n", "  parallelCalls: 4\n  remote:\n", "NotYetSupported", "spec.parallelCalls"},
		{"command timeout", "env: {MODE", "limits: {commandTimeout: 1m}\n  env: {MODE", "NotYetSupported", "spec.limits.commandTimeout"},
		{"no artifacts access", "artifacts: write", "artifacts: read", "NotAllowed", "spec.members[0].roleRef"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !strings.Contains(toolTeam, tt.old) {
				t.Fatalf("nothing to replace: %q", tt.old)
			}
			problems := problemsOf(strings.Replace(toolTeam, tt.old, tt.new, 1))
			if !slices.ContainsFunc(problems, func(p Problem) bool { return p.Code == tt.code && p.Field == tt.field }) {
				t.Errorf("want %s %s, got %+v", tt.code, tt.field, problems)
			}
		})
	}
	for _, ok := range [][2]string{{"cpu: 500m", "cpu: 2"}, {"cpu: 500m", "cpu: 0.5"}, {"https://reports.example.com/mcp", "http://127.0.0.1:99/mcp"}, {"/secrets/password", "/run/secrets/password"}} {
		if p := problemsOf(strings.Replace(toolTeam, ok[0], ok[1], 1)); len(p) != 0 {
			t.Errorf("%s: %v", ok[1], p)
		}
	}
}

func TestToolRuleProblems(t *testing.T) {
	with := func(rules string) []Problem {
		return problemsOf(strings.Replace(toolTeam, "  description: Visits.\n", "  description: Visits.\n  toolRules: ["+rules+"]\n", 1))
	}
	for _, tt := range []struct{ rule, code, field string }{
		{"{tool: send, action: approve}", "NotYetSupported", "action"},
		{"{tool: send, action: block}", "InvalidValue", "action"},
		{"{tool: send}", "InvalidValue", "action"},
		{"{action: deny}", "Required", "tool"},
		{"{tool: sned, action: deny}", "NotFound", "tool"},
		{"{tool: browser__click, action: deny}", "NotFound", "tool"},
		{"{tool: browser/unlisted, action: deny}", "NotFound", "tool"},
		{"{tool: other/*, action: deny}", "NotFound", "tool"},
		{"{tool: send, when: args.x ==, action: deny}", "InvalidValue", "when"},
		{"{tool: send, action: deny, reason: " + strings.Repeat("x", 501) + "}", "InvalidValue", "reason"},
	} {
		field := "spec.toolRules[0]." + tt.field
		if got := with(tt.rule); !slices.ContainsFunc(got, func(p Problem) bool { return p.Code == tt.code && p.Field == field }) {
			t.Errorf("%s: want %s, got %+v", tt.rule, tt.code, got)
		}
	}
	for _, ok := range []string{"{tool: send, action: deny}", "{tool: browser/click, when: 'args.x == 1', action: allow}", "{tool: browser/*, action: deny, reason: No.}", "{tool: reports/anything, action: deny}"} {
		if got := with(ok); len(got) != 0 {
			t.Errorf("%s: %+v", ok, got)
		}
	}
}

func TestUXExampleApplies(t *testing.T) {
	b, err := os.ReadFile("../../docs/spec/examples/ux-review-team.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if p := problemsOf(string(b)); len(p) != 0 {
		t.Error(p)
	}
}

func TestToolServerKeepsItsKey(t *testing.T) {
	objs, _ := Decode("x.yaml", strings.NewReader(toolTeam))
	s := *objs[0]
	s.Spec = &Secret{Keys: []string{"other"}}
	if p := CheckUsers(&s, objs[2:4]); len(p) != 3 || p[0].Code != "StillReferenced" {
		t.Errorf("%+v", p)
	}
}
