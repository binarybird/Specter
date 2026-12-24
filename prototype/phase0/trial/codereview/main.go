// Makes and scores a code review task. Known bugs are planted in copies of real
// Go source, so a program can check what was found.
//
//	go run ./trial/codereview make -src DIR
//	go run ./trial/codereview score RUNS_DIR
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const home = "trial/codereview" // cases go in _cases, which the go command ignores

type Bug struct {
	File, Function, Kind, Was, Now string
	Line                           int
	start, end                     int
}

func main() {
	var err error
	switch {
	case len(os.Args) > 1 && os.Args[1] == "make":
		f := flag.NewFlagSet("make", flag.ExitOnError)
		src := f.String("src", "", "root of a Go module that builds")
		dirs := f.String("dirs", "act,app,lib,meta,net,node", "folders to take files from")
		n := f.Int("cases", 10, "number of cases")
		size := f.Int("size", 200_000, "bytes of source per case")
		bugs := f.Int("bugs", 8, "bugs per case")
		f.Parse(os.Args[2:])
		err = makeCases(*src, strings.Split(*dirs, ","), *n, *size, *bugs)
	case len(os.Args) == 3 && os.Args[1] == "score":
		err = score(os.Args[2])
	default:
		err = fmt.Errorf("usage: codereview make -src DIR | score RUNS_DIR")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func makeCases(src string, dirs []string, n, size, bugs int) error {
	files, total := []string{}, 0
	text := map[string]string{}
	for _, d := range dirs {
		err := filepath.WalkDir(filepath.Join(src, d), func(p string, e os.DirEntry, err error) error {
			if err != nil || e.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			b, err := os.ReadFile(p)
			rel, _ := filepath.Rel(src, p)
			files, text[rel] = append(files, rel), string(b)
			total += len(b)
			return err
		})
		if err != nil {
			return err
		}
	}
	out := filepath.Join(home, "_cases")
	if _, err := os.Stat(out); err == nil {
		return fmt.Errorf("%s already exists; remove it to make new cases", out)
	}
	errs := make([]error, n)
	var wg sync.WaitGroup
	slots := make(chan struct{}, 3)
	for c := range n {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			// Take neighbouring files, starting at evenly spaced points.
			start, at, picked, have := c*total/n, 0, []string{}, 0
			for i := 0; have < size && i < 2*len(files); i++ {
				f := files[i%len(files)]
				if at >= start && len(picked) < len(files) {
					picked = append(picked, f)
					have += len(text[f])
				}
				at += len(text[f])
			}
			errs[c] = makeCase(src, filepath.Join(out, fmt.Sprintf("review-%02d", c+1)), picked, text, bugs, uint64(c+1))
		})
	}
	wg.Wait()
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	var y strings.Builder
	for c := range n {
		fmt.Fprintf(&y, "- name: review-%02d\n  files: _cases/review-%02d/files\n", c+1, c+1)
	}
	return os.WriteFile(filepath.Join(home, "cases.yaml"), []byte(y.String()), 0o644)
}

func makeCase(src, out string, files []string, text map[string]string, want int, seed uint64) error {
	tmp, err := os.MkdirTemp("", "codereview-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.CopyFS(tmp, os.DirFS(src)); err != nil {
		return err
	}
	builds := func(bugs []Bug, f string) bool {
		os.WriteFile(filepath.Join(tmp, f), []byte(apply(text[f], f, bugs)), 0o644)
		cmd := exec.Command("go", "build", "./"+filepath.Dir(f))
		cmd.Dir = tmp
		return cmd.Run() == nil
	}
	all := []Bug{}
	for _, f := range files {
		b, err := candidates(f, text[f])
		if err != nil {
			return err
		}
		all = append(all, b...)
	}
	rng := rand.New(rand.NewPCG(seed, 1))
	rng.Shuffle(len(all), func(i, j int) { all[i], all[j] = all[j], all[i] })
	chosen, kinds, places := []Bug{}, map[string]int{}, map[string]bool{}
	for limit := 2; limit <= want && len(chosen) < want; limit++ {
		for _, b := range all {
			place := b.File + "/" + b.Function
			if len(chosen) == want || kinds[b.Kind] >= limit || places[place] {
				continue
			}
			if !builds(append(append([]Bug{}, chosen...), b), b.File) {
				places[place] = true
				builds(chosen, b.File)
				continue
			}
			chosen = append(chosen, b)
			kinds[b.Kind]++
			places[place] = true
		}
	}
	if len(chosen) < want {
		return fmt.Errorf("%s: only %d of %d bugs could be planted", out, len(chosen), want)
	}
	for _, f := range files {
		p := filepath.Join(out, "files", f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(apply(text[f], f, chosen)), 0o644); err != nil {
			return err
		}
	}
	for i, b := range chosen { // line numbers as they are after planting
		chosen[i].Line = 1 + strings.Count(text[b.File][:b.start], "\n")
		for _, o := range chosen {
			if o.File == b.File && o.start < b.start {
				chosen[i].Line -= strings.Count(o.Was, "\n") - strings.Count(o.Now, "\n")
			}
		}
	}
	sort.Slice(chosen, func(i, j int) bool {
		return chosen[i].File+fmt.Sprintf("%06d", chosen[i].Line) < chosen[j].File+fmt.Sprintf("%06d", chosen[j].Line)
	})
	j, _ := json.MarshalIndent(chosen, "", "  ")
	return os.WriteFile(filepath.Join(out, "known.json"), j, 0o644) // outside files/, so agents never see it
}

func apply(text, file string, bugs []Bug) string {
	mine := []Bug{}
	for _, b := range bugs {
		if b.File == file {
			mine = append(mine, b)
		}
	}
	sort.Slice(mine, func(i, j int) bool { return mine[i].start > mine[j].start })
	for _, b := range mine {
		text = text[:b.start] + b.Now + text[b.end:]
	}
	return text
}

// candidates lists small edits that turn correct code into a bug.
func candidates(file, text string) ([]Bug, error) {
	fs := token.NewFileSet()
	tree, err := parser.ParseFile(fs, file, text, 0)
	if err != nil {
		return nil, err
	}
	out := []Bug{}
	off := func(p token.Pos) int { return fs.Position(p).Offset }
	for _, d := range tree.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil {
			continue
		}
		add := func(kind string, a, b int, now string) {
			out = append(out, Bug{File: file, Function: fn.Name.Name, Kind: kind, Was: text[a:b], Now: now, start: a, end: b})
		}
		// remove deletes whole lines, so that no gap gives the bug away.
		remove := func(kind string, n ast.Node) {
			a, b := off(n.Pos()), off(n.End())
			a = strings.LastIndexByte(text[:a], '\n') + 1
			if strings.TrimSpace(text[a:off(n.Pos())]) != "" || b >= len(text) || text[b] != '\n' {
				return
			}
			add(kind, a, b+1, "")
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.DeferStmt:
				if isUnlock(n.Call) {
					remove("missing unlock", n)
				}
			case *ast.ExprStmt:
				c, ok := n.X.(*ast.CallExpr)
				if !ok {
					break
				}
				if isUnlock(c) {
					remove("missing unlock", n)
				}
				if id, ok := c.Fun.(*ast.Ident); ok && (id.Name == "close" || id.Name == "delete") {
					remove("missing "+id.Name, n)
				}
			case *ast.IfStmt:
				last := len(n.Body.List) - 1
				if last < 0 || n.Else != nil {
					break
				}
				if _, ok := n.Body.List[last].(*ast.ReturnStmt); !ok {
					break
				}
				if last > 0 {
					remove("missing return", n.Body.List[last])
				}
				if x, ok := n.Cond.(*ast.BinaryExpr); ok && x.Op == token.NEQ && fmt.Sprint(x.Y) == "nil" && n.Init == nil {
					remove("ignored error", n)
				}
			case *ast.BinaryExpr:
				a := off(n.OpPos)
				b := a + len(n.Op.String())
				switch {
				case n.Op == token.LAND:
					add("wrong logic", a, b, "||")
				case n.Op == token.LOR:
					add("wrong logic", a, b, "&&")
				case n.Op == token.LSS && isLen(n.Y), n.Op == token.GTR && isLen(n.X) && isZero(n.Y):
					// Other limits could go either way, so nobody could call them wrong.
					add("off by one", a, b, n.Op.String()+"=")
				}
			}
			return true
		})
	}
	return out, nil
}

func isUnlock(c *ast.CallExpr) bool {
	s, ok := c.Fun.(*ast.SelectorExpr)
	return ok && (s.Sel.Name == "Unlock" || s.Sel.Name == "RUnlock")
}

func isLen(e ast.Expr) bool {
	c, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	id, ok := c.Fun.(*ast.Ident)
	return ok && id.Name == "len"
}

func isZero(e ast.Expr) bool {
	l, ok := e.(*ast.BasicLit)
	return ok && l.Value == "0"
}

type finding struct {
	Data struct {
		File, Function, Problem string
		Line                    int
		Confirmed               *bool
	}
}

// matches is generous about lines, because a missing statement has no line.
func (f finding) matches(b Bug) bool {
	d := f.Data.Line - b.Line
	if d < 0 {
		d = -d
	}
	name := f.Data.Function[strings.LastIndexAny(f.Data.Function, ".)")+1:]
	return strings.TrimPrefix(f.Data.File, "/") == b.File && (d <= 10 || (d <= 40 && name == b.Function))
}

func score(runs string) error {
	sums, _ := filepath.Glob(filepath.Join(runs, "*", "*", "summary.json"))
	if len(sums) == 0 {
		return fmt.Errorf("no finished runs under %s", runs)
	}
	type total struct{ runs, failed, planted, found, findings, repeats, other, rejected, tokens, cached, seconds int }
	all := map[string]*total{}
	for _, p := range sums {
		var s struct {
			Mode, Case, Status string
			Seconds            float64
			Usage              struct{ Input, CacheWrite, CacheRead, Output int }
		}
		var recs map[string][]finding
		var known []Bug
		dir := filepath.Dir(p)
		for f, v := range map[string]any{p: &s, filepath.Join(dir, "records.json"): &recs} {
			if err := readJSON(f, v); err != nil {
				return err
			}
		}
		if err := readJSON(filepath.Join(home, "_cases", s.Case, "known.json"), &known); err != nil {
			return err
		}
		t := all[s.Mode]
		if t == nil {
			t = &total{}
			all[s.Mode] = t
		}
		t.runs++
		if s.Status != "Succeeded" {
			t.failed++
		}
		t.planted += len(known)
		t.tokens += s.Usage.Input + s.Usage.CacheWrite + s.Usage.Output
		t.cached += s.Usage.CacheRead
		t.seconds += int(s.Seconds)
		hits := make([]int, len(known))
		fmt.Printf("\n%s, %s\n", s.Case, s.Mode)
		for _, f := range recs["bugs"] {
			if f.Data.Confirmed != nil && !*f.Data.Confirmed {
				t.rejected++
				continue
			}
			t.findings++
			hit := false
			for i, b := range known {
				if f.matches(b) {
					hit = true
					if hits[i]++; hits[i] == 1 {
						t.found++
						fmt.Printf("  %-15s %s:%d  %.110q\n", b.Kind, b.File, b.Line, f.Data.Problem)
					} else {
						t.repeats++
					}
					break
				}
			}
			if !hit {
				t.other++
			}
		}
		for i, b := range known {
			if hits[i] == 0 {
				fmt.Printf("  %-15s %s:%d  MISSED\n", b.Kind, b.File, b.Line)
			}
		}
	}
	fmt.Printf("\n%-11s %4s %6s %8s %6s %9s %8s %6s %9s %10s %11s %8s\n", "", "runs", "failed", "planted", "found", "findings", "repeats", "other", "rejected", "tokens", "cached", "minutes")
	names := []string{}
	for m := range all {
		names = append(names, m)
	}
	sort.Strings(names)
	for _, m := range names {
		t := all[m]
		fmt.Printf("%-11s %4d %6d %8d %6d %9d %8d %6d %9d %10d %11d %8.1f\n", m, t.runs, t.failed, t.planted, t.found, t.findings, t.repeats, t.other, t.rejected, t.tokens, t.cached, float64(t.seconds)/60)
	}
	return nil
}

func readJSON(p string, v any) error {
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}
