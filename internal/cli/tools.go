package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"slices"
	"strings"

	"specter.dev/specter/internal/control"
	"specter.dev/specter/internal/server"
)

func (c *cli) tools(args []string) error {
	verbs := map[string]func([]string) error{"list": c.toolsList, "test": c.toolsTest, "accept": c.toolsAccept}
	if len(args) == 0 || verbs[args[0]] == nil {
		return usageError("say what to do: list, test or accept")
	}
	return verbs[args[0]](args[1:])
}

func (c *cli) toolStates(server string) (all []control.ToolState, err error) {
	var o struct{ Items []control.ToolState }
	err = c.call("GET", "toolservers/"+server+"/tools", nil, &o)
	return o.Items, err
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func (c *cli) toolsList(args []string) error {
	n, err := c.serverName(args)
	if err != nil {
		return err
	}
	all, err := c.toolStates(n)
	if err != nil {
		return err
	}
	rows := [][]string{{"TOOL", "EFFECT", "STATE", "DESCRIPTION"}}
	changed, seen := false, false
	for _, t := range all {
		state := map[string]string{"Accepted": "accepted", "Changed": "changed", "NotSeen": "not seen"}[t.State]
		changed = changed || t.State == "Changed"
		seen = seen || t.State != "NotSeen"
		text := t.Description
		if text == "" {
			text = t.Waiting
		}
		rows = append(rows, []string{t.Name, t.Effect, state, firstLine(text)})
	}
	if len(all) > 0 {
		c.table(rows)
	}
	switch {
	case changed:
		fmt.Fprintf(c.out, "\nAgents cannot use changed tools. See what changed with `specter tools accept %s --dry-run`.\n", n)
	case !seen:
		fmt.Fprintf(c.out, "No agent has used %s yet. See its tools with `specter tools test %s`.\n", n, n)
	}
	return nil
}

func (c *cli) serverName(args []string) (string, error) {
	rest, err := c.parse(args, "a tool server", 1, 1, nil)
	if err != nil {
		return "", err
	}
	return name(rest[0])
}

func (c *cli) toolsTest(args []string) error {
	n, err := c.serverName(args)
	if err != nil {
		return err
	}
	if err := c.connect(); err != nil {
		return err
	}
	var last server.Progress
	if err := c.client.Stream(context.Background(), c.address("toolservers/"+n+"/test"), func(line json.RawMessage) error {
		last = server.Progress{}
		if err := json.Unmarshal(line, &last); err != nil {
			return err
		}
		if last.Step != "" {
			fmt.Fprintln(c.out, last.Step)
		}
		return nil
	}); err != nil {
		return err
	}
	if last.Tools == nil {
		if last.Error == "" {
			last.Error = "the test ended too early"
		}
		return fmt.Errorf("%s does not work: %s", n, last.Error)
	}
	fmt.Fprintln(c.out)
	rows := [][]string{{"TOOL", "EFFECT", "DESCRIPTION"}}
	for _, t := range last.Tools {
		rows = append(rows, []string{t.Name, t.Effect, firstLine(t.Description)})
	}
	c.table(rows)
	return nil
}

func (c *cli) toolsAccept(args []string) error {
	var dry bool
	rest, err := c.parse(args, "a tool server, and tools unless you mean all", 1, 1000, func(f *flag.FlagSet) { f.BoolVar(&dry, "dry-run", false, "") })
	if err != nil {
		return err
	}
	n, err := name(rest[0])
	if err != nil {
		return err
	}
	all, err := c.toolStates(n)
	if err != nil {
		return err
	}
	wanted := rest[1:]
	for _, w := range wanted {
		if !slices.ContainsFunc(all, func(t control.ToolState) bool { return t.Name == w && t.State == "Changed" }) {
			return fmt.Errorf("the tool %s of %s has not changed", w, n)
		}
	}
	accept := map[string]string{}
	for _, t := range all {
		if t.State != "Changed" || len(wanted) > 0 && !slices.Contains(wanted, t.Name) {
			continue
		}
		accept[t.Name] = t.Hash
		fmt.Fprintf(c.out, "%s\n", t.Name)
		if t.Description != t.Waiting {
			c.change("description", t.Description, t.Waiting)
		}
		was, _ := json.MarshalIndent(t.Schema, "", "  ")
		now, _ := json.MarshalIndent(t.NewSchema, "", "  ")
		if string(was) != string(now) {
			c.change("arguments", string(was), string(now))
		}
	}
	if len(accept) == 0 {
		fmt.Fprintf(c.out, "No tool of %s has changed.\n", n)
		return nil
	}
	var done struct{ Items []string }
	if err := c.call("POST", "toolservers/"+n+"/tools", map[string]any{"tools": accept, "dryRun": dry}, &done); err != nil {
		return err
	}
	if dry {
		fmt.Fprintf(c.out, "Nothing is accepted yet. To do so: specter tools accept %s\n", strings.Join(rest, " "))
		return nil
	}
	fmt.Fprintf(c.out, "Accepted: %s. Tasks that start from now on can use them.\n", strings.Join(done.Items, ", "))
	return nil
}

func (c *cli) change(what, before, after string) {
	for i, text := range []string{before, after} {
		if text == "" || text == "null" {
			text = "(none)"
		}
		fmt.Fprintf(c.out, "  %s %s:\n    %s\n", []string{"old", "new"}[i], what, strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n    "))
	}
}
