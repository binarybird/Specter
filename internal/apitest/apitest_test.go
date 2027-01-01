package apitest

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCheck(t *testing.T) {
	const meta = `"apiVersion":"specter/v1alpha1","metadata":{"name":"a","project":"p","uid":"u","revision":1,"createdAt":"2027-01-01T00:00:00Z","updatedAt":"2027-01-01T00:00:00Z"}`
	for name, tt := range map[string]struct {
		request, key string
		status       int
		answer, want string
	}{
		"right":                  {"GET /v1/projects/p/roles/a", "", 200, `{` + meta + `,"kind":"Role","spec":{"description":"d"}}`, ""},
		"another kind's fields":  {"GET /v1/projects/p/roles/a", "", 200, `{` + meta + `,"kind":"Role","spec":{"entrypoint":"d"}}`, "answer"},
		"a kind nobody knows":    {"GET /v1/projects/p/roles/a", "", 200, `{` + meta + `,"kind":"Rule","spec":{"description":"d"}}`, "answer"},
		"a status it has not":    {"GET /v1/projects/p/roles/a", "", 200, `{` + meta + `,"kind":"Role","spec":{},"status":{"keys":{},"usedBy":[]}}`, "answer"},
		"a code it has not":      {"GET /v1/projects/p/roles/a", "", 404, `{"code":"Lost","message":"m","retry":"no","fields":[]}`, "Lost"},
		"no key":                 {"POST /v1/projects/p/teamruns/a/pause", "", 200, `{}`, "Idempotency-Key"},
		"with a key":             {"POST /v1/projects/p/teamruns/a/pause", "k", 200, `{}`, ""},
		"no needed parameter":    {"GET /v1/projects/p/workspaces/a/records", "", 200, `{"items":[],"more":false}`, "collection"},
		"a parameter it has not": {"GET /v1/projects/p/workspaces/a/records?collection=c&x=1", "", 200, `{"items":[],"more":false}`, "parameter x"},
	} {
		method, path, _ := strings.Cut(tt.request, " ")
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Idempotency-Key", tt.key)
		err := Check(r, nil, tt.status, http.Header{"Content-Type": {"application/json"}}, []byte(tt.answer))
		if (err == nil) != (tt.want == "") || err != nil && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
