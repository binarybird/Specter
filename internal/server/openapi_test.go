package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"specter/internal/mcp"
	"specter/internal/model"
	"strconv"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"specter/api"
	"specter/internal/spec"
)

func TestOpenAPIFile(t *testing.T) {
	got := openAPI(t)
	if *update {
		if err := os.WriteFile("../../api/openapi.json", got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if !bytes.Equal(got, api.OpenAPI) {
		t.Error("api/openapi.json does not describe this server. Run `go test ./internal/server -run OpenAPIFile -update` and read what changed")
	}
}

func TestOpenAPIIsValid(t *testing.T) {
	b, err := os.ReadFile("testdata/openapi-3.1-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(b, &s); err != nil {
		t.Fatal(err)
	}
	r, err := s.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(api.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	if err := r.Validate(doc); err != nil {
		t.Error(err)
	}
	delete(doc["paths"].(map[string]any)["/v1/version"].(map[string]any)["get"].(map[string]any), "responses")
	doc["paths"].(map[string]any)["version"] = true
	if r.Validate(doc) == nil {
		t.Error("the check finds nothing wrong with a broken file")
	}
	for _, m := range regexp.MustCompile(`"\$ref": "#/components/(\w+)/(\w+)"`).FindAllSubmatch(api.OpenAPI, -1) {
		part := doc["components"].(map[string]any)[string(m[1])].(map[string]any)
		if part[string(m[2])] == nil {
			t.Errorf("nothing is at %s", m[0])
		}
	}
}

func TestRoutesAreDescribed(t *testing.T) {
	ids := map[string]bool{}
	for _, rt := range routes {
		if rt.id == "" || rt.summary == "" || ids[rt.id] {
			t.Errorf("%s: id %q, summary %q", rt.pattern, rt.id, rt.summary)
		}
		ids[rt.id] = true
	}
	d := described(t)
	for path, item := range d.Paths {
		for method, op := range item {
			var inPath []string
			keyed := false
			for _, p := range op.Parameters {
				if p.In == "path" {
					inPath = append(inPath, "{"+p.Name+"}")
				}
				if p.Description == "" {
					t.Errorf("%s %s: %s has no description", method, path, p.Name)
				}
				keyed = keyed || p.Name == "Idempotency-Key" && p.Required
			}
			if want := regexp.MustCompile(`\{\w+\}`).FindAllString(path, -1); !slices.Equal(inPath, want) {
				t.Errorf("%s %s: path parameters %v", method, path, inPath)
			}
			if keyed != (method != "get") {
				t.Errorf("%s %s: Idempotency-Key %v", method, path, keyed)
			}
			if len(op.Responses["200"].Content) != 1 {
				t.Errorf("%s %s: answer %+v", method, path, op.Responses["200"])
			}
		}
	}
}

func TestErrorCodes(t *testing.T) {
	_, consts := comments(t, "../../api")
	for code := range statuses {
		if !consts[code] {
			t.Errorf("package api has no constant %s", code)
		}
	}
	for _, rt := range routes {
		for _, code := range rt.errors {
			if statuses[code] == 0 {
				t.Errorf("%s: %s has no status", rt.id, code)
			}
		}
	}
	r := full(t)
	r.want(r.do("GET", "/v1/projects/default/teamruns/r1/can-send?from=lead-0&to=nobody&kind=ask", "", ""), 404, "UnknownRecipient")
}

// What the other tests leave out, so that each operation is checked against its
// description with success and with an error.
func TestEveryOperation(t *testing.T) {
	r := full(t, "description: Writes.,", "description: Writes., tools: [{serverRef: remote, allow: [look]}],", "entrypoint: lead", "entrypoint: lead\n  interactive: true")
	for _, says := range []string{"Looks.", "Looks around."} {
		if _, err := r.control.SawTools(t.Context(), r.ref, "remote", []mcp.Definition{{Name: "look", Description: says, Schema: json.RawMessage(`{"type":"object"}`)}}); err != nil {
			t.Fatal(err)
		}
	}
	const project = "/v1/projects/default"
	const run = project + "/teamruns/r1"
	const tools = project + "/toolservers/remote"
	var found api.List[api.ToolState]
	got := r.do("GET", tools+"/tools", "", "")
	r.want(got, 200, "Looks around.")
	json.Unmarshal([]byte(got.body), &found)
	r.want(r.do("POST", tools+"/tools", "t1", `{"tools": {"look": "`+found.Items[0].Hash+`"}}`), 200, `["look"]`)
	r.want(r.do("POST", tools+"/test", "t2", ""), 200, `"error"`)

	var files api.List[api.Commit]
	r.want(r.do("POST", notes+"/files", "f1", tarOf(reg("a.md", "two"))), 200)
	json.Unmarshal([]byte(r.do("GET", notes+"/history", "", "").body), &files)
	r.want(r.do("GET", notes+"/diff?from="+files.Items[1].Commit, "", ""), 200, "+two")

	// A task with something unread goes on at once, so it reads first.
	var read []string
	w, err := r.control.Work(t.Context(), r.ref)
	for _, u := range w.Unread {
		read = append(read, u.ID)
	}
	res, err2 := r.control.Reserve(t.Context(), r.ref, r.conv, spec.Budget{Turns: 1})
	_, err3 := r.control.CommitReply(t.Context(), r.ref, res.ID, nil, read, model.Message{Role: "assistant", Text: "Hm."}, nil, 0)
	if err := errors.Join(err, err2, err3); err != nil {
		t.Fatal(err)
	}
	if err := r.control.BlockTask(t.Context(), r.ref, r.conv, "No pen", nil); err != nil {
		t.Fatal(err)
	}
	r.want(r.do("POST", run+"/tasks/a/resume", "r1", `{"text": "Use a pencil."}`), 200)
	r.want(r.do("POST", run+"/agents/lead-0/messages", "m1", `{"text": "Where is it?"}`), 200, `"task":"a"`, `"id":"m`)
	r.want(r.do("POST", run+"/agents/lead-0/messages", "m2", `{"text": ""}`), 400, "InvalidRequest")
	r.want(r.do("POST", run+"/agents/none-0/messages", "m3", `{"text": "x"}`), 404, "NotFound")
	r.want(r.do("POST", run+"/tasks/b/cancel", "r2", ""), 200)
	r.want(r.do("POST", run+"/deadletters/m1/discard", "r3", ""), 200)

	r.want(r.do("PUT", project+"/secrets/keys/values/model", "r4", ""), 400, "InvalidRequest")
	for i, bad := range []string{
		"POST " + tools + "x/tools", "POST " + tools + "x/test", "GET " + tools + "x/tools", "GET " + project + "/secrets/none/check",
		"POST " + run + "x/pause", "POST " + run + "x/resume", "POST " + run + "x/cancel", "POST " + run + "/agents/none-0/pause", "POST " + run + "/agents/none-0/resume",
		"GET " + run + "/agents/none-0/contacts", "GET " + project + "/deadletters?run=A", "GET " + notes + "x/files", "GET " + notes + "x/usage", "GET " + notes + "x/artifacts", "GET " + notes + "/artifacts/a99",
	} {
		method, path, _ := strings.Cut(bad, " ")
		body := ""
		if strings.HasSuffix(bad, "x/tools") && method == "POST" {
			body = `{"tools": {"look": "x"}}`
		}
		r.want(r.do(method, path, fmt.Sprint("e", i), body), 404, "NotFound")
	}
}

func TestPushOnce(t *testing.T) {
	r := full(t)
	push := func(key, text, query string) reply {
		return r.do("POST", notes+"/files"+query, key, tarOf(reg("a.md", text)))
	}
	first := push("same", "first", "")
	r.want(first, 200)
	r.want(push("other", "newer", ""), 200)
	if again := push("same", "first", ""); again != first {
		t.Errorf("a repeat gives %+v, not %+v", again, first)
	}
	r.want(r.do("GET", notes+"/file?path=a.md", "", ""), 200, "newer")
	r.want(push("same", "else", ""), 409, "IdempotencyConflict")
	r.want(push("same", "first", "?delete=true"), 409, "IdempotencyConflict")
	r.want(push("nothing", "newer", ""), 200, `"added":0`)
	r.want(push("third", "third", ""), 200)
	r.want(push("nothing", "newer", ""), 200, `"added":0`)
	r.want(r.do("GET", notes+"/file?path=a.md", "", ""), 200, "third")
}

func TestChangesNeedAKey(t *testing.T) {
	r := full(t)
	values := strings.NewReplacer("{project}", "default", "{kind}", "teamruns", "{name}", "r1", "{agent}", "lead-0", "{task}", "a", "{letter}", "m1", "{key}", "user", "{id}", "x")
	for _, rt := range routes {
		if method, path, _ := strings.Cut(rt.pattern, " "); method != "GET" {
			r.want(r.do(method, values.Replace(path), "", "{}"), 400, "Idempotency-Key")
		}
	}
}

// A newer program may ask for anything.
func TestUnknownAddresses(t *testing.T) {
	r := start(t)
	for _, path := range []string{"/v2", "/v1/projects/default/events", "/v1/projects/default/agents/x", "/v1/projects/default/roles/a/b"} {
		r.want(r.do("GET", path, "", ""), 404, "older than the program")
	}
	if got := r.do("GET", "/v1/projects/default/roles/none", "", ""); got.code != 404 || strings.Contains(got.body, "older") {
		t.Errorf("%+v", got)
	}
}

func TestAuditPages(t *testing.T) {
	r := full(t)
	var p api.Page[api.AuditEntry]
	r.want(r.do("GET", "/v1/projects/default/audit?after=x", "", ""), 400, "InvalidRequest")
	json.Unmarshal([]byte(r.do("GET", "/v1/projects/default/audit", "", "").body), &p)
	if len(p.Items) < 3 || p.More {
		t.Fatalf("%d entries, more %v", len(p.Items), p.More)
	}
	second := p.Items[1]
	json.Unmarshal([]byte(r.do("GET", fmt.Sprintf("/v1/projects/default/audit?after=%d", second.Sequence), "", "").body), &p)
	if p.Items[0].Sequence <= second.Sequence {
		t.Errorf("%+v", p.Items[0])
	}
}

// What an object holds can only be read by its kind.
func TestKindsAreTold(t *testing.T) {
	var file struct {
		Components struct {
			Schemas map[string]struct {
				Properties map[string]struct {
					Kinds map[string]string `json:"x-by-kind"`
				}
			}
		}
	}
	if err := json.Unmarshal(api.OpenAPI, &file); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Object", "Definition"} {
		got := file.Components.Schemas[name].Properties["spec"].Kinds
		if !slices.Equal(slices.Sorted(maps.Keys(got)), slices.Sorted(slices.Values(spec.Kinds()))) || got["Role"] != "#/components/schemas/Role" {
			t.Errorf("%s: %v", name, got)
		}
	}
	if got := file.Components.Schemas["Object"].Properties["status"].Kinds; len(got) != 2 || got["TeamRun"] != "#/components/schemas/RunStatus" {
		t.Errorf("%v", got)
	}
	if strings.Contains(string(api.OpenAPI), `"yours"`) {
		t.Error("who asks is no matter of the API")
	}
}

func TestVersionRoute(t *testing.T) {
	r := start(t)
	var v api.Version
	got := r.do("GET", "/v1/version", "", "")
	r.want(got, 200, `"features":["watch","operator-messages"]`)
	if err := json.Unmarshal([]byte(got.body), &v); err != nil || v.API != "v1" || v.Version == "" {
		t.Errorf("%+v %v", v, err)
	}
	r.want(r.do("GET", "/v1/openapi.json", "", ""), 200, `"openapi":"3.1.0"`)
	for _, path := range []string{"/v1/version", "/v1/openapi.json"} {
		r.want(r.do("GET", path, "", "", "Authorization", ""), 401)
	}
}

// document is the part of an OpenAPI file that tests read.
type document struct {
	Paths      map[string]map[string]operation
	Components struct{ Schemas map[string]json.RawMessage }
}

type operation struct {
	OperationID string
	Parameters  []struct {
		Name, In, Description string
		Required              bool
	}
	RequestBody *struct{ Content map[string]media }
	Responses   map[string]struct {
		Description string
		Content     map[string]media
	}
}

type media struct{ Schema json.RawMessage }

func described(t *testing.T) (d document) {
	t.Helper()
	if err := json.Unmarshal(api.OpenAPI, &d); err != nil {
		t.Fatal(err)
	}
	return d
}

type object = map[string]any

func ref(name string) object { return object{"$ref": "#/components/schemas/" + name} }

// generator makes schemas from Go types, with the comments as descriptions.
type generator struct {
	*testing.T
	schemas object
	types   map[string]reflect.Type
	docs    map[string]string // of "Type" and "Type.Field"
}

// comments reads what a folder's files say about types and fields, and which
// constants there are.
func comments(t *testing.T, folder string) (docs map[string]string, consts map[string]bool) {
	t.Helper()
	docs, consts = map[string]string{}, map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(folder, "*.go"))
	line := func(groups ...*ast.CommentGroup) string {
		for _, g := range groups {
			if g != nil {
				return strings.Join(strings.Fields(g.Text()), " ")
			}
		}
		return ""
	}
	for _, name := range files {
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ParseComments)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			g, ok := d.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, s := range g.Specs {
				switch s := s.(type) {
				case *ast.ValueSpec:
					for _, n := range s.Names {
						consts[n.Name] = g.Tok == token.CONST
					}
				case *ast.TypeSpec:
					docs[s.Name.Name] = line(s.Doc, g.Doc)
					if st, ok := s.Type.(*ast.StructType); ok {
						for _, f := range st.Fields.List {
							for _, n := range f.Names {
								docs[s.Name.Name+"."+n.Name] = line(f.Doc, f.Comment)
							}
						}
					}
				}
			}
		}
	}
	return docs, consts
}

// Types that are written in another way than Go's reflection tells.
var written = map[reflect.Type]object{
	reflect.TypeFor[json.RawMessage](): {},
	reflect.TypeFor[api.Duration]():    {"type": "string", "description": "A whole number and a unit, such as 30s, 10m, 4h or 90d. Measured times may have a fraction, such as 3.2s."},
	reflect.TypeFor[api.Size]():        {"type": []string{"string", "integer"}, "description": "Bytes, or a number and a unit, such as 50Mi or 5Gi. Answers hold text."},
	reflect.TypeFor[spec.CPU]():        {"type": []string{"string", "number"}, "description": "Processors, such as 2, 0.5 or 500m. Answers hold text."},
	reflect.TypeFor[spec.Count]():      {"type": []string{"integer", "object"}, "description": "A number, or {initial, max} when agents may be started later."},
}

// Fields that hold any JSON in Go, and something known in the API.
var known = map[string]func() object{
	"Object.Spec":     func() object { return anyKind() },
	"Definition.Spec": func() object { return anyKind() },
	"Object.Status":   func() object { return byKind(map[string]string{"TeamRun": "RunStatus", "Secret": "SecretStatus"}) },
}

func anyKind() object {
	all := map[string]string{}
	for _, k := range spec.Kinds() {
		all[k] = k
	}
	return byKind(all)
}

// byKind is a field whose schema depends on the field kind beside it. OpenAPI
// has no words for that which programs that generate clients understand, and a
// choice of schemas would let them take a wrong one. So for them it is any
// object, and an extension names the schemas.
func byKind(all map[string]string) object {
	refs := object{}
	for kind, name := range all {
		refs[kind] = "#/components/schemas/" + name
	}
	return object{"type": "object", "x-by-kind": refs}
}

var generic = regexp.MustCompile(`^(\w+)\[.*?(\w+)\]$`)

func (g *generator) schema(t reflect.Type) object {
	if s, ok := written[t]; ok {
		return maps.Clone(s)
	}
	switch t.Kind() {
	case reflect.Pointer:
		return g.schema(t.Elem())
	case reflect.Bool:
		return object{"type": "boolean"}
	case reflect.Int, reflect.Int64:
		return object{"type": "integer"}
	case reflect.Float64:
		return object{"type": "number"}
	case reflect.String:
		return object{"type": "string"}
	case reflect.Interface:
		return object{}
	case reflect.Slice:
		return object{"type": "array", "items": g.schema(t.Elem())}
	case reflect.Map:
		return object{"type": "object", "additionalProperties": g.schema(t.Elem())}
	case reflect.Struct:
		if t.String() == "time.Time" {
			return object{"type": "string", "format": "date-time"}
		}
		name := t.Name()
		if m := generic.FindStringSubmatch(name); m != nil {
			if name = m[2] + m[1]; m[2] == "string" {
				name = "String" + m[1]
			}
		}
		if old, ok := g.types[name]; ok {
			if old != t {
				g.Fatalf("%v and %v have the same name", old, t)
			}
			return ref(name)
		}
		g.types[name] = t
		out := object{"type": "object"}
		if d := g.docs[t.Name()]; d != "" {
			out["description"] = d
		}
		properties, required := object{}, []string{}
		for _, f := range reflect.VisibleFields(t) {
			tag, options, _ := strings.Cut(f.Tag.Get("json"), ",")
			if f.Anonymous || tag == "-" || !f.IsExported() || f.Type == reflect.TypeFor[spec.Later]() {
				continue
			}
			owner := t
			if len(f.Index) > 1 {
				owner = t.FieldByIndex(f.Index[:len(f.Index)-1]).Type
			}
			id := owner.Name() + "." + f.Name
			s := g.schema(f.Type)
			if k, ok := known[id]; ok {
				s = k()
			}
			if d := g.docs[id]; d != "" {
				s["description"] = d
			}
			if s["x-by-kind"] != nil {
				s["description"] = "It depends on kind: x-by-kind names the schema for each."
			}
			properties[tag] = s
			if options == "" && owner.PkgPath() != reflect.TypeFor[spec.Role]().PkgPath() {
				required = append(required, tag)
			}
		}
		if out["properties"] = properties; len(required) > 0 {
			out["required"] = required
		}
		g.schemas[name] = out
		return ref(name)
	}
	g.Fatalf("no schema for %v", t)
	return nil
}

func specOf(t *testing.T, kind string) reflect.Type {
	t.Helper()
	var o spec.Object
	if err := json.Unmarshal([]byte(`{"kind": "`+kind+`", "spec": {}}`), &o); err != nil {
		t.Fatal(err)
	}
	return reflect.TypeOf(o.Spec).Elem()
}

const aboutAPI = "Everything that Specter does for people and programs. " +
	"Within v1, routes, parameters, fields, values and error codes may be added, and none removed or given another meaning: ignore what you do not know. " +
	"Send the same Idempotency-Key again when a change got no answer, or an error whose retry is sameKey; nothing happens twice, except that TestToolServer tests again. " +
	"Requests from web pages are refused."

var aboutPath = map[string]string{
	"project": "The project, such as default.", "name": "The object's name.", "agent": "The agent's name within its run, such as writer-0.",
	"task": "The task's name within its run.", "letter": "The message, such as m12.", "key": "The key of the secret.", "id": "The ID from the list.",
	"kind": "The kind of object, in lower case and with an s: ",
}

func openAPI(t *testing.T) []byte {
	t.Helper()
	g := &generator{T: t, schemas: object{}, types: map[string]reflect.Type{}, docs: map[string]string{}}
	own, _ := comments(t, "../spec")
	maps.Copy(g.docs, own)
	public, _ := comments(t, "../../api")
	maps.Copy(g.docs, public)
	for _, k := range spec.Kinds() {
		g.schema(specOf(t, k))
		about := g.docs[k]
		g.schemas[k].(object)["description"] = strings.TrimSpace(about + " This is the spec of a " + k + ". Fields that are left out get defaults; `specter lint` says whether a definition is right.")
	}
	g.schema(reflect.TypeFor[api.RunStatus]())
	g.schema(reflect.TypeFor[api.SecretStatus]())
	failure := object{"application/json": object{"schema": g.schema(reflect.TypeFor[api.Error]())}}
	paths := object{}
	for _, rt := range routes {
		method, path, _ := strings.Cut(rt.pattern, " ")
		op := object{"operationId": rt.id, "summary": rt.summary}
		params := []any{}
		codes := slices.Clone(rt.errors)
		codes = append(codes, api.Unauthenticated, api.Forbidden, api.Unavailable)
		for _, m := range regexp.MustCompile(`\{(\w+)\}`).FindAllStringSubmatch(path, -1) {
			about := aboutPath[m[1]]
			if m[1] == "kind" {
				about += strings.Join(slices.Sorted(maps.Keys(kindOf)), ", ") + "."
			}
			params = append(params, object{"name": m[1], "in": "path", "required": true, "description": about, "schema": object{"type": "string"}})
			if !slices.Contains(codes, api.NotFound) {
				codes = append(codes, api.NotFound)
			}
		}
		for _, q := range rt.query {
			s := object{"type": "string"}
			if q.kind != "" {
				s["type"] = q.kind
			}
			params = append(params, object{"name": q.name, "in": "query", "required": q.required, "description": q.about, "schema": s})
		}
		if len(rt.audit) > 0 {
			codes = append(codes, api.AuditUnavailable)
		}
		if method != "GET" {
			about := "A new random value for each change. Repeating the request with it gives the first answer again."
			if rt.repeats {
				about = "A new random value. Repeating the request with it does the work again."
			}
			params = append(params, object{"name": "Idempotency-Key", "in": "header", "required": true, "schema": object{"type": "string"}, "description": about})
			codes = append(codes, api.InvalidRequest, api.IdempotencyConflict)
		}
		if op["parameters"] = params; len(params) == 0 {
			delete(op, "parameters")
		}
		switch in := rt.in.(type) {
		case nil:
		case string:
			op["requestBody"] = object{"required": true, "content": object{in: object{"schema": object{"type": "string", "format": "binary"}}}}
		default:
			op["requestBody"] = object{"required": true, "content": object{"application/json": object{"schema": g.schema(reflect.TypeOf(in))}}}
		}
		answer := object{"description": "Done"}
		switch out := rt.out.(type) {
		case nil:
			answer["content"] = object{"application/json": object{"schema": object{"type": "object"}}}
		case lines:
			answer["description"] = "One JSON value a line, each sent as soon as it is known"
			answer["content"] = object{"application/x-ndjson": object{"schema": g.schema(reflect.TypeOf(out.of))}}
		case string:
			answer["content"] = object{out: object{"schema": object{"type": "string", "format": "binary"}}}
		default:
			answer["content"] = object{"application/json": object{"schema": g.schema(reflect.TypeOf(out))}}
		}
		byStatus := map[int][]string{}
		for _, c := range codes {
			if s := statuses[c]; !slices.Contains(byStatus[s], c) {
				byStatus[s] = append(byStatus[s], c)
			}
		}
		responses := object{"200": answer, "default": object{"description": "Another error", "content": failure}}
		for s, all := range byStatus {
			slices.Sort(all)
			responses[strconv.Itoa(s)] = object{"description": http.StatusText(s) + ": `" + strings.Join(all, "`, `") + "`", "x-codes": all, "content": failure}
		}
		op["responses"] = responses
		if paths[path] == nil {
			paths[path] = object{}
		}
		paths[path].(object)[strings.ToLower(method)] = op
	}
	doc := object{
		"openapi":    "3.1.0",
		"info":       object{"title": "Specter", "version": "v1", "description": aboutAPI, "license": object{"name": "MIT", "identifier": "MIT"}},
		"servers":    []any{object{"url": "http://127.0.0.1:7070", "description": "Where specterd listens unless it is told otherwise"}},
		"security":   []any{object{"token": []any{}}},
		"paths":      paths,
		"components": object{"schemas": g.schemas, "securitySchemes": object{"token": object{"type": "http", "scheme": "bearer", "description": "The token in the folder of specterd"}}},
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	e.SetIndent("", "  ")
	if err := e.Encode(doc); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
