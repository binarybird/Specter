package main

import (
	"os"
	"strings"
	"testing"
)

const before = `{
  "security": [{"token": []}],
  "paths": {"/v1/runs": {
    "get": {"operationId": "ListRuns", "parameters": [{"name": "after", "in": "query", "schema": {"type": "string"}}],
      "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Run"}}}}, "409": {"x-codes": ["Full", "Gone"]}}},
    "post": {"operationId": "AddRun",
      "requestBody": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Wish"}}}},
      "responses": {"200": {"content": {"application/json": {"schema": {"$ref": "#/components/schemas/Run"}}}}}}}},
  "components": {"securitySchemes": {"token": {"type": "http", "scheme": "bearer"}}, "schemas": {
    "Run": {"type": "object", "required": ["name"], "properties": {
      "name": {"type": "string", "description": "Its name."}, "size": {"type": "integer"},
      "status": {"anyOf": [{"$ref": "#/components/schemas/State"}, {"type": "string"}]},
      "spec": {"type": "object", "x-by-kind": {"Role": "#/components/schemas/Role"}},
      "detail": {"type": "object", "x-by-kind": {"Role": "#/components/schemas/Detail"}},
      "parts": {"type": "array", "items": {"$ref": "#/components/schemas/Run"}},
      "labels": {"type": "object", "additionalProperties": {"type": "string"}}}},
    "Role": {"type": "object", "properties": {"prompt": {"type": "string"}}},
    "Detail": {"type": "object", "properties": {"phase": {"type": "string"}}},
    "State": {"type": "object", "properties": {"paused": {"type": "boolean"}}},
    "Wish": {"type": "object", "required": ["text"], "properties": {"text": {"type": "string"}, "size": {"type": "integer"}}}}}
}`

func TestCompare(t *testing.T) {
	for name, tt := range map[string]struct{ old, new, want string }{
		"nothing":             {"", "", ""},
		"another description": {`"Its name."`, `"A name."`, ""},
		"a new field":         {`"size": {"type": "integer"},`, `"size": {"type": "integer"}, "color": {"type": "string"},`, ""},
		"always sent now":     {`"required": ["name"]`, `"required": ["name", "size"]`, ""},
		"a new parameter":     {`[{"name": "after"`, `[{"name": "limit", "in": "query", "schema": {"type": "integer"}}, {"name": "after"`, ""},
		"a new operation":     {`"/v1/runs": {`, `"/v1/x": {"get": {"operationId": "X", "responses": {}}}, "/v1/runs": {`, ""},
		"may be left out now": {`"required": ["text"]`, `"required": []`, ""},
		"a new choice":        {`{"type": "string"}]`, `{"type": "string"}, {"type": "integer"}]`, ""},

		"a definition": {`"prompt"`, `"text"`, ""}, // has its own version
		"a new kind":   {`"#/components/schemas/Detail"}`, `"#/components/schemas/Detail", "Team": "#/components/schemas/State"}`, ""},
		"a new code":   {`["Full"`, `["New", "Full"`, ""},

		"no code":              {`["Full", `, `[`, "409 Full is gone"},
		"another sign-in":      {`"bearer"`, `"basic"`, "sign in"},
		"no token needed":      {`[{"token": []}]`, `[]`, "sign in"},
		"no kind":              {`"x-by-kind": {"Role": "#/components/schemas/Role"}`, `"x-by-kind": {}`, "spec of a Role"},
		"deep in a kind":       {`"phase"`, `"state"`, "Detail.phase is gone"},
		"no address":           {`"/v1/runs"`, `"/v1/teamruns"`, "GET /v1/runs is gone"},
		"no operation":         {`"post"`, `"put"`, "POST /v1/runs is gone"},
		"another name":         {`"AddRun"`, `"CreateRun"`, "AddRun"},
		"no field":             {`"size": {"type": "integer"},`, ``, "size is gone"},
		"another type":         {`"name": {"type": "string"`, `"name": {"type": "integer"`, "name has another type"},
		"in a map":             {`"additionalProperties": {"type": "string"}`, `"additionalProperties": {"type": "integer"}`, "labels.* has another type"},
		"deep in a choice":     {`"paused"`, `"halted"`, "State.paused is gone"},
		"no choice any more":   {`{"$ref": "#/components/schemas/State"}, `, ``, "State] is no choice"},
		"another choice":       {`{"type": "string"}]`, `{"type": "integer"}]`, "is no choice"},
		"not always sent":      {`"required": ["name"]`, `"required": []`, "name can be missing"},
		"needed in a request":  {`"required": ["text"]`, `"required": ["text", "size"]`, "size is needed"},
		"no parameter":         {`"name": "after"`, `"name": "from"`, "parameter after is gone"},
		"a needed parameter":   {`"name": "after"`, `"required": true, "name": "after"`, "parameter after is needed"},
		"a new one, needed":    {`[{"name": "after"`, `[{"name": "limit", "required": true, "in": "query", "schema": {"type": "integer"}}, {"name": "after"`, "parameter limit is needed"},
		"no answer like that":  {`"200"`, `"202"`, "answer 200 is gone"},
		"another content type": {`"application/json"`, `"text/plain"`, "application/json is gone"},
	} {
		if !strings.Contains(before, tt.old) {
			t.Fatalf("%s: nothing to replace", name)
		}
		got, err := compare([]byte(before), []byte(strings.Replace(before, tt.old, tt.new, 1)))
		all := strings.Join(got, "\n")
		if err != nil || (tt.want == "") != (all == "") || !strings.Contains(all, tt.want) {
			t.Errorf("%s: %q, %v; want %q", name, all, err, tt.want)
		}
	}
	if _, err := compare([]byte(`{}`), []byte(before)); err == nil {
		t.Error("an empty file counts as a description")
	}
}

func TestOwnFile(t *testing.T) {
	b, err := os.ReadFile("../../api/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := compare(b, b); err != nil || len(got) != 0 {
		t.Errorf("%v %v", got, err)
	}
	changed := strings.ReplaceAll(string(b), `"paused": {`, `"halted": {`)
	if got, err := compare(b, []byte(changed)); err != nil || !strings.Contains(strings.Join(got, " "), "RunStatus.paused is gone") {
		t.Errorf("%v %v", got, err)
	}
}
