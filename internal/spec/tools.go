package spec

import (
	"encoding/json"
	"fmt"
	"math"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"specter/internal/toolrule"
	"strconv"
	"strings"
	"time"
)

// SandboxProfile describes the sandboxes that local tool servers run in.
type SandboxProfile struct {
	Driver    string            `json:"driver"`
	Image     string            `json:"image"`
	Resources Resources         `json:"resources"`
	Network   Network           `json:"network"`
	Limits    SandboxLimits     `json:"limits"`
	Env       map[string]string `json:"env,omitempty"`
}

type Resources struct {
	CPU    CPU   `json:"cpu"`
	Memory Size  `json:"memory"`
	Disk   Size  `json:"disk"` // of each writable folder; all of them count as memory
	Pids   int64 `json:"pids"`
	Shm    Size  `json:"shm,omitempty"`
}

type Network struct {
	Default string        `json:"default"` // deny or allow
	Allow   []Destination `json:"allow,omitempty"`
}

type Destination struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

type SandboxLimits struct {
	CommandTimeout Later    `json:"commandTimeout,omitempty"`
	IdleStop       Duration `json:"idleStop"`
}

// CPU counts thousandths of a processor. It is written as 2, 0.5 or 500m.
type CPU int64

func (c CPU) String() string {
	if c%1000 == 0 {
		return strconv.FormatInt(int64(c/1000), 10)
	}
	return strconv.FormatInt(int64(c), 10) + "m"
}

func (c CPU) MarshalJSON() ([]byte, error) { return json.Marshal(c.String()) }

func (c *CPU) UnmarshalJSON(b []byte) error {
	text := string(b)
	if b[0] == '"' {
		if err := json.Unmarshal(b, &text); err != nil {
			return err
		}
	}
	number, unit := text, 1000.0
	if n, ok := strings.CutSuffix(text, "m"); ok {
		number, unit = n, 1
	}
	n, err := strconv.ParseFloat(number, 64)
	if n *= unit; err != nil || !(n >= 1 && n <= 1e6) || n != math.Trunc(n) {
		return fmt.Errorf("%q is not a number of processors such as 2 or 500m", text)
	}
	*c = CPU(n)
	return nil
}

// ToolServer is an MCP server that Specter calls, or runs in a sandbox.
type ToolServer struct {
	Remote         *RemoteServer `json:"remote,omitempty"`
	Local          *LocalServer  `json:"local,omitempty"`
	Tools          []ServerTool  `json:"tools,omitempty"`
	ParallelCalls  Later         `json:"parallelCalls,omitempty"`
	StartTimeout   Duration      `json:"startTimeout"`
	PinDefinitions *bool         `json:"pinDefinitions,omitempty"`
}

type RemoteServer struct {
	URL  string      `json:"url"`
	Auth *ServerAuth `json:"auth,omitempty"`
}

// ServerAuth has a bearer token, or headers.
type ServerAuth struct {
	SecretRef *SecretRef     `json:"secretRef,omitempty"`
	Headers   []SecretHeader `json:"headers,omitempty"`
}

type SecretHeader struct {
	Name      string    `json:"name"`
	SecretRef SecretRef `json:"secretRef"`
}

type LocalServer struct {
	ProfileRef string          `json:"profileRef"`
	Command    []string        `json:"command,omitempty"`
	Args       []string        `json:"args,omitempty"`
	Protocol   string          `json:"protocol"`
	Port       Later           `json:"port,omitempty"`
	Scope      string          `json:"scope"`
	Secrets    []ExposedSecret `json:"secrets,omitempty"`
	Checkout   Later           `json:"checkout,omitempty"`
	Artifacts  string          `json:"artifacts,omitempty"`
}

type ExposedSecret struct {
	SecretRef SecretRef `json:"secretRef"`
	ExposeAs  ExposeAs  `json:"exposeAs"`
}

// ExposeAs has exactly one of its fields.
type ExposeAs struct {
	File string `json:"file,omitempty"`
	Env  string `json:"env,omitempty"`
}

type ServerTool struct {
	Name        string   `json:"name"`
	Effect      string   `json:"effect,omitempty"`      // read or write
	OnUncertain string   `json:"onUncertain,omitempty"` // retry or report
	Timeout     Duration `json:"timeout,omitempty"`
}

// UseTools lets a role call tools of a server. "*" stands for all.
type UseTools struct {
	ServerRef string   `json:"serverRef"`
	Allow     []string `json:"allow"`
}

// Tool describes one of the server's tools, listed or not.
func (s *ToolServer) Tool(name string) ServerTool {
	t := ServerTool{Name: name}
	if i := slices.IndexFunc(s.Tools, func(t ServerTool) bool { return t.Name == name }); i >= 0 {
		t = s.Tools[i]
	}
	if t.Effect == "" {
		t.Effect = "write"
	}
	if t.OnUncertain == "" {
		t.OnUncertain = map[string]string{"read": "retry", "write": "report"}[t.Effect]
	}
	if t.Timeout == 0 {
		t.Timeout = Duration(2 * time.Minute)
	}
	return t
}

// Pinned reports whether a changed tool is held back until it is accepted.
func (s *ToolServer) Pinned() bool { return s.PinDefinitions == nil || *s.PinDefinitions }

// SendsOut reports whether calls may carry data out of Specter.
func (s *ToolServer) SendsOut(p *SandboxProfile) bool {
	return s.Remote != nil || p != nil && (p.Network.Default == "allow" || len(p.Network.Allow) > 0)
}

// maxToolName is the longest name that providers accept.
const maxToolName = 64

// ToolName is what a model calls a server's tool.
func ToolName(server, tool string) string { return server + "__" + tool }

// SecretUse is a place in an object's spec that names a secret's key.
type SecretUse struct {
	Field string
	Ref   SecretRef
}

// SecretUses lists where an object uses secrets.
func (o *Object) SecretUses() []SecretUse { return SecretUses(o.Spec) }

func SecretUses(s any) (all []SecretUse) {
	add := func(field string, r *SecretRef) {
		if r != nil {
			all = append(all, SecretUse{field, *r})
		}
	}
	switch s := s.(type) {
	case *ModelEndpoint:
		if s.Auth != nil {
			add("spec.auth.secretRef", s.Auth.SecretRef)
		}
	case *ToolServer:
		if s.Remote != nil && s.Remote.Auth != nil {
			add("spec.remote.auth.secretRef", s.Remote.Auth.SecretRef)
			for i := range s.Remote.Auth.Headers {
				add(fmt.Sprintf("spec.remote.auth.headers[%d].secretRef", i), &s.Remote.Auth.Headers[i].SecretRef)
			}
		}
		if s.Local != nil {
			for i := range s.Local.Secrets {
				add(fmt.Sprintf("spec.local.secrets[%d].secretRef", i), &s.Local.Secrets[i].SecretRef)
			}
		}
	}
	return all
}

var (
	validImage  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]{0,511}$`)
	validHost   = regexp.MustCompile(`^([a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?\.)*[a-z0-9_]([a-z0-9_-]{0,61}[a-z0-9_])?$`)
	validEnv    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	validHeader = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
	validTool   = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
)

func (v *validator) profile(p *SandboxProfile) {
	switch p.Driver {
	case "container":
	case "microvm":
		v.add("spec.driver", "NotYetSupported", "only container is supported")
	default:
		v.add("spec.driver", "InvalidValue", "must be container")
	}
	if v.required("spec.image", p.Image) && !validImage.MatchString(p.Image) {
		v.add("spec.image", "InvalidValue", "%q is not the name of an image", p.Image)
	}
	r := p.Resources
	for _, l := range []struct {
		name string
		set  int64
	}{{"cpu", int64(r.CPU)}, {"memory", int64(r.Memory)}, {"disk", int64(r.Disk)}, {"pids", r.Pids}} {
		if l.set <= 0 {
			v.add("spec.resources."+l.name, "Required", "must be set, and above 0")
		}
	}
	const why = "must not exceed memory, because files are kept in memory for now"
	if r.Memory > 0 && r.Disk > r.Memory {
		v.add("spec.resources.disk", "InvalidValue", why)
	}
	if r.Memory > 0 && r.Shm > r.Memory {
		v.add("spec.resources.shm", "InvalidValue", "must not exceed memory, which it is part of")
	}
	if d := p.Network.Default; d != "deny" && d != "allow" {
		v.add("spec.network.default", "InvalidValue", "must be deny or allow")
	}
	for i, d := range p.Network.Allow {
		at := fmt.Sprintf("spec.network.allow[%d].", i)
		if _, err := netip.ParseAddr(d.Host); err != nil && !validHost.MatchString(d.Host) {
			v.add(at+"host", "InvalidValue", "must be one host in lower case, such as www.example.com, or an IP address")
		}
		if d.Port < 1 || d.Port > 65535 {
			v.add(at+"port", "InvalidValue", "must be from 1 to 65535")
		}
	}
	for _, name := range sortedKeys(p.Env) {
		v.env("spec.env."+name, name)
	}
}

// env checks a variable that a sandbox is given.
func (v *validator) env(field, name string) {
	switch upper := strings.ToUpper(name); {
	case !validEnv.MatchString(name):
		v.add(field, "InvalidValue", "%q is not the name of an environment variable", name)
	case slices.Contains([]string{"HOME", "PATH", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"}, upper):
		v.add(field, "InvalidValue", "%s is set by Specter or the image", name)
	}
}

func (v *validator) toolServer(s *ToolServer) {
	switch {
	case (s.Remote == nil) == (s.Local == nil):
		v.add("spec", "InvalidValue", "set either remote or local")
	case s.Remote != nil:
		v.remote(s.Remote)
	default:
		v.local(s.Local)
	}
	seen := map[string]bool{}
	for i, t := range s.Tools {
		at := fmt.Sprintf("spec.tools[%d].", i)
		if v.required(at+"name", t.Name) && seen[t.Name] {
			v.add(at+"name", "DuplicateName", "the tool %s is listed twice", t.Name)
		}
		seen[t.Name] = true
		if t.Effect != "" && t.Effect != "read" && t.Effect != "write" {
			v.add(at+"effect", "InvalidValue", "must be read or write")
		}
		switch t.OnUncertain {
		case "", "retry", "report":
		case "operator":
			v.add(at+"onUncertain", "NotYetSupported", "only retry and report are supported in this version")
		default:
			v.add(at+"onUncertain", "InvalidValue", "must be retry or report")
		}
	}
	for _, u := range SecretUses(s) {
		v.secretUse(u.Field, u.Ref)
	}
}

func (v *validator) remote(r *RemoteServer) {
	if v.required("spec.remote.url", r.URL) {
		v.address("spec.remote.url", r.URL, true) // what an agent sends is private, too
	}
	if r.Auth == nil {
		return
	}
	if (r.Auth.SecretRef == nil) == (len(r.Auth.Headers) == 0) {
		v.add("spec.remote.auth", "InvalidValue", "set either secretRef or headers")
	}
	seen := map[string]bool{}
	for i, h := range r.Auth.Headers {
		at := fmt.Sprintf("spec.remote.auth.headers[%d].name", i)
		name := strings.ToLower(h.Name)
		switch {
		case !validHeader.MatchString(h.Name):
			v.add(at, "InvalidValue", "%q is not the name of a header", h.Name)
		case strings.HasPrefix(name, "mcp-") || slices.Contains([]string{"host", "content-length", "content-type", "accept", "connection", "transfer-encoding", "upgrade", "te", "trailer", "last-event-id"}, name):
			v.add(at, "InvalidValue", "%s is set by Specter", h.Name)
		case seen[name]:
			v.add(at, "InvalidValue", "the header %s is listed twice", h.Name)
		}
		seen[name] = true
	}
}

func (v *validator) local(l *LocalServer) {
	v.ref("spec.local.profileRef", "SandboxProfile", l.ProfileRef)
	if l.Protocol != "stdio" {
		v.add("spec.local.protocol", "NotYetSupported", "only stdio is supported in this version")
	}
	if l.Scope != "task" {
		v.add("spec.local.scope", "NotYetSupported", "only task is supported in this version")
	}
	if l.Artifacts != "" {
		if why := badFolder(l.Artifacts); why != "" {
			v.add("spec.local.artifacts", "InvalidValue", "%s", why)
		}
	}
	seen := map[ExposeAs]bool{}
	for i, s := range l.Secrets {
		at := fmt.Sprintf("spec.local.secrets[%d].exposeAs", i)
		switch e := s.ExposeAs; {
		case (e.File == "") == (e.Env == ""):
			v.add(at, "InvalidValue", "set either file or env")
		case seen[e]:
			v.add(at, "InvalidValue", "another secret is already there")
		case e.Env != "":
			v.env(at+".env", e.Env)
		default:
			why := badFolder(path.Dir(e.File))
			if e.File != path.Clean(e.File) {
				why = "must be an absolute path without . or .."
			}
			if dir := path.Dir(e.File); why == "" && l.Artifacts != "" && (within(dir, l.Artifacts) || within(l.Artifacts, dir)) {
				why = "must be apart from the artifacts folder, whose files are published"
			}
			if why != "" {
				v.add(at+".file", "InvalidValue", "%s", why)
			}
		}
		seen[s.ExposeAs] = true
	}
}

func within(p, folder string) bool { return p == folder || strings.HasPrefix(p, folder+"/") }

// badFolder says why a folder in a sandbox cannot be replaced by an empty one.
func badFolder(p string) string {
	if !path.IsAbs(p) || p != path.Clean(p) {
		return "must be an absolute path without . or .."
	}
	if p == "/" || p == "/run" || p == "/var" || p == "/opt" || p == "/mnt" {
		return "needs a folder of its own, such as /secrets or /artifacts"
	}
	for _, f := range []string{"/bin", "/sbin", "/lib", "/lib64", "/usr", "/etc", "/dev", "/proc", "/sys", "/boot", "/root", "/tmp", "/home", "/.specter"} {
		if within(p, f) {
			return "must not be in " + f
		}
	}
	return ""
}

// useTools checks which tools a role may call.
func (v *validator) useTools(all []UseTools) {
	seen := map[string]bool{}
	for i, u := range all {
		at := fmt.Sprintf("spec.tools[%d].", i)
		v.ref(at+"serverRef", "ToolServer", u.ServerRef)
		if seen[u.ServerRef] {
			v.add(at+"serverRef", "DuplicateName", "the server %s is listed twice", u.ServerRef)
		}
		seen[u.ServerRef] = true
		v.nonEmpty(at+"allow", u.Allow)
		for j, name := range u.Allow {
			switch field := fmt.Sprintf("%sallow[%d]", at, j); {
			case name == "*":
			case !validTool.MatchString(name):
				v.add(field, "InvalidValue", "%q is not the name of a tool", name)
			case len(ToolName(u.ServerRef, name)) > maxToolName:
				v.add(field, "InvalidValue", "%s is over %d characters, which providers do not accept; use a shorter name for the server", ToolName(u.ServerRef, name), maxToolName)
			}
		}
	}
}

// BuiltinTools lists the tools that come with Specter.
var BuiltinTools = []string{"artifact_get", "artifact_put", "ask", "await", "contacts", "reply", "send", "set_timer",
	"task_block", "task_cancel", "task_complete", "task_create", "task_review", "task_status",
	"work_claim", "work_done", "work_list", "work_release", "agent_resume",
	"workspace_append", "workspace_commit", "workspace_diff", "workspace_history", "workspace_list", "workspace_query", "workspace_read",
	"workspace_record_delete", "workspace_record_update", "workspace_search", "workspace_write"}

const maxReason = 500

// toolRules checks a role's rules. One that could never match is a mistake
// that somebody would rely on.
func (v *validator) toolRules(r *Role) {
	for i, rule := range r.ToolRules {
		at := fmt.Sprintf("spec.toolRules[%d].", i)
		if v.required(at+"tool", rule.Tool) {
			server, name, outside := strings.Cut(rule.Tool, "/")
			use := slices.IndexFunc(r.Tools, func(u UseTools) bool { return u.ServerRef == server })
			switch {
			case !outside && !slices.Contains(BuiltinTools, rule.Tool):
				v.add(at+"tool", "NotFound", "%q is not a built-in tool; write a server's tool as server/tool", rule.Tool)
			case outside && use < 0:
				v.add(at+"tool", "NotFound", "this role has no tools of a server named %q", server)
			case outside && name != "*" && !slices.Contains(r.Tools[use].Allow, "*") && !slices.Contains(r.Tools[use].Allow, name):
				v.add(at+"tool", "NotFound", "this role is not allowed the tool %s of %s", name, server)
			}
		}
		switch rule.Action {
		case "allow", "deny":
		case "approve":
			v.add(at+"action", "NotYetSupported", "only allow and deny are supported in this version")
		default:
			v.add(at+"action", "InvalidValue", "must be allow or deny")
		}
		if _, err := toolrule.Compile(rule.When); err != nil {
			v.add(at+"when", "InvalidValue", "%v", err)
		}
		if len([]rune(rule.Reason)) > maxReason {
			v.add(at+"reason", "InvalidValue", "has at most %d characters", maxReason)
		}
	}
}

// artifactAccess checks that members whose servers produce artifacts have
// somewhere to put them.
func (v *validator) artifactAccess(t *Team) {
	for i, m := range t.Members {
		o, ok := v.find(Key{Project: v.o.Metadata.Project, Kind: "Role", Name: m.RoleRef})
		if !ok {
			continue
		}
		role, _ := o.Spec.(*Role)
		if role == nil || t.ArtifactWorkspace(m.Name) != "" {
			continue
		}
		for _, u := range role.Tools {
			o, ok := v.find(Key{Project: v.o.Metadata.Project, Kind: "ToolServer", Name: u.ServerRef})
			if !ok {
				continue
			}
			if s, _ := o.Spec.(*ToolServer); s != nil && s.Local != nil && s.Local.Artifacts != "" {
				v.add(fmt.Sprintf("spec.members[%d].roleRef", i), "NotAllowed", "%s uses the server %s, whose files become artifacts, and so needs artifacts: write in a workspace", m.Name, u.ServerRef)
				break
			}
		}
	}
}

// ArtifactWorkspace is the first workspace where a member may add artifacts, or
// "". What tool servers save goes there.
func (t *Team) ArtifactWorkspace(member string) string {
	for _, u := range t.Workspaces {
		for _, a := range u.Access {
			if a.Artifacts == "write" && slices.ContainsFunc(a.Members, func(n string) bool { return slices.Contains(t.Expand(n), member) }) {
				return u.WorkspaceRef
			}
		}
	}
	return ""
}
