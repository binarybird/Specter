package server

import (
	"encoding/json"
	"net/url"
	"testing"

	"specter/api"
)

func TestFleet(t *testing.T) {
	r := start(t)
	r.want(r.do("POST", "/v1/apply", "1", applyBody(t)), 200)
	r.want(r.do("POST", "/v1/apply", "2", applyBody(t, `"name":"r1"`, `"name":"r2"`)), 200)
	r.want(r.do("GET", "/v1/projects", "", ""), 200, `"name":"default"`, `"Running":2`)
	r.want(r.do("GET", "/v1/projects", "", "", "Authorization", "Bearer x"), 401)
	r.want(r.do("GET", "/v1/agents?run=r2&limit=5", "", ""), 200, `"address":"r2/writer-0"`, `"more":false`)
	got := r.do("GET", "/v1/runs?limit=1", "", "")
	r.want(got, 200, `"name":"r2"`, `"more":true`, `"team":"solo"`)
	var page api.Page[api.RunSummary]
	if err := json.Unmarshal([]byte(got.body), &page); err != nil {
		t.Fatal(err)
	}
	r.want(r.do("GET", "/v1/runs?limit=1&after="+url.QueryEscape(page.Next), "", ""), 200, `"name":"r1"`, `"more":false`)
	r.want(r.do("GET", "/v1/runs?project=none&phase=Running&word=x", "", ""), 200, `"items":[]`)
	for _, q := range []string{"limit=0", "limit=501", "limit=x", "after=x", "project=A_B", "word=%00", "phase=%ff"} {
		r.want(r.do("GET", "/v1/runs?"+q, "", ""), 400, "InvalidRequest")
	}
	r.want(r.do("GET", "/v1/agents?run=%2F", "", ""), 400, "InvalidRequest")
}
