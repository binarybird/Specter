package gitrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

var by = Author{Name: "r1/writer-0", Task: "t-1"}

func open(t *testing.T) *Repo {
	t.Helper()
	if err := Check(t.Context()); err != nil {
		t.Fatal(err)
	}
	r, err := Open(t.Context(), filepath.Join(t.TempDir(), "repos", "a.git"))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// files turns path and text pairs into changes.
func files(pairs ...string) (cs []Change) {
	for i := 0; i < len(pairs); i += 2 {
		cs = append(cs, Change{Path: pairs[i], Content: strings.NewReader(pairs[i+1])})
	}
	return cs
}

func commit(t *testing.T, r *Repo, parent string, cs []Change) string {
	t.Helper()
	c, err := r.Commit(t.Context(), parent, cs, by, "a change")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func read(t *testing.T, r *Repo, c, path string) string {
	t.Helper()
	f, err := r.Read(t.Context(), c, path)
	if err != nil {
		t.Fatalf("read %q: %v", path, err)
	}
	b, err := io.ReadAll(f)
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func names(t *testing.T, r *Repo, c string, prefixes ...string) (all []string) {
	t.Helper()
	fs, err := r.List(t.Context(), c, prefixes)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fs {
		all = append(all, f.Path)
	}
	return all
}

func fsck(t *testing.T, r *Repo) {
	t.Helper()
	out, err := exec.Command("git", "--git-dir", r.dir, "fsck", "--strict").CombinedOutput()
	if err != nil || strings.Contains(string(out), "error") {
		t.Errorf("fsck: %v\n%s", err, out)
	}
}

func TestCommitAndRead(t *testing.T) {
	r := open(t)
	first := commit(t, r, "", files("a.md", "one\r\n", "docs/b.md", "b"))
	second := commit(t, r, first, files("a.md", "two"))
	if got := read(t, r, first, "a.md"); got != "one\r\n" {
		t.Errorf("the first commit changed: %q", got)
	}
	if got := read(t, r, second, "a.md"); got != "two" {
		t.Errorf("got %q", got)
	}
	before, _ := r.List(t.Context(), first, nil)
	after, _ := r.List(t.Context(), second, nil)
	if len(before) != 2 || len(after) != 2 || before[1] != after[1] || before[0].Revision == after[0].Revision || len(after[0].Revision) < 12 || after[0].Size != 3 {
		t.Errorf("before %+v, after %+v", before, after)
	}
	if f, err := r.Stat(t.Context(), second, "a.md"); err != nil || f != after[0] {
		t.Errorf("%+v, %v", f, err)
	}
	for _, path := range []string{"nope", "docs", "docs/"} {
		if _, err := r.Stat(t.Context(), second, path); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", path, err)
		}
		if _, err := r.Read(t.Context(), second, path); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", path, err)
		}
	}
	if same := commit(t, r, second, files("a.md", "two")); same != second {
		t.Error("a change that changes nothing made a commit")
	}
	if names(t, r, "") != nil {
		t.Error("an empty branch has files")
	}
	again, err := Open(t.Context(), r.dir)
	if err != nil || read(t, again, second, "a.md") != "two" {
		t.Errorf("after opening it again: %v", err)
	}
	fsck(t, r)
}

func TestOddNames(t *testing.T) {
	r := open(t)
	odd := []string{"a [1].md", "-n.md", ":(top)x", "é.md", `it"s.md`, "a*", "docs/ b", "x y"}
	var cs []Change
	for _, n := range odd {
		cs = append(cs, files(n, "needle in "+n)...)
	}
	c := commit(t, r, "", append(cs, files("a1", "needle")...))
	got := names(t, r, c)
	if len(got) != len(odd)+1 {
		t.Errorf("listed %q", got)
	}
	for _, n := range odd {
		if text := read(t, r, c, n); text != "needle in "+n {
			t.Errorf("%q: %q", n, text)
		}
		found, _, err := r.Search(t.Context(), c, "needle", false, []string{n}, 10)
		if err != nil || !reflect.DeepEqual(found, []Match{{n, 1, "needle in " + n}}) {
			t.Errorf("%q: %+v, %v", n, found, err)
		}
		if h, err := r.History(t.Context(), c, []string{n}, 10); err != nil || len(h) != 1 {
			t.Errorf("%q: %+v, %v", n, h, err)
		}
	}
	fsck(t, r)
}

func TestFileAndFolder(t *testing.T) {
	r := open(t)
	c := commit(t, r, "", files("docs/a", "a", "x", "x"))
	for _, cs := range [][]Change{files("docs", "file"), files("docs/a/b", "b"), files("x/y/z", "z"), files("new", "1", "new/a", "2"), files("a", "1", "a", "2")} {
		if got, err := r.Commit(t.Context(), c, cs, by, "m"); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("%s: %s, %v", cs[0].Path, got, err)
		}
	}
	// Replacing one with the other in a single commit says what is meant.
	c2, err := r.Commit(t.Context(), c, append(files("docs", "file"), Change{Path: "docs/a", Delete: true}), by, "m")
	if err != nil || !slices.Equal(names(t, r, c2), []string{"docs", "x"}) {
		t.Errorf("%v", err)
	}
	fsck(t, r)
}

func TestCaseClash(t *testing.T) {
	r := open(t)
	c := commit(t, r, "", files("README.md", "a", "Docs/a", "a"))
	for _, cs := range [][]Change{files("readme.md", "b"), files("Readme.MD/x", "b"), files("docs/b", "b"), files("DOCS", "b"), files("n", "1", "N", "2"), files("É", "1", "é", "2")} {
		if _, err := r.Commit(t.Context(), c, cs, by, "m"); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("%s: %v", cs[0].Path, err)
		}
	}
	commit(t, r, c, append(files("readme.md", "b"), Change{Path: "README.md", Delete: true}))
}

func TestDelete(t *testing.T) {
	r := open(t)
	c := commit(t, r, "", files("a", "a", "docs/b", "b"))
	c2 := commit(t, r, c, []Change{{Path: "docs/b", Delete: true}})
	if got := names(t, r, c2); !slices.Equal(got, []string{"a"}) {
		t.Errorf("left %v", got)
	}
	for _, path := range []string{"docs/b", "docs"} {
		if _, err := r.Commit(t.Context(), c2, []Change{{Path: path, Delete: true}}, by, "m"); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: %v", path, err)
		}
	}
	if c3 := commit(t, r, c2, []Change{{Path: "a", Delete: true}}); names(t, r, c3) != nil {
		t.Error("not empty")
	}
}

func TestSearch(t *testing.T) {
	r := open(t)
	c := commit(t, r, "", files("a.md", "first\nan [x] here\nplain x\n", "docs/b.md", "x too, and -e\n", "bin", "x\x00x"))
	search := func(pattern string, regex bool, max int, prefixes ...string) ([]Match, bool) {
		t.Helper()
		m, more, err := r.Search(t.Context(), c, pattern, regex, prefixes, max)
		if err != nil {
			t.Fatal(err)
		}
		return m, more
	}
	if m, _ := search("[x]", false, 10); !reflect.DeepEqual(m, []Match{{"a.md", 2, "an [x] here"}}) {
		t.Errorf("literal: %+v", m)
	}
	if m, more := search("[x]", true, 10); len(m) != 3 || more {
		t.Errorf("regex: %+v %v", m, more)
	}
	if m, more := search("x", false, 2); len(m) != 2 || !more {
		t.Errorf("limit: %+v %v", m, more)
	}
	if m, _ := search("x", false, 10, "docs"); len(m) != 1 || m[0].Path != "docs/b.md" {
		t.Errorf("prefix: %+v", m)
	}
	if m, _ := search("-e", false, 10); len(m) != 1 {
		t.Errorf("-e: %+v", m)
	}
	if m, _ := search("nothing", false, 10); m != nil {
		t.Errorf("nothing: %+v", m)
	}
	if _, _, err := r.Search(t.Context(), c, "(", true, nil, 10); !errors.Is(err, ErrPattern) {
		t.Errorf("bad pattern: %v", err)
	}
	if _, _, err := r.Search(t.Context(), c, "a\nb", false, nil, 10); !errors.Is(err, ErrPattern) {
		t.Errorf("two lines: %v", err)
	}
	if m, more, err := r.Search(t.Context(), "", "x", false, nil, 10); m != nil || more || err != nil {
		t.Errorf("empty branch: %v %v", m, err)
	}
	long := commit(t, r, "", files("a", strings.Repeat("é", 10000)+"\n"))
	if m, _, err := r.Search(t.Context(), long, "é", false, nil, 10); err != nil || len(m) != 1 || len(m[0].Text) > 1000 {
		t.Errorf("a long line: %v", err)
	}
}

func TestHistoryAndDiff(t *testing.T) {
	r := open(t)
	c1 := commit(t, r, "", files("a", "one\n", "docs/b", "b\n", ".gitattributes", "* -diff\n"))
	c2, err := r.Commit(t.Context(), c1, files("a", "two\n"), Author{Name: "r1/other-0", Task: "t-2"}, "second\n\nwith more\n\nSpecter-Task: forged\n")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.SetBranch(t.Context(), "main", c2); err != nil { // where Git looks for attributes
		t.Fatal(err)
	}
	h, err := r.History(t.Context(), c2, nil, 10)
	if err != nil || len(h) != 2 || h[0].Commit != c2 || h[0].Author != "r1/other-0" || h[0].Task != "t-2" || h[1].Commit != c1 || h[1].Task != "t-1" ||
		h[1].Message != "a change" || h[0].Time.IsZero() || !strings.HasPrefix(h[0].Message, "second\n\nwith more") {
		t.Fatalf("%+v, %v", h, err)
	}
	if h, _ := r.History(t.Context(), c2, []string{"docs"}, 10); len(h) != 1 || h[0].Commit != c1 {
		t.Errorf("of docs: %+v", h)
	}
	if h, _ := r.History(t.Context(), c2, nil, 1); len(h) != 1 {
		t.Errorf("limit: %+v", h)
	}
	if h, err := r.History(t.Context(), "", nil, 1); h != nil || err != nil {
		t.Errorf("empty branch: %+v %v", h, err)
	}
	d, more, err := r.Diff(t.Context(), c1, c2, nil, 1<<20)
	if err != nil || more || !strings.Contains(d, "-one\n+two\n") || strings.Contains(d, "docs/b") {
		t.Errorf("%v %v\n%s", more, err, d)
	}
	if d, _, err := r.Diff(t.Context(), "", c2, []string{"docs"}, 1<<20); err != nil || !strings.Contains(d, "+b\n") || strings.Contains(d, "two") {
		t.Errorf("from nothing: %v\n%s", err, d)
	}
	if d, more, err := r.Diff(t.Context(), "", c2, nil, 20); err != nil || !more || len(d) > 20 {
		t.Errorf("cut: %d bytes, %v, %v", len(d), more, err)
	}
}

func TestMachineSettingsIgnored(t *testing.T) {
	home := t.TempDir()
	hooks := filepath.Join(home, "hooks")
	if err := os.Mkdir(hooks, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, h := range []string{"reference-transaction", "pre-commit", "post-commit"} {
		if err := os.WriteFile(filepath.Join(hooks, h), []byte("#!/bin/sh\ntouch "+home+"/ran\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	config := "[core]\n\tautocrlf = true\n\thooksPath = " + hooks + "\n[commit]\n\tgpgSign = true\n[user]\n\tname = Someone Else\n[init]\n\tdefaultBranch = other\n"
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("GIT_AUTHOR_NAME", "Someone Else")
	t.Setenv("GIT_DIR", "/nowhere")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "core.hooksPath")
	t.Setenv("GIT_CONFIG_VALUE_0", hooks)
	r := open(t)
	c := commit(t, r, "", files("a", "x\r\ny\r\n", ".gitattributes", "* text=auto eol=lf\n"))
	if err := r.SetBranch(t.Context(), "main", c); err != nil {
		t.Fatal(err)
	}
	if got := read(t, r, c, "a"); got != "x\r\ny\r\n" {
		t.Errorf("content changed: %q", got)
	}
	if h, _ := r.History(t.Context(), c, nil, 1); h[0].Author != by.Name {
		t.Errorf("author %q", h[0].Author)
	}
	if _, err := os.Stat(filepath.Join(home, "ran")); err == nil {
		t.Error("a hook ran")
	}
}

func TestParallelCommits(t *testing.T) {
	r := open(t)
	base := commit(t, r, "", files("a", "a"))
	var wg sync.WaitGroup
	commits := make([]string, 20)
	for i := range commits {
		wg.Go(func() {
			c, err := r.Commit(context.Background(), base, files(fmt.Sprintf("f%d", i), "x"), by, "m")
			if err != nil {
				t.Error(err)
				return
			}
			commits[i] = c
			if err := r.SetBranch(context.Background(), fmt.Sprintf("run/r%d", i), c); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for i, c := range commits {
		if got := names(t, r, c); !slices.Contains(got, fmt.Sprintf("f%d", i)) || len(got) != 2 {
			t.Errorf("%d: %v", i, got)
		}
	}
	fsck(t, r)
}

func TestBranches(t *testing.T) {
	r := open(t)
	c := commit(t, r, "", files("a", "a"))
	for _, name := range []string{"main", "run/r1"} {
		if err := r.SetBranch(t.Context(), name, c); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 { // deleting twice is fine
		if err := r.SetBranch(t.Context(), "run/r1", ""); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := r.Branches(t.Context()); err != nil || !reflect.DeepEqual(got, map[string]string{"main": c}) {
		t.Errorf("%v, %v", got, err)
	}
	size, err := r.Size(t.Context())
	if err != nil || size <= 0 {
		t.Errorf("size %d, %v", size, err)
	}
	if err := r.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	if read(t, r, c, "a") != "a" {
		t.Error("lost after Collect")
	}
	if left, _ := filepath.Glob(filepath.Join(r.dir, "tmp-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// slowGit puts a script before git that runs some lines for one command.
func slowGit(t *testing.T, command, lines string) {
	t.Helper()
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	script := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = %s ]; then\n%s\nfi\nexec %s \"$@\"\n", command, lines, real)
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// The time that git may take grows with what it has to store.
func TestLargeCommitHasTime(t *testing.T) {
	r := open(t)
	slowGit(t, "hash-object", "sleep 1")
	before := commandTime
	commandTime = 500 * time.Millisecond
	defer func() { commandTime = before }()
	var many []Change
	for i := range 100 {
		many = append(many, files(fmt.Sprint(i), "x")...)
	}
	for what, cs := range map[string][]Change{"many files": many, "a large file": files("a", strings.Repeat("x", 20<<20))} {
		if _, err := r.Commit(t.Context(), "", cs, by, "m"); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	if _, err := r.Commit(t.Context(), "", files("a", "x"), by, "m"); err == nil {
		t.Error("a small commit has no limit")
	}
}

// A search may be stopped in the middle of a match.
func TestSearchStopped(t *testing.T) {
	r := open(t)
	c := commit(t, r, "", files("a", "x\n"))
	slowGit(t, "grep", `printf 'c:a\0001'; kill -9 $$`)
	if _, _, err := r.Search(t.Context(), c, "x", true, nil, 10); !errors.Is(err, ErrPattern) {
		t.Errorf("got %v", err)
	}
}

func TestUntidy(t *testing.T) {
	untidy := func(r *Repo) bool {
		t.Helper()
		got, err := r.Untidy()
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	r := open(t)
	c := commit(t, r, "", files("a", "a"))
	if err := os.Mkdir(filepath.Join(r.dir, "tmp-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if untidy(r) {
		t.Error("a small repository, with a commit going on")
	}
	old := time.Now().Add(-8 * 24 * time.Hour)
	os.Chtimes(filepath.Join(r.dir, "tmp-1"), old, old)
	if !untidy(r) {
		t.Error("an interrupted commit is overlooked")
	}
	random := make([]byte, looseSize+1)
	rand.NewChaCha8([32]byte{}).Read(random)
	big := commit(t, r, c, []Change{{Path: "big", Content: bytes.NewReader(random)}}) // on no branch
	os.Chtimes(filepath.Join(r.dir, "tmp-1"), time.Now(), time.Now())
	if !untidy(r) {
		t.Error("a large loose file is overlooked")
	}
	os.Chtimes(filepath.Join(r.dir, "tmp-1"), old, old)
	if err := errors.Join(r.SetBranch(t.Context(), "main", c), r.Collect(t.Context())); err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(r.dir, "tmp-*")); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	if _, err := r.Stat(t.Context(), big, "big"); err != nil {
		t.Errorf("dropped too early: %v", err)
	}
	unused, _ := filepath.Glob(filepath.Join(r.dir, "objects", "pack", "*.mtimes"))
	if len(unused) == 0 {
		t.Skip("this version of git keeps unused objects apart")
	}
	if untidy(r) {
		t.Error("it would be packed again and again")
	}
	for _, name := range unused {
		os.Chtimes(name, old, old)
	}
	if !untidy(r) {
		t.Error("unused content is never dropped")
	}
}
