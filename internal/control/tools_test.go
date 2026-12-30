package control

import (
	"slices"
	"testing"
	"time"

	"specter.dev/specter/internal/spec"
)

const toolTeam = `apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: tool-key}
spec:
  keys: [token]
  derived: {bearer: "Bearer {{token}}"}
---
apiVersion: specter/v1alpha1
kind: SandboxProfile
metadata: {name: box}
spec:
  image: example.com/tools:latest
  resources: {cpu: 1, memory: 256Mi, disk: 64Mi, pids: 100}
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: inside}
spec:
  local: {profileRef: box}
  tools: [{name: look, effect: read}]
---
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: outside}
spec:
  remote:
    url: https://tools.example.com/mcp
    auth: {headers: [{name: Authorization, secretRef: {name: tool-key, key: bearer}}, {name: X-Token, secretRef: {name: tool-key, key: token}}]}
  tools: [{name: look, effect: read}]
---
apiVersion: specter/v1alpha1
kind: ModelEndpoint
metadata: {name: scripted}
spec: {provider: anthropic, models: [{name: test-model, contextWindow: 100000}]}
---
apiVersion: specter/v1alpha1
kind: Role
metadata: {name: user}
spec:
  description: Uses tools.
  prompt: {text: Use them.}
  model: {endpointRef: scripted, name: test-model}
  tools: [{serverRef: inside, allow: ["*"]}, {serverRef: outside, allow: [look, change]}]
---
apiVersion: specter/v1alpha1
kind: Team
metadata: {name: tools}
spec: {entrypoint: user, members: [{name: user, roleRef: user}]}
---
apiVersion: specter/v1alpha1
kind: TeamRun
metadata: {name: r1}
spec: {teamRef: tools, task: {input: {text: go}}}
`

func TestToolServerPinned(t *testing.T) {
	c, _ := opened(t)
	apply(t, c, "1", decode(t, toolTeam))
	if s := status(t, c, "r1"); s.Phase != "Pending" || s.Reason != "SecretNotSet: tool-key.token" {
		t.Errorf("without its key: %+v", s)
	}
	if err := c.SetSecret(ctx, by("2"), spec.Key{Project: "default", Kind: "Secret", Name: "tool-key"}, "token", []byte("a-long-token"), false); err != nil {
		t.Fatal(err)
	}
	if err := c.Reconcile(ctx, status(t, c, "r1").UID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if s := status(t, c, "r1"); s.Phase != "Running" {
		t.Errorf("with its key: %+v", s)
	}
	objs := decode(t, toolTeam)
	objs[1].Spec.(*spec.SandboxProfile).Resources.Pids = 7
	objs[2].Spec.(*spec.ToolServer).Tools = nil
	apply(t, c, "3", objs[1:3])
	a := only(t, c)
	in, out := a.Servers["inside"], a.Servers["outside"]
	if len(a.Servers) != 2 || in.Profile.Resources.Pids != 100 || len(in.Spec.Tools) != 1 || in.Pin.Revision != 1 || in.ProfilePin.Name != "box" || out.Profile != nil || out.Pin.Kind != "ToolServer" {
		t.Errorf("servers %+v", a.Servers)
	}
	s, err := c.Get(ctx, spec.Key{Project: "default", Kind: "Secret", Name: "tool-key"})
	if err != nil || !slices.Equal(s.Status.(*SecretStatus).UsedBy, []string{"ToolServer outside"}) {
		t.Errorf("%+v %v", s.Status, err)
	}
}
