// Phase 0 of Specter: a throwaway program that runs one team from a Specter
// spec, and one agent given the same job, so that the two can be compared.
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const usage = `usage:
  phase0 check SPEC                      read a spec and show what would run
  phase0 run   [flags] SPEC              run the team, the single agent, or both
  phase0 sheet [flags] RUNS_DIR          make a blind scoring sheet
  phase0 score SHEET_DIR                 total a filled-in sheet
  phase0 serve [-addr ADDR] DIR          serve a folder as a website, for trials
`

type list []string

func (l *list) String() string     { return strings.Join(*l, ",") }
func (l *list) Set(v string) error { *l = append(*l, v); return nil }

type testCase struct {
	Name       string
	Input      string
	Parameters map[string]string
	Files      string // folder to load into the workspace, relative to the cases file
}

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	var err error
	switch args := os.Args[2:]; os.Args[1] {
	case "check":
		err = check(args)
	case "run":
		err = run(ctx, args)
	case "sheet":
		f := flag.NewFlagSet("sheet", flag.ExitOnError)
		col := f.String("collection", "", "collection whose records are the findings")
		out := f.String("o", "sheet", "folder to write")
		var skip list
		f.Var(&skip, "skip", "leave out records with field=value (repeatable)")
		f.Parse(args)
		if f.NArg() != 1 || *col == "" {
			err = fmt.Errorf("sheet needs -collection and a runs folder")
		} else {
			err = makeSheet(f.Arg(0), *col, skip, *out)
		}
	case "score":
		if len(args) != 1 {
			err = fmt.Errorf("score needs a sheet folder")
			break
		}
		var res map[string]*tally
		if res, err = scoreSheet(args[0]); err == nil {
			printScore(res)
		}
	case "serve":
		f := flag.NewFlagSet("serve", flag.ExitOnError)
		addr := f.String("addr", "127.0.0.1:8099", "address")
		f.Parse(args)
		fmt.Println("serving", f.Arg(0), "on http://"+*addr)
		err = http.ListenAndServe(*addr, http.FileServer(http.Dir(f.Arg(0))))
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func check(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("check needs a spec file")
	}
	s, err := loadSpec(args[0])
	if err != nil {
		return err
	}
	describe(s)
	return nil
}

func describe(s *Spec) {
	t := s.Teams[s.Run.TeamRef]
	fmt.Printf("team %s, budget %d tokens per run\n", s.Run.TeamRef, s.budget().Tokens)
	for _, p := range t.Plan {
		fmt.Printf("  %-18s %-12s after %v\n", p.Name, p.Assignee, p.DependsOn)
	}
	if t.Entrypoint != "" {
		fmt.Printf("  %-18s %-12s last\n", rootTask, t.Entrypoint)
	}
	solo := s.single(Workspace{}, "")
	fmt.Printf("single agent: %s at effort %q, with tools from %v\n", solo.model, solo.effort, sortedKeys(solo.servers))
	for _, n := range s.Notes {
		fmt.Println("note:", n)
	}
}

func run(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("run", flag.ExitOnError)
	mode := f.String("mode", "both", "team, team-nolog (the team without its work log), single, both (team and single) or all")
	out := f.String("o", "runs", "folder for results")
	cases := f.String("cases", "", "YAML list of {name, input, parameters}; default is the TeamRun")
	maxTokens := f.Int64("max-tokens", 2_000_000, "stop everything after this many tokens, not counting cached input")
	maxCached := f.Int64("max-cached-tokens", 20_000_000, "stop everything after this many cached input tokens; 0 for no limit")
	local := f.String("local", "", "run tool servers with this command instead of a container")
	endpoint := f.String("endpoint", "", "YAML file with a ModelEndpoint to use for every role instead of the spec's")
	keyEnv := f.String("key-env", "", "name of the environment variable that holds the endpoint's key")
	effort := f.String("effort", "", "effort to use for every role instead of the spec's")
	var o Options
	f.Var((*list)(&o.dockerArgs), "docker-arg", "extra argument for docker run (repeatable)")
	f.Var((*list)(&o.allow), "allow", "extra host:port that tools may be pointed at (repeatable)")
	f.Parse(args)
	if f.NArg() != 1 {
		return fmt.Errorf("run needs a spec file")
	}
	o.local = strings.Fields(*local)
	s, err := loadSpec(f.Arg(0))
	if err != nil {
		return err
	}
	if *endpoint != "" {
		if err := s.useEndpoint(*endpoint); err != nil {
			return err
		}
	}
	if *effort != "" {
		s.useEffort(*effort)
	}
	modes := map[string][]string{"team": {"team"}, "single": {"single"}, "both": {"team", "single"}, "team-nolog": {"team-nolog"}, "all": {"team", "team-nolog", "single"}}[*mode]
	if modes == nil {
		return fmt.Errorf("unknown -mode %q", *mode)
	}
	list := []testCase{{Name: s.RunName}}
	if *cases != "" {
		b, err := os.ReadFile(*cases)
		if err != nil {
			return err
		}
		list = nil
		if err := yaml.Unmarshal(b, &list); err != nil {
			return err
		}
	}
	describe(s)
	meter := &meter{max: *maxTokens, maxCached: *maxCached}
	url, err := s.url()
	if err != nil {
		return err
	}
	model, err := newModel(url, *keyEnv)
	if err != nil {
		return err
	}
	names := map[string]bool{}
	for i, c := range list {
		if c.Name == "" || !filepath.IsLocal(c.Name) || strings.ContainsAny(c.Name, `/\`) || names[c.Name] {
			return fmt.Errorf("case %d needs a simple, unique name", i+1)
		}
		names[c.Name] = true
	}
	root := filepath.Join(*out, time.Now().Format("20060102-150405"))
	for i, c := range list {
		order := modes
		if n := i % len(modes); n > 0 { // take turns at going first
			order = append(append([]string{}, modes[n:]...), modes[:n]...)
		}
		for _, m := range order {
			fmt.Printf("\n== %s: %s\n", c.Name, m)
			r := &Runner{spec: s, opts: o, model: model, dir: filepath.Join(root, c.Name, m), meter: meter}
			if c.Files != "" {
				r.files = filepath.Join(filepath.Dir(*cases), c.Files)
			}
			sum, err := r.execute(ctx, m, c.Name, c.Input, c.Parameters)
			if err != nil {
				return err
			}
			u := sum.Usage
			fmt.Printf("%s: %s in %.0fs, %d calls, %d tokens + %d cached\n", m, sum.Status, sum.Seconds, u.Calls, u.Tokens(), u.CacheRead)
			if err := meter.check(); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
	fmt.Println("\nresults are in", root)
	return nil
}
