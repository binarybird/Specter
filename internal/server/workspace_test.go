package server

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"specter.dev/specter/internal/audit"
	"specter.dev/specter/internal/db/dbtest"
	"specter.dev/specter/internal/spec"
)

const notes = "/v1/projects/default/workspaces/notes"

func startShared(t *testing.T) *rig {
	t.Helper()
	r := start(t)
	b, err := os.ReadFile("../spec/testdata/shared-work.yaml")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.Replace(string(b), "metadata: {name: notes}\nspec:\n", "metadata: {name: notes}\nspec:\n  files: {maxSize: 1Mi, maxFileSize: 4Ki}\n", 1) +
		"---\napiVersion: specter/v1alpha1\nkind: TeamRun\nmetadata: {name: r1}\nspec: {teamRef: shared, task: {input: {text: Share}}}\n"
	objs, problems := spec.Decode("x", strings.NewReader(text))
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	body, _ := json.Marshal(map[string]any{"objects": objs})
	r.want(r.do("POST", "/v1/apply", "1", string(body)), 200)
	return r
}

func tarOf(entries ...tar.Header) string {
	var b bytes.Buffer
	w := tar.NewWriter(&b)
	for _, h := range entries {
		text := h.Uname // borrowed for the content
		h.Uname, h.Size, h.Mode = "", int64(len(text)), 0o600
		if h.Typeflag != tar.TypeReg {
			h.Size, text = 0, ""
		}
		if err := w.WriteHeader(&h); err != nil {
			panic(err)
		}
		w.Write([]byte(text))
	}
	w.Close()
	return b.String()
}

func reg(name, text string) tar.Header {
	return tar.Header{Typeflag: tar.TypeReg, Name: name, Uname: text}
}

func (r *rig) audited(action string) (all []audit.Entry) {
	r.Helper()
	es, err := audit.List(r.Context(), r.pool, audit.Filter{Stream: "default", Action: action})
	if err != nil {
		r.Fatal(err)
	}
	return es
}

func TestPushHostile(t *testing.T) {
	r := startShared(t)
	r.want(r.do("POST", notes+"/files?message=First", "2", tarOf(reg("a.md", "one"))), 200, `"added":1`)
	big := reg("big", strings.Repeat("x", 4097))
	var many []tar.Header
	for i := range 300 {
		many = append(many, reg(fmt.Sprint("f", i), strings.Repeat("x", 4000)+fmt.Sprint(i)))
	}
	whole := tarOf(reg("b.md", "two"), reg("c.md", strings.Repeat("x", 3000)))
	for name, tt := range map[string]struct {
		body, code string
		status     int
	}{
		"above":     {tarOf(reg("b.md", "x"), reg("../x", "x")), "InvalidPath", 400},
		"git":       {tarOf(reg("x/.GIT/config", "x")), "InvalidPath", 400},
		"link":      {tarOf(reg("b.md", "x"), tar.Header{Typeflag: tar.TypeSymlink, Name: "l", Linkname: "/etc/passwd"}), "InvalidRequest", 400},
		"hard link": {tarOf(tar.Header{Typeflag: tar.TypeLink, Name: "l", Linkname: "a.md"}), "InvalidRequest", 400},
		"case":      {tarOf(reg("A.md", "x")), "InvalidPath", 400},
		"twice":     {tarOf(reg("b.md", "x"), reg("b.md", "y")), "InvalidPath", 400},
		"file size": {tarOf(big), "FileTooLarge", 413},
		"size":      {tarOf(many...), "WorkspaceFull", 413},
		"cut off":   {whole[:2000], "InvalidRequest", 400},
		"not a tar": {strings.Repeat("hello", 500), "InvalidRequest", 400},
		"empty":     {tarOf(), "InvalidRequest", 400},
	} {
		if got := r.do("POST", notes+"/files", "3", tt.body); got.code != tt.status || !strings.Contains(got.body, `"`+tt.code+`"`) {
			t.Errorf("%s: %d %s", name, got.code, got.body)
		}
	}
	if got := r.do("GET", notes+"/files", "", ""); strings.Count(got.body, `"path"`) != 1 {
		t.Errorf("main has %s", got.body)
	}
	if n := len(r.audited("workspace.pushed")); n != 1 {
		t.Errorf("%d pushes are recorded", n)
	}
	for _, pattern := range []string{"new-*", "*/tmp-*"} {
		if left, _ := filepath.Glob(filepath.Join(r.data, "repositories", pattern)); len(left) != 0 {
			t.Errorf("left behind: %v", left)
		}
	}
	r.want(r.do("POST", "/v1/projects/default/workspaces/nope/files", "4", tarOf(reg("a", ""))), 404)
}

func TestPushDuringRun(t *testing.T) {
	r := startShared(t)
	var wg sync.WaitGroup
	for i := range 6 {
		wg.Go(func() {
			if got := r.do("POST", notes+"/files", fmt.Sprint("p", i), tarOf(reg(fmt.Sprintf("d/%d", i), "x"))); got.code != 200 {
				t.Errorf("%d: %d %s", i, got.code, got.body)
			}
		})
	}
	wg.Wait()
	if got := r.do("GET", notes+"/files", "", ""); strings.Count(got.body, `"path"`) != 6 {
		t.Errorf("main has %s", got.body)
	}
	e := r.audited("workspace.pushed")
	if len(e) != 6 || e[5].Details["to"] == e[4].Details["to"] || e[5].Details["from"] != e[4].Details["to"] {
		t.Errorf("entries %+v", e)
	}
	r.want(r.do("POST", notes+"/files", "again", tarOf(reg("d/1", "x"))), 200, `"added":0`)
	if n := len(r.audited("workspace.pushed")); n != 6 {
		t.Errorf("%d entries after a push that changed nothing", n)
	}
}

func TestWorkspaceReadsAudited(t *testing.T) {
	r := startShared(t)
	r.want(r.do("POST", notes+"/files", "2", tarOf(reg("a.md", "one"))), 200)
	for _, path := range []string{"/file?path=/a.md", "/history?path=a.md", "/records?collection=findings&run=r1", "/artifacts?run=r1", "/work?run=r1"} {
		n := len(r.audited("workspace.read"))
		r.want(r.do("GET", notes+path, "", ""), 200)
		all := r.audited("workspace.read")
		if len(all) != n+1 {
			t.Fatalf("%s: %d entries", path, len(all)-n)
		}
		e := all[n]
		if e.Target.Kind != "Workspace" || e.Target.Name != "notes" || (e.Context.Run != "") != strings.Contains(path, "run=") || strings.Contains(path, "path=") != (e.Details["path"] == "a.md") {
			t.Errorf("%s: %+v", path, e)
		}
	}
	n := len(r.audited(""))
	r.want(r.do("GET", notes+"/files", "", ""), 200)
	r.want(r.do("GET", notes+"/usage", "", ""), 200)
	r.want(r.do("GET", notes+"/file?path=nope", "", ""), 404)
	if m := len(r.audited("")); m != n {
		t.Errorf("%d entries for what shows no content", m-n)
	}
	dbtest.BreakAudit(t, r.pool)
	for _, path := range []string{"/file?path=/a.md", "/history", "/records?collection=findings", "/work"} {
		if got := r.do("GET", notes+path, "", ""); got.code != 503 || strings.Contains(got.body, "one") {
			t.Errorf("%s without an audit log: %d %s", path, got.code, got.body)
		}
	}
}
