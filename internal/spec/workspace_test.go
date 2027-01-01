package spec

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSize(t *testing.T) {
	for in, want := range map[string]Size{"5Gi": 5 << 30, "50Mi": 50 << 20, "3Ki": 3 << 10, "1Ti": 1 << 40, "1025": 1025} {
		var s Size
		if err := json.Unmarshal([]byte(`"`+in+`"`), &s); err != nil || s != want || s.String() != in {
			t.Errorf("%s: %v (%d), %v", in, s, int64(s), err)
		}
	}
	var s Size
	if err := json.Unmarshal([]byte(`4096`), &s); err != nil || s != 4096 {
		t.Errorf("a number: %d, %v", int64(s), err)
	}
	for _, in := range []string{`"5GB"`, `"-1"`, `-1`, `"1.5Mi"`, `1.5`, `""`, `"Mi"`, `0`, `"0Mi"`, `"9999999Ti"`, `true`} {
		if err := json.Unmarshal([]byte(in), &s); err == nil {
			t.Errorf("%s accepted as %d", in, int64(s))
		}
	}
}

func sharedWork(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/shared-work.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDecodeSharedWork(t *testing.T) {
	objs, problems := Decode("x", strings.NewReader(sharedWork(t)))
	if problems = append(problems, Validate(objs, none)...); len(problems) != 0 {
		t.Fatal(problems)
	}
	w := objs[2].Spec.(*Workspace)
	if w.Files.MaxSize != 5<<30 || w.Files.MaxFileSize != 50<<20 || w.Files.MergeOn != "commit" ||
		time.Duration(w.Retention.Runs) != 30*24*time.Hour || time.Duration(w.Retention.Artifacts) != 90*24*time.Hour {
		t.Errorf("defaults: %+v", w)
	}
	team := objs[3].Spec.(*Team)
	if team.Workspaces[0].Isolation != "run" {
		t.Errorf("isolation: %q", team.Workspaces[0].Isolation)
	}
	if !slices.Contains(objs[3].Refs(), Key{Project: "default", Kind: "Workspace", Name: "notes"}) {
		t.Errorf("refs: %v", objs[3].Refs())
	}
	for _, o := range objs[2:] {
		b, _ := json.Marshal(o)
		var again Object
		if err := json.Unmarshal(b, &again); err != nil {
			t.Fatal(err)
		}
		if b2, _ := json.Marshal(&again); string(b) != string(b2) {
			t.Errorf("changed in a round trip:\n%s\n%s", b, b2)
		}
	}
}

func TestWorkspaceProblems(t *testing.T) {
	const evidence = "{type: string, format: specter-artifact}"
	files := func(s string) [2]string {
		return [2]string{"  collections:\n", "  files: {" + s + "}\n  collections:\n"}
	}
	const readerFiles = "[reader], files: read"
	tests := []struct {
		name        string
		replace     [2]string
		code, field string
	}{
		{"same collection", [2]string{"  collections:\n", "  collections:\n    - {name: findings, schema: {type: object}}\n"}, "DuplicateName", "spec.collections[1].name"},
		{"no schema", [2]string{"  collections:\n", "  collections:\n    - {name: a}\n"}, "InvalidSchema", "spec.collections[0].schema"},
		{"bad schema", [2]string{"claim: {type: string}", "claim: {type: 5}"}, "InvalidSchema", "spec.collections[0].schema"},
		{"schema of text", [2]string{"type: object", "type: string"}, "InvalidSchema", "spec.collections[0].schema"},
		{"guarded unknown", [2]string{"guarded: [confirmed]", "guarded: [nope]"}, "NotFound", "spec.collections[0].guarded[0]"},
		{"guarded required", [2]string{"guarded: [confirmed]", "guarded: [claim]"}, "InvalidValue", "spec.collections[0].guarded[0]"},
		{"artifact in anyOf", [2]string{evidence, "{anyOf: [" + evidence + "]}"}, "NotYetSupported", "spec.collections[0].schema"},
		{"artifact by reference", [2]string{evidence, evidence + "\n          other: {$ref: '#/properties/evidence'}"}, "NotYetSupported", "spec.collections[0].schema"},
		{"file size", files("maxSize: 1Mi, maxFileSize: 2Mi"), "InvalidValue", "spec.files.maxFileSize"},
		{"size text", files("maxSize: big"), "InvalidValue", "spec.files.maxSize"},
		{"import", files("import: {url: x}"), "NotYetSupported", "spec.files.import"},
		{"checks", files("checks: []"), "NotYetSupported", "spec.files.checks"},
		{"mergeOn later", files("mergeOn: taskSuccess"), "NotYetSupported", "spec.files.mergeOn"},
		{"mergeOn wrong", files("mergeOn: never"), "InvalidValue", "spec.files.mergeOn"},
		{"unknown workspace", [2]string{"workspaceRef: notes", "workspaceRef: nope"}, "NotFound", "spec.workspaces[0].workspaceRef"},
		{"unknown member", [2]string{"[reader], files", "[nobody], files"}, "NotFound", "spec.workspaces[0].access[0].members[0]"},
		{"no members", [2]string{"[reader], files", "[], files"}, "Required", "spec.workspaces[0].access[0].members"},
		{"twice", [2]string{"  workspaces:\n", "  workspaces:\n    - {workspaceRef: notes}\n"}, "DuplicateName", "spec.workspaces[1].workspaceRef"},
		{"isolation", [2]string{"workspaceRef: notes\n", "workspaceRef: notes\n      isolation: task\n"}, "InvalidValue", "spec.workspaces[0].isolation"},
		{"merge", [2]string{readerFiles, "[reader], files: merge"}, "NotYetSupported", "spec.workspaces[0].access[0].files"},
		{"mount", [2]string{readerFiles, "[reader], mount: /w, files: read"}, "NotYetSupported", "spec.workspaces[0].access[0].mount"},
		{"bad level", [2]string{readerFiles, "[reader], files: all"}, "InvalidValue", "spec.workspaces[0].access[0].files"},
		{"bad work level", [2]string{"workLog: claim", "workLog: write"}, "InvalidValue", "spec.workspaces[0].access[0].workLog"},
		{"bad path", [2]string{readerFiles, "[reader], paths: [../x], files: read"}, "InvalidPath", "spec.workspaces[0].access[0].paths[0]"},
		{"paths alone", [2]string{readerFiles, "[reader], paths: [/docs]"}, "InvalidValue", "spec.workspaces[0].access[0].paths"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			text := sharedWork(t)
			if !strings.Contains(text, tt.replace[0]) {
				t.Fatalf("nothing to replace: %q", tt.replace[0])
			}
			objs, problems := Decode("x.yaml", strings.NewReader(strings.Replace(text, tt.replace[0], tt.replace[1], 1)))
			problems = append(problems, Validate(objs, none)...)
			for _, p := range problems {
				if p.Code == tt.code && p.Field == tt.field && strings.HasPrefix(p.Pos, "x.yaml:") {
					return
				}
			}
			t.Errorf("want %s %s, got %+v", tt.code, tt.field, problems)
		})
	}
}

func TestCleanPath(t *testing.T) {
	for in, want := range map[string]string{"/a/b.md": "a/b.md", "a/b.md": "a/b.md", "é.md": "é.md", " a": " a", "...": "...",
		".github/x": ".github/x", "-n": "-n", strings.Repeat("a", 1024): strings.Repeat("a", 1024)} {
		if got, err := CleanPath(in); err != nil || got != want {
			t.Errorf("%q: %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "/", "//a", "a//b", "a/", ".", "./a", "a/../b", "..", ".git/x", "a/.GIT/x", "git~1/x", ".git /x", ".git./x",
		".g\u200cit/x", ".git::$INDEX_ALLOCATION/x", `a\b`, "a\nb", "a\x00", "a\x7f", "a\xff", strings.Repeat("a", 1025)} {
		if got, err := CleanPath(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestArtifactRefs(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{
		"evidence":{"type":"string","format":"specter-artifact"},
		"more":{"type":"array","items":{"type":"string","format":"specter-artifact"}},
		"deep":{"type":"object","properties":{"file":{"type":"string","format":"specter-artifact"},"text":{"type":"string"}}},
		"text":{"type":"string"}}}`)
	var record map[string]any
	if err := json.Unmarshal([]byte(`{"evidence":"a1","more":["a2","a3"],"deep":{"file":"a4","text":"a5"},"text":"a6"}`), &record); err != nil {
		t.Fatal(err)
	}
	if got := ArtifactRefs(schema, record); !reflect.DeepEqual(got, []ArtifactRef{{"deep.file", "a4"}, {"evidence", "a1"}, {"more[0]", "a2"}, {"more[1]", "a3"}}) {
		t.Errorf("got %v", got)
	}
	if got := ArtifactRefs(schema, map[string]any{"evidence": nil, "more": "a1"}); len(got) != 0 {
		t.Errorf("got %v", got)
	}
}
