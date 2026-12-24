package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type result struct {
	blocks []anthropic.ToolResultBlockParamContentUnion
	text   string // for the log
	err    bool
	done   bool // the task was completed
}

func say(format string, a ...any) result {
	t := fmt.Sprintf(format, a...)
	return result{text: t, blocks: []anthropic.ToolResultBlockParamContentUnion{{OfText: &anthropic.TextBlockParam{Text: t}}}}
}

func fail(err error) result { r := say("%v", err); r.err = true; return r }

type tool struct {
	def anthropic.ToolParam
	run func(ctx context.Context, input json.RawMessage) result
}

type toolbox struct {
	tools    map[string]tool
	sessions []*mcp.ClientSession
}

func (b *toolbox) close() {
	for _, s := range b.sessions {
		s.Close()
	}
}

// params is sorted, so that the request prefix is identical on every turn.
func (b *toolbox) params() []anthropic.ToolUnionParam {
	names := make([]string, 0, len(b.tools))
	for n := range b.tools {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]anthropic.ToolUnionParam, len(names))
	for i, n := range names {
		d := b.tools[n].def
		out[i] = anthropic.ToolUnionParam{OfTool: &d}
	}
	return out
}

func schemaParam(s map[string]any) anthropic.ToolInputSchemaParam {
	p := anthropic.ToolInputSchemaParam{Properties: s["properties"], ExtraFields: map[string]any{}}
	if p.Properties == nil {
		p.Properties = map[string]any{}
	}
	for k, v := range s {
		switch k {
		case "type", "properties":
		case "required":
			for _, r := range toSlice(v) {
				p.Required = append(p.Required, fmt.Sprint(r))
			}
		default:
			p.ExtraFields[k] = v
		}
	}
	return p
}

func toSlice(v any) []any { s, _ := v.([]any); return s }

func (b *toolbox) add(name, desc string, props map[string]any, required []string, run func(json.RawMessage) result) {
	b.tools[name] = tool{
		def: anthropic.ToolParam{Name: name, Description: anthropic.String(desc),
			InputSchema: anthropic.ToolInputSchemaParam{Properties: props, Required: required}},
		run: func(_ context.Context, in json.RawMessage) result { return run(in) },
	}
}

var str = map[string]any{"type": "string"}

func (b *toolbox) addBuiltins(r *Runner, a Access, author, task string, complete func(string)) {
	names := []string{}
	for n := range r.store.cols {
		names = append(names, n)
	}
	sort.Strings(names)
	colProp := map[string]any{"type": "string", "enum": names}
	rec := map[string]any{"type": "object", "description": "Fields as described by the collection's schema."}

	decode := func(in json.RawMessage, v any) *result {
		if err := json.Unmarshal(in, v); err != nil {
			f := fail(fmt.Errorf("the arguments are not valid: %w", err))
			return &f
		}
		return nil
	}
	if len(names) > 0 {
		if a.Collections == "append" || a.Collections == "write" {
			b.add("workspace_append", "Add one record to a shared collection.", map[string]any{"collection": colProp, "record": rec}, []string{"collection", "record"}, func(in json.RawMessage) result {
				var v struct {
					Collection string
					Record     map[string]any
				}
				if f := decode(in, &v); f != nil {
					return *f
				}
				id, err := r.store.add(v.Collection, author, task, a.Collections == "write", v.Record)
				if err != nil {
					return fail(err)
				}
				return say("Added %s.", id)
			})
		}
		if a.Collections != "" && a.Collections != "none" {
			b.add("workspace_query", "Read every record in a shared collection.", map[string]any{"collection": colProp}, []string{"collection"}, func(in json.RawMessage) result {
				var v struct{ Collection string }
				if f := decode(in, &v); f != nil {
					return *f
				}
				t, err := r.store.query(v.Collection)
				if err != nil {
					return fail(err)
				}
				return say("%s", t)
			})
		}
		if a.Collections == "write" {
			b.add("workspace_record_update", "Change some fields of a record.", map[string]any{"collection": colProp, "id": str, "changes": rec}, []string{"collection", "id", "changes"}, func(in json.RawMessage) result {
				var v struct {
					Collection, ID string
					Changes        map[string]any
				}
				if f := decode(in, &v); f != nil {
					return *f
				}
				if err := r.store.update(v.Collection, v.ID, v.Changes); err != nil {
					return fail(err)
				}
				return say("Updated %s.", v.ID)
			})
		}
	}
	if a.Files != "" && a.Files != "none" {
		b.add("workspace_list", "List the shared files and their sizes.", map[string]any{}, nil, func(json.RawMessage) result {
			return say("%s", r.store.list())
		})
		b.add("workspace_search", "Search every shared file, line by line, for a regular expression (Go syntax).", map[string]any{"pattern": str}, []string{"pattern"}, func(in json.RawMessage) result {
			var v struct{ Pattern string }
			if f := decode(in, &v); f != nil {
				return *f
			}
			t, err := r.store.search(v.Pattern)
			if err != nil {
				return fail(err)
			}
			return say("%s", t)
		})
		num := map[string]any{"type": "integer"}
		b.add("workspace_read", "Read a shared text file, with line numbers. Returns at most 1500 lines; use from and to for part of a file.", map[string]any{"path": str, "from": num, "to": num}, []string{"path"}, func(in json.RawMessage) result {
			var v struct {
				Path     string
				From, To int
			}
			if f := decode(in, &v); f != nil {
				return *f
			}
			t, err := r.store.read(v.Path)
			if err != nil {
				return fail(err)
			}
			lines := strings.Split(strings.TrimSuffix(t, "\n"), "\n")
			from := min(max(v.From, 1), len(lines))
			to := len(lines)
			if v.To > 0 {
				to = min(max(v.To, from), to)
			}
			to = min(to, from+1499)
			var out strings.Builder
			for i := from; i <= to; i++ {
				fmt.Fprintf(&out, "%d\t%s\n", i, lines[i-1])
			}
			if to < len(lines) {
				fmt.Fprintf(&out, "[the file has %d lines]", len(lines))
			}
			return say("%s", out.String())
		})
		if a.Files != "read" {
			b.add("workspace_write", "Create or replace a shared text file.", map[string]any{"path": str, "text": str}, []string{"path", "text"}, func(in json.RawMessage) result {
				var v struct{ Path, Text string }
				if f := decode(in, &v); f != nil {
					return *f
				}
				if err := r.store.write(v.Path, v.Text); err != nil {
					return fail(err)
				}
				return say("Saved %s.", v.Path)
			})
		}
	}
	if a.WorkLog != "" && a.WorkLog != "none" {
		b.add("work_list", "Read the shared work log: what is claimed or done, and by whom.", map[string]any{}, nil, func(json.RawMessage) result {
			return say("%s", r.store.workList())
		})
	}
	if a.WorkLog == "claim" {
		items := map[string]any{"type": "array", "items": str}
		b.add("work_claim", "Claim items in the shared work log before you work on them, so that nobody repeats them. Name items exactly, for example by path. The answer says which are yours, and which others already hold or have done.", map[string]any{"items": items}, []string{"items"}, func(in json.RawMessage) result {
			var v struct{ Items []string }
			if f := decode(in, &v); f != nil {
				return *f
			}
			return say("%s", r.store.claim(author, task, v.Items))
		})
		settle := func(in json.RawMessage, done bool) result {
			var v struct {
				Items  []string
				Result string
			}
			if f := decode(in, &v); f != nil {
				return *f
			}
			var errs error
			for _, k := range v.Items {
				errs = errors.Join(errs, r.store.settle(task, k, v.Result, done))
			}
			if errs != nil {
				return fail(errs)
			}
			return say("Recorded.")
		}
		b.add("work_done", "Mark items you claimed as done, with a short result.", map[string]any{"items": items, "result": str}, []string{"items", "result"}, func(in json.RawMessage) result { return settle(in, true) })
		b.add("work_release", "Give up items you claimed but will not do.", map[string]any{"items": items}, []string{"items"}, func(in json.RawMessage) result { return settle(in, false) })
	}
	b.add("task_complete", "Finish your task. Call this once, when all your work is saved.", map[string]any{"result": map[string]any{"type": "string", "description": "A short summary for whoever uses your work next."}}, []string{"result"}, func(in json.RawMessage) result {
		var v struct{ Result string }
		if f := decode(in, &v); f != nil {
			return *f
		}
		complete(v.Result)
		res := say("Task completed.")
		res.done = true
		return res
	})
}

// connect starts a local tool server and adds its allowed tools as server__tool.
func (b *toolbox) connect(ctx context.Context, r *Runner, name string, allow []string) error {
	sv := r.spec.Servers[name].Local
	prof := r.spec.Profiles[sv.ProfileRef]
	cmd, cleanup, err := r.opts.command(ctx, sv.Command, sv.Args, sv.Artifacts, prof)
	if err != nil {
		return err
	}
	context.AfterFunc(ctx, cleanup)
	log, err := os.OpenFile(r.path("tool-servers.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer log.Close() // the child keeps its own copy
	cmd.Stderr = log
	cmd.Env = toolEnv()
	client := mcp.NewClient(&mcp.Implementation{Name: "specter-phase0", Version: "0"}, nil)
	startCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	sess, err := client.Connect(startCtx, &mcp.CommandTransport{Command: cmd, MaxLineLength: -1}, nil)
	if err != nil {
		return fmt.Errorf("tool server %s did not start (see tool-servers.log): %w", name, err)
	}
	b.sessions = append(b.sessions, sess)
	ok := map[string]bool{}
	for _, a := range allow {
		ok[a] = true
	}
	found := 0
	for t, err := range sess.Tools(startCtx, nil) {
		if err != nil {
			return err
		}
		if !ok[t.Name] && !ok["*"] {
			continue
		}
		found++
		schema, _ := t.InputSchema.(map[string]any)
		remote := t.Name
		b.tools[name+"__"+t.Name] = tool{
			def: anthropic.ToolParam{Name: name + "__" + t.Name, Description: anthropic.String(t.Description), InputSchema: schemaParam(schema)},
			run: func(ctx context.Context, in json.RawMessage) result { return r.callMCP(ctx, sess, prof, remote, in) },
		}
	}
	if !ok["*"] && found != len(ok) {
		return fmt.Errorf("tool server %s offers only %d of the %d allowed tools", name, found, len(ok))
	}
	return nil
}

func (r *Runner) callMCP(ctx context.Context, sess *mcp.ClientSession, prof Profile, name string, in json.RawMessage) result {
	var args map[string]any
	if err := json.Unmarshal(in, &args); err != nil {
		return fail(fmt.Errorf("the arguments are not valid: %w", err))
	}
	if err := checkHosts(args, prof, r.opts.allow); err != nil {
		return fail(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	res, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return fail(fmt.Errorf("the tool call failed, and its effect is unknown: %w", err))
	}
	out := result{err: res.IsError}
	addText := func(t string) {
		if len(t) > 64<<10 {
			t = t[:48<<10] + "\n[... shortened ...]\n" + t[len(t)-16<<10:]
			t = strings.ToValidUTF8(t, "")
		}
		if t == "" {
			return
		}
		out.text += t + "\n"
		out.blocks = append(out.blocks, anthropic.ToolResultBlockParamContentUnion{OfText: &anthropic.TextBlockParam{Text: t}})
	}
	for _, c := range res.Content {
		switch c := c.(type) {
		case *mcp.TextContent:
			addText(c.Text)
		case *mcp.ImageContent:
			id, err := r.store.artifact(c.MIMEType, c.Data)
			if err != nil {
				return fail(err)
			}
			addText("Image saved as artifact " + id + ".")
			out.blocks = append(out.blocks, anthropic.ToolResultBlockParamContentUnion{OfImage: &anthropic.ImageBlockParam{
				Source: anthropic.ImageBlockParamSourceUnion{OfBase64: &anthropic.Base64ImageSourceParam{
					Data: base64.StdEncoding.EncodeToString(c.Data), MediaType: anthropic.Base64ImageSourceMediaType(c.MIMEType)}}}})
		default:
			addText(fmt.Sprintf("[%T is not supported]", c))
		}
	}
	if len(out.blocks) == 0 {
		addText("Done.")
	}
	return out
}

// checkHosts refuses web addresses outside the profile's network rules. It does
// not see where links or redirects lead, so it is a guard rail and not a barrier.
func checkHosts(v any, p Profile, extra []string) error {
	switch v := v.(type) {
	case map[string]any:
		for _, x := range v {
			if err := checkHosts(x, p, extra); err != nil {
				return err
			}
		}
	case []any:
		for _, x := range v {
			if err := checkHosts(x, p, extra); err != nil {
				return err
			}
		}
	case string:
		u, err := url.Parse(strings.TrimSpace(v))
		if err != nil || u.Scheme == "" {
			return nil
		}
		if u.Scheme == "file" || u.Scheme == "data" || u.Scheme == "javascript" {
			return fmt.Errorf("NetworkDenied: %s addresses are not allowed", u.Scheme)
		}
		if u.Host == "" || p.Network.Default == "allow" {
			return nil
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"https": "443", "http": "80", "wss": "443", "ws": "80"}[u.Scheme]
		}
		at := net.JoinHostPort(u.Hostname(), port)
		for _, a := range p.Network.Allow {
			if strings.EqualFold(at, net.JoinHostPort(a.Host, strconv.Itoa(a.Port))) {
				return nil
			}
		}
		for _, a := range extra {
			if strings.EqualFold(at, a) {
				return nil
			}
		}
		return fmt.Errorf("NetworkDenied: %s is not in network.allow", at)
	}
	return nil
}

// toolEnv keeps API keys and everything else private away from tool servers.
func toolEnv() []string {
	env := []string{}
	for _, n := range []string{"PATH", "HOME", "TMPDIR", "LANG", "XDG_RUNTIME_DIR", "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_CONFIG", "PHASE0_FAKE_SERVER"} {
		if v, ok := os.LookupEnv(n); ok {
			env = append(env, n+"="+v)
		}
	}
	return env
}

// Options says how to start local tool servers.
type Options struct {
	local      []string // run this instead of a container
	dockerArgs []string
	allow      []string
}

func (o Options) command(ctx context.Context, command, args []string, artifacts string, p Profile) (*exec.Cmd, func(), error) {
	args = append([]string{}, args...)
	if len(o.local) > 0 {
		dir, err := os.MkdirTemp("", "specter-tool-")
		if err != nil {
			return nil, nil, err
		}
		for i := range args {
			if artifacts != "" && args[i] == artifacts {
				args[i] = dir
			}
		}
		full := append(append([]string{}, o.local...), args...)
		cmd := exec.CommandContext(ctx, full[0], full[1:]...)
		cmd.Dir = dir
		return cmd, func() { os.RemoveAll(dir) }, nil
	}
	d := []string{"run", "-i", "--rm", "--init", "--cap-drop=ALL", "--security-opt=no-new-privileges"}
	opt := func(flag, v string) {
		if v != "" && v != "0" {
			d = append(d, flag+"="+v)
		}
	}
	opt("--cpus", p.Resources.CPU)
	opt("--memory", dockerSize(p.Resources.Memory))
	opt("--shm-size", dockerSize(p.Resources.Shm))
	opt("--pids-limit", strconv.Itoa(p.Resources.Pids))
	if artifacts != "" {
		d = append(d, "--tmpfs="+artifacts+":mode=1777")
	}
	d = append(d, o.dockerArgs...)
	if len(command) > 0 {
		d = append(d, "--entrypoint="+command[0])
		args = append(append([]string{}, command[1:]...), args...)
	}
	d = append(append(d, p.Image), args...)
	return exec.CommandContext(ctx, "docker", d...), func() {}, nil
}

func dockerSize(s string) string { return strings.ToLower(strings.TrimSuffix(s, "i")) }
