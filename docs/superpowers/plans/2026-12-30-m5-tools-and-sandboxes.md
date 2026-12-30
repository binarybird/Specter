# M5: Tools and Sandboxes - Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Agents use outside tools through MCP servers: hosted ones, and local ones such as a browser that run in locked-down containers. The UX review example runs from start to finish.

**Architecture:** A small client speaks the Docker Engine API to a rootless Docker or Podman. A sandbox has no network. `specterd` itself, mounted read-only as the first process, connects back over one mounted socket, which carries the setup, the MCP stream, files coming out, and connections to a proxy in the host. The host offers an MCP tool beside the built-in ones. `Control` stores the start of each call before it happens and its result afterwards, so a crash never turns into a guess.

**Tech Stack:** As in [M4](2026-12-30-m4-secrets-and-models.md), plus `github.com/modelcontextprotocol/go-sdk` v1.9.1, the official MCP library. The Docker API is called with `net/http`, because only eight calls are needed.

**Spec:** [Tools](../../spec/04-tools.md), [Sandboxes](../../spec/03-agents-and-sandboxes.md#sandboxes), [uncertain calls](../../spec/03-agents-and-sandboxes.md#uncertain-tool-calls), [ToolServer and SandboxProfile](../../spec/02-resources.md#toolserver), [Audit](../../spec/07a-audit.md), scenarios A10, A12 and the rest of A13 in the [roadmap](../../spec/10-roadmap.md#acceptance-scenarios), and the results of [spike S5](../../../prototype/s5/README.md).

## Decisions made here

The first three were agreed with the user. The spec leaves the others open, or M5 narrows them. Correct any that are wrong.

1. **Files in a sandbox live in memory.** Each writable folder holds at most `resources.disk`, and all of them count toward `memory`. `disk` may not exceed `memory`. Real disk space waits for phase 3.
2. **Containers are controlled through the Docker Engine API,** using only calls that Podman offers too.
3. **The container runtime must be rootless.** Specter checks behavior, not the product's name.
4. **Every sandbox proves its restrictions before its command starts.** A separate test sandbox at startup would prove less. If any check fails, the sandbox is removed and the tool reports `ToolUnavailable` with the failed check.
5. **`specterd` starts without a container runtime.** Only local tool servers need one. It uses `--containers ADDRESS`, else the user's own Docker or Podman socket. It never tries the system's Docker by itself.
6. **Agents get no sandbox of their own yet.** `Role.sandbox`, `Role.secrets`, `shell`, `file_read` and `file_write` stay refused, and come in phase 2, whose scenario A11 needs them. The UX review does not. This makes M5 smaller; the sandbox code will be shared.
7. **Also refused with `NotYetSupported`:** `protocol: http`, scopes other than `task`, `checkout`, `parallelCalls`, `onUncertain: operator`, and `toolRules`. Calls in one conversation run one at a time.
8. **Tools from servers are offered only in task conversations,** because `scope: task` ties a server to one.
9. **An image tag becomes a digest at first use, not on `apply`.** The control plane may have no container runtime. The digest is stored for that revision of the profile, so later sandboxes use the same image. To move to a newer image, change the profile. Images that need a registry login must be pulled by hand first.
10. **A server's tools must be known before a conversation begins,** since its tool list never changes. The first use of a `ToolServer` revision therefore starts the server once and records its tools. Later conversations start it only when it is called.
11. **A tool's name for the model is `server__tool`,** because providers do not accept a slash. `apply` refuses names over 64 characters.
12. **Models can see screenshots.** Known Claude models accept images. For others, a new field `models[].images: true` says so. Every image is an artifact, so a server's images need `artifacts: write`; without that, the agent is told that an image was left out.
13. **No room means an error, not a queue.** A sandbox whose memory limit would take the total above three quarters of the machine's memory is not started, and the tool reports `ToolUnavailable` with both numbers.
14. **Secrets never pass through Docker,** which would write them to disk. They go over the mounted socket, after the checks.

## Global Constraints

Those of [M1](2026-12-24-m1-one-agent.md#global-constraints), [M2](2026-12-24-m2-several-agents.md#global-constraints), [M3](2026-12-25-m3-shared-workspaces.md#global-constraints) and [M4](2026-12-30-m4-secrets-and-models.md#global-constraints) still apply. In addition, each sandbox MUST:

- "run as a non-root user in a user namespace, with all capabilities dropped and no privilege gain";
- "use the default seccomp profile and a read-only root, with writable `/tmp`, home and mounts";
- "have CPU, memory, process and disk limits";
- "have no route to the control plane, database, other hosts, cloud metadata addresses or other sandboxes";
- "reach the outside only through a host proxy that enforces the profile's `network` settings";
- "never receive a container runtime socket or host path". The only mounts are the helper program and the socket's folder, read-only, from a folder whose name says nothing about the user or the project.

In addition:

- The proxy "checks the requested hostname, resolves it itself, and refuses private addresses unless they are listed by IP, even with `network.default: allow`".
- `tool.started` commits before a `write` call. The result and `tool.finished` commit together.
- A `read` call to a server that can reach outside gets one `tool.finished` entry with size and hash of its arguments, not the arguments.
- "Specter does not support MCP features by which a server asks the client for model output or user input, or sees its files."
- Tool results, errors and a server's log output are untrusted text: scrubbed, and limited in size.
- Only `internal/mcp` imports the MCP library. Only `internal/sandbox` speaks to a container runtime.
- No container, network or registry work while a lock is held or inside an actor.
- `go test ./...` needs no container runtime. Tests that need one skip unless `SPECTER_TEST_CONTAINERS` names its socket, and say so.

## Review Focus

1. **`specterd` is killed while browsers run:** none may stay behind. The helper ends its sandbox when the socket closes, and the next start removes what is left of this data folder only. (Tasks 3 and 8)
2. **A tool writes a line of 100 MB, or never answers `initialize`:** the call fails within its limits, and `specterd` keeps its memory. (Task 4)
3. **A page takes 200 blocked requests to load:** the agent sees each blocked host once and at most 10 per result, so that its context is not filled. (Task 7)
4. **A screenshot has the same name as an earlier one, or the folder holds a link to `/etc/passwd`:** the new file is a new artifact, and links are skipped. (Task 3)
5. **A task is cancelled while its image downloads or its browser starts:** the start stops, and no sandbox is left. (Task 7)

## Files

| Path | Responsibility |
|---|---|
| `internal/spec/tools.go` (new), `types.go`, `validate*.go` | `ToolServer`, `SandboxProfile`, `Role.tools`, `images` |
| `internal/secret/scrub.go` | Finds values that are only partly percent-encoded |
| `internal/sandbox/proxy.go` (new) | Which connections may leave |
| `internal/sandbox/runtime.go` (new) | The Docker Engine API |
| `internal/sandbox/inside.go` (new) | What runs in the sandbox as its first process |
| `internal/sandbox/sandbox.go` (new) | Starting, checking, collecting files, removing |
| `internal/mcp/mcp.go` (new) | One MCP session, local or remote |
| `internal/db/migrations/0009_tools.sql`, `internal/control/tools.go` (new) | Definitions, digests, calls and their audit |
| `internal/host/servers.go` (new) | Which servers run, and for which task |
| `internal/host/{tools,talk}.go` | MCP tools beside built-in ones |
| `internal/model/model.go`, `internal/provider/*.go` | Images in results |
| `internal/cli/tools.go`, `internal/server/tools.go` (new) | `specter tools list`, `test`, `accept` |
| `internal/testmcp` (new) | A test server used by unit and container tests |

---

### Task 1: Scrub partly encoded secrets

A minor point left from M4. It matters now because tool servers return web addresses.

**Files:** `internal/secret/scrub.go`, `scrub_test.go`. **Produces:** no new names.

- [ ] **Step 1: Failing test** `TestPartlyEncoded`: with value `p@s:s/word!`, `Text` replaces `p%40s:s/word!`, `p@s%3as%2Fword!` and `%70@s:s/word!` with `[secret:name]`. `100% sure`, `%zz` and an unrelated `a%20b` stay as they are. `Reader` finds a value whose `%40` lies across two reads.
- [ ] **Step 2:** `go test ./internal/secret` fails on the first form.
- [ ] **Step 3: Implement.** Compare byte by byte, taking a valid `%XX` in the text as the byte it stands for. Drop the two `percent` forms that this makes unnecessary; keep the `+` for a space. The existing speed test must still pass.
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `fix: recognize partly percent-encoded secrets`

### Task 2: The new kinds

**Files:** Create `internal/spec/tools.go`, `tools_test.go`; modify `types.go`, `decode.go`, `validate.go`, `validate_team.go`, `secret.go`, `internal/control/{snapshot,objects,secrets,tasks}.go`.

**Interfaces - Produces:**

```go
type SandboxProfile struct {
	Driver    string            `json:"driver"`              // container
	Image     string            `json:"image"`
	Resources Resources         `json:"resources"`
	Network   Network           `json:"network"`
	Limits    SandboxLimits     `json:"limits"`              // CommandTimeout 5m, IdleStop 15m
	Env       map[string]string `json:"env,omitempty"`
}
type Resources struct { CPU CPU; Memory, Disk Size; Pids int64; Shm Size }      // CPU "2" or "500m", in thousandths
type Network struct { Default string; Allow []Destination }                      // deny
type Destination struct { Host string; Port int }
type ToolServer struct {
	Remote         *RemoteServer `json:"remote,omitempty"`
	Local          *LocalServer  `json:"local,omitempty"`
	Tools          []ServerTool  `json:"tools,omitempty"`
	ParallelCalls  Later         `json:"parallelCalls,omitempty"`
	StartTimeout   Duration      `json:"startTimeout"`       // 1m
	PinDefinitions *bool         `json:"pinDefinitions,omitempty"` // nil: true
}
type RemoteServer struct { URL string; Auth *ServerAuth }
type ServerAuth struct { SecretRef *SecretRef; Headers []SecretHeader }          // exactly one
type SecretHeader struct { Name string; SecretRef SecretRef }
type LocalServer struct {
	ProfileRef, Protocol, Scope, Artifacts string              // stdio, task
	Command, Args []string
	Port, Checkout Later
	Secrets []ExposedSecret
}
type ExposedSecret struct { SecretRef SecretRef; ExposeAs struct{ File, Env string } }
type ServerTool struct { Name, Effect, OnUncertain string; Timeout Duration }
type UseTools struct { ServerRef string; Allow []string }      // Role.Tools is []UseTools
func (s *ToolServer) Tool(name string) ServerTool              // defaults filled in: write, report or retry, 2m
func (s *ToolServer) SendsOut(p *SandboxProfile) bool
func ToolName(server, tool string) string                      // server__tool
```

`EndpointModel` gains `Images bool`, and `model.Known` gains `Images bool`. `Assignment` gains `Servers map[string]Server`, with `type Server struct { Pin; Spec spec.ToolServer; Profile *spec.SandboxProfile; ProfilePin Pin }`. `usableBy` accepts `ToolServer`. A run waits with `SecretNotSet` for its tool servers' keys too.

- [ ] **Step 1: Failing tests.** `TestToolServerProblems` and `TestSandboxProfileProblems`, tables of change, code and field:

| Change | Code | Field |
|---|---|---|
| Neither or both of `remote`, `local` | `InvalidValue` | `spec` |
| Unknown `profileRef`, `serverRef` or secret key | `NotFound` | the field |
| Remote `http://` with a host that is not loopback | `InvalidValue` | `spec.remote.url` |
| Header named `Host`, `Content-Length`, `Mcp-Session-Id`, or twice the same | `InvalidValue` | the header |
| `exposeAs` with both or neither; two secrets in one place | `InvalidValue` | the secret |
| Secret file not absolute, in `/`, `/etc`, `/usr`, `/bin`, `/lib`, `/proc`, `/sys`, `/dev`, `/run`, `/tmp`, `/home`, or inside `artifacts` | `InvalidValue` | the secret |
| Env `HTTPS_PROXY`, `HOME` or `PATH` | `InvalidValue` | the field |
| `disk` over `memory`; `shm` over `memory`; any limit missing or 0 | `InvalidValue`, `Required` | the field |
| `network.allow` with a URL, wildcard, or port 0 | `InvalidValue` | the entry |
| `allow: []`; a name with characters outside `A-Za-z0-9_-.`; `server__tool` over 64 characters | `Required`, `InvalidValue` | the entry |
| Everything in decision 7, `driver: microvm` | `NotYetSupported` | the field |
| `artifacts` on a server whose member has no `artifacts: write` | `NotAllowed` | the team's member |

`TestUXExampleApplies`: the example file passes `specter lint`. `TestToolServerPinned`: a run's snapshot lists servers and profiles, and `Assignment.Servers` holds the pinned versions after both change.

- [ ] **Step 2:** `go test ./internal/spec ./internal/control` fails to compile.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `feat: tool server and sandbox definitions`

### Task 3: The sandbox

**Files:** Create `internal/sandbox/{proxy,runtime,inside,sandbox}.go` and tests; modify `cmd/specterd/main.go` for the hidden first argument `sandbox-init`.

**Interfaces - Produces:**

```go
type Proxy struct { Network spec.Network; Resolve func(ctx context.Context, host string) ([]netip.Addr, error) }
func (p *Proxy) Serve(l net.Listener) error                    // HTTP CONNECT and plain HTTP
func (p *Proxy) Denied() []string                              // host:port, each once, since the last call

func Open(ctx context.Context, address, owner, dir string) (*Runtime, error)   // owner names this data folder, dir holds sockets
func (r *Runtime) Resolve(ctx context.Context, image string, progress func(string)) (digest string, err error)  // pulls if missing
func (r *Runtime) Sweep(ctx context.Context) (removed int, err error)
func (r *Runtime) Start(ctx context.Context, o Options) (*Sandbox, error)
func (r *Runtime) Close() error                                // removes all of its sandboxes
type Options struct {
	Profile spec.SandboxProfile; Image string                   // by digest or ID
	Command, Args []string                                      // empty: the image's
	Env map[string]string; Files map[string][]byte              // secrets
	Artifacts string
}
func (s *Sandbox) Stdio() (io.ReadCloser, io.WriteCloser)
func (s *Sandbox) Log() string                                  // the last 4 KiB of standard error
func (s *Sandbox) Collect(ctx context.Context, each func(name string, size int64, r io.Reader) error) error  // new or changed files
func (s *Sandbox) Events(ctx context.Context) (Events, error)   // since the last call
type Events struct { OutOfMemory, DiskFull bool; Denied []string }
func (s *Sandbox) Done() <-chan struct{}
func (s *Sandbox) Close() error
```

**The socket.** One Unix socket per sandbox, in its own folder. The helper opens each connection with one byte: `c` control (JSON lines), `i` stdio, `e` standard error, `f` files (tar), `p` proxy. `c`, `i` and `e` are accepted once, so nothing in the sandbox can take them over later. When `c` closes, the helper kills its children and exits.

**Order of a start:** create, start, helper connects and reports, host checks, host sends environment and secret files, helper writes the files (mode 0400, in memory), opens `127.0.0.1:3128` for the proxy, sets `HTTP_PROXY`, `HTTPS_PROXY`, `ALL_PROXY` and `NO_PROXY`, starts the command.

**Checks,** from the helper's report: ID not 0, a user namespace that is not the machine's own, no effective or bounding capabilities, `NoNewPrivs`, seccomp filtering, read-only root, no interface except loopback, and the cgroup's CPU, memory and process limits exactly as asked. From outside: the socket's peer has neither ID 0 nor `specterd`'s own ID.

**Container settings** are those of [`strict`](../../../prototype/s5/s5_test.go) in the spike, plus the label `dev.specter.owner`, automatic removal, `LogConfig: none`, `shm`, and tmpfs folders for artifacts and secret files. It runs as the image's user if that is a non-zero number or name, else 1000. `HOME` is `/home`. The working folder stays the image's, unless that is under `/home`.

`specterd` must be a static program to run inside any image. `Open` checks its own file and otherwise refuses with: `build specterd with CGO_ENABLED=0 to use sandboxes`. The README's build command changes to that.

- [ ] **Step 1: Failing tests without containers.** `TestProxyRules`: every address from the spike's test, plus `example.com.` with a final dot, upper case, a listed host on another port, an address that changes between two lookups (the checked one is used), and a listed private IP. `TestHelperProtocol`: the helper's functions over a socket pair: second `i` refused; `c` closing ends the child; a 3 MB file, a link, a folder and a renamed file are collected correctly. `TestRuntimeErrors` with a stand-in HTTP server: pull failing halfway through its progress lines, no such image, address in use by something that is not Docker.
- [ ] **Step 2:** They fail to compile.
- [ ] **Step 3: Implement** the proxy, the helper and the client.
- [ ] **Step 4: Failing container tests:** `TestSandboxRules` (every global constraint, tried from inside), `TestLimits` (memory gives `OutOfMemory`, disk gives `DiskFull`, processes, and two busy loops stay within 1.2 times a limit of one CPU), `TestSecretsStayOut` (a secret file and variable are readable inside, and in neither `inspect` nor the runtime's data), `TestKilledHost` (kill the owner; the container is gone within 5 s), `TestSweep` (removes its own, leaves a container with another owner), `TestWeakRuntime` (a changed setting for each check makes `Start` fail and leaves nothing).
- [ ] **Step 5:** Finish the driver until both groups pass, with and without `SPECTER_TEST_CONTAINERS`.
- [ ] **Step 6: Commit** `feat: sandboxes`

### Task 4: MCP sessions

**Files:** Create `internal/mcp/mcp.go`, `mcp_test.go`, `internal/testmcp/main.go`.

**Interfaces - Produces:**

```go
func Local(ctx context.Context, r io.ReadCloser, w io.WriteCloser) (*Session, error)       // ctx limits initialization
func Remote(ctx context.Context, url string, headers map[string]model.Key) (*Session, error)
func (s *Session) Tools(ctx context.Context) ([]Definition, error)                          // all pages, sorted by name
func (s *Session) Call(ctx context.Context, tool string, args json.RawMessage) (Result, error)
func (s *Session) Changed() <-chan struct{}
func (s *Session) Close() error
type Definition struct { Name, Description string; Schema json.RawMessage }
func (d Definition) Hash() string                    // SHA-256 of its canonical JSON
type Result struct { Text string; Images []Image; Failed bool }
type Image struct { Type string; Data []byte }
type Error struct { Sent bool; Err error }           // Sent: it may have taken effect
```

Limits: 16 MB for one line or event, 1,000 tools, 16 KiB for one description, 8 images in a result. Structured content is used only if there is no text. A resource link becomes its address as text; embedded binary data becomes a note with its type and size. Capabilities are set to empty, so that nothing is offered to the server. Redirects are never followed, because headers hold secrets.

- [ ] **Step 1: Failing tests** `TestLocalSession`, `TestRemoteSession`, `TestServerAsksClient` (sampling, elicitation, roots and an `inputRequests` result are refused and the session goes on), `TestLongLine`, `TestSilentServer`, `TestRedirect` (the second address gets no request), `TestSentOrNot` (a refused connection has `Sent: false`; a server that dies during a call has `Sent: true`), `TestHeaderNotInErrors`.
- [ ] **Step 2:** `go test ./internal/mcp` fails to compile.
- [ ] **Step 3: Implement** with `IOTransport` and `StreamableClientTransport`.
- [ ] **Step 4:** `go test ./internal/mcp -race` passes.
- [ ] **Step 5: Commit** `feat: MCP client`

### Task 5: Calls and definitions in the database

**Files:** Create `internal/db/migrations/0009_tools.sql`, `internal/control/tools.go`, `tools_test.go`; modify `internal/audit/actions.go`, `internal/control/secrets.go`, `internal/host/host.go` (interface).

```sql
CREATE TABLE tool_definitions (
  server_uid uuid NOT NULL REFERENCES objects ON DELETE CASCADE,
  revision bigint NOT NULL, name text NOT NULL, hash text NOT NULL,
  description text NOT NULL, schema jsonb NOT NULL,
  seen_at timestamptz NOT NULL,
  accepted_at timestamptz,                    -- null while a changed one waits
  PRIMARY KEY (server_uid, revision, name, hash)
);
CREATE TABLE image_digests (profile_uid uuid REFERENCES objects ON DELETE CASCADE, revision bigint, digest text NOT NULL, PRIMARY KEY (profile_uid, revision));
CREATE TABLE tool_calls (
  conversation uuid NOT NULL REFERENCES conversations ON DELETE CASCADE,
  call_id text NOT NULL, server text NOT NULL, tool text NOT NULL,
  started_at timestamptz NOT NULL, attempts int NOT NULL DEFAULT 1, finished_at timestamptz,
  PRIMARY KEY (conversation, call_id)
);
GRANT SELECT, INSERT, UPDATE, DELETE ON tool_definitions, image_digests, tool_calls TO specter_app;
```

**Interfaces - Produces:**

```go
func (c *Control) ToolDefinitions(ctx context.Context, ref AgentRef, conversation string) (map[string][]Definition, error) // by server; a server never seen is absent
func (c *Control) SawTools(ctx context.Context, ref AgentRef, server string, all []mcp.Definition) (changed []string, err error)
func (c *Control) PinImage(ctx context.Context, ref AgentRef, server, digest string) (string, error)  // the first one wins
func (c *Control) StartTool(ctx context.Context, ref AgentRef, conversation string, call model.ToolCall, server, tool string) (Started, error)
func (c *Control) FinishTool(ctx context.Context, ref AgentRef, conversation, callID string, r Finish, record model.Message) error
type Started struct { Before bool; Attempts int }                // Before: an earlier start has no result
type Finish struct { Outcome, Code string; Artifacts []string }  // succeeded, failed or unknown
func (c *Control) FetchServerSecrets(ctx context.Context, ref AgentRef, server string) (map[spec.SecretRef]model.Key, int64, error)
func (c *Control) Tools(ctx context.Context, k spec.Key) ([]ToolState, error)
func (c *Control) AcceptTools(ctx context.Context, by Caller, k spec.Key, names []string) error   // none: all that wait
```

New audit actions: `tool.started` (`server`, `effect`, `arguments`, `argumentsSize`, `argumentsHash`), `tool.finished` (`server`, `effect`, `resultHash`, `artifacts`, and size and hash of the arguments for a read that sends data out) and `tool.accepted` (`tools`, `revision`). `secret.fetched` gets the purpose `tool`.

A conversation uses the definition that was accepted last before it began, or else the first one, so its tool list survives a restart.

- [ ] **Step 1: Failing tests** `TestToolCallAudit` (write: two entries sharing the call ID; read that sends out: one, without arguments; read that cannot: none), `TestAuditFailureStopsCall` (`StartTool` returns `AuditUnavailable` and stores nothing), `TestStartAgain` (second start reports `Before`), `TestDefinitionsPinned` (changed description waits; accepted for later conversations only; `pinDefinitions: false` accepts at once), `TestServerSecrets` (derived keys; not in `usableBy`; line break in a header; one audit entry each).
- [ ] **Step 2:** They fail to compile.
- [ ] **Step 3: Implement.** `AuditUnavailable` is any failure to write the entry in `StartTool`.
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `feat: durable tool calls and pinned definitions`

### Task 6: Images for models

**Files:** `internal/model/model.go`, `internal/provider/{anthropic,openai}.go`, `internal/control/conversation.go`, `internal/host/{talk,summary}.go` and tests.

**Interfaces - Produces:** `model.ToolResult.Images []model.Image`, with `type Image struct { Type, Hash string; Bytes []byte }` where only `Type` and `Hash` are stored. `Control.ImageBytes(ctx, ref, hash) ([]byte, error)` reads only images of the agent's own conversations.

Anthropic gets image blocks inside the tool result. The OpenAI format allows only text there, so all images of a step follow in one user message. Accepted types: PNG, JPEG, GIF, WebP, up to 5 MB and 8,000 pixels a side. A model without images gets the artifact's ID as text. An image that is no longer kept becomes `(image no longer kept)`. The estimate counts 1,600 tokens for an image. Summaries keep IDs, not images.

- [ ] **Step 1: Failing tests** `TestAnthropicImages`, `TestOpenAIImages` (exact request bodies; two results with images in one step), `TestNoImages`, `TestImageGone`, `TestImageNotOwn` (`NotFound`), and `TestImagePrefix`: the next request begins with exactly the bytes of the one before.
- [ ] **Step 2:** They fail to compile.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `feat: images in tool results`

### Task 7: Tools in conversations

**Files:** Create `internal/host/servers.go`, `servers_test.go`; modify `internal/host/{tools,talk,agent,host}.go`.

**Interfaces - Produces:**

```go
// package host
type Options struct { /* ... */ Servers Starter }          // nil: every tool server is ToolUnavailable
type Starter interface { Start(ctx context.Context, o StartOptions) (Running, error) }   // sandbox plus session, or a remote session
type Running interface {
	Tools(ctx context.Context) ([]mcp.Definition, error)
	Call(ctx context.Context, tool string, args json.RawMessage) (mcp.Result, error)
	Collect(ctx context.Context, each func(name string, size int64, r io.Reader) error) error
	Events(ctx context.Context) (sandbox.Events, error)
	Done() <-chan struct{}
	Close() error
}
```

**One call:** in the agent's list; arguments fit the pinned schema; server running, or started now; definition unchanged, else `ToolChanged`; `StartTool`; call with the tool's timeout; collect artifacts; `FinishTool` with the result. The order in the spec has the same steps; rules, hooks and approvals come later.

**Results:**

| What happened | The agent sees |
|---|---|
| Server cannot start, no room, 5 failures in 10 minutes | `ToolUnavailable` and why, with the end of the server's log |
| Failed before it was sent | `ToolUnavailable` |
| Sent, no answer in time or connection lost: `onUncertain: retry` | Up to 2 more tries, then `ToolTimeout` |
| The same with `report`, or found after a restart | `ToolOutcomeUnknown`: check before trying again |
| Memory or disk limit reached | `OutOfMemory`, `DiskFull` |
| Failed, and the proxy refused something meanwhile | `NetworkDenied` with the hosts |
| Worked, and something was refused | A last line naming hosts not named before, at most 10 |
| New files | A last line for each: `saved a12: page.png`. A file with a known secret is skipped, and named |
| Over 64 KiB | First and last 24 KiB, and the whole as an artifact |
| Server started again since the last call | A first line: its earlier state is gone |

A restarted agent asks `StartTool` again. `Before` decides between a new try and `ToolOutcomeUnknown`.

**Life of a server:** closed when its task's conversation ends or its agent stops, after `idleStop` without calls, and on shutdown. While an image downloads, the agent's message says so. If servers cannot be discovered, the first model call waits with the usual growing delays, and after 10 minutes the task is `Blocked` with `ToolUnavailable`.

- [ ] **Step 1: Failing tests** with a stand-in `Starter`: one for each row above, named `TestTool...`; `TestToolCrashMidCall` (kill the host between start and result, for `read` and for `write`: the write ran once and its entry ends `unknown`); `TestServerPerTask` (two tasks, two servers, each closed at its task's end); `TestCancelDuringStart`; `TestIdleStop`; `TestReviewHasNoServerTools`; `TestSecretChanged` (the next call uses a new session with the new value).
- [ ] **Step 2:** They fail to compile.
- [ ] **Step 3: Implement.** All waiting happens in the conversation's operation, never in the actor.
- [ ] **Step 4:** `go test ./internal/host -race -count=3` and `go test ./...` pass.
- [ ] **Step 5: Commit** `feat: agents use tool servers`

### Task 8: Commands and startup

**Files:** Create `internal/cli/tools.go`, `internal/server/tools.go`; modify `internal/server/{dev,routes}.go`, `cmd/specterd/main.go`, `internal/client/client.go`, `internal/cli/cli.go`.

| Command | Does |
|---|---|
| `specter tools list SERVER` | Name, effect, first line of the description, `accepted` or `changed` |
| `specter tools test SERVER` | Pulls the image, starts the server at its current revision, lists its tools, stops it. Prints each step. Nothing is recorded except the image's digest |
| `specter tools accept SERVER [TOOL...]` | Shows old and new text, then accepts |
| `specterd dev --containers ADDRESS` | Which runtime to use |

`Dev` sweeps leftovers before the host starts, and closes the runtime after it stops. Its log says which runtime was found, or that local tool servers will not work and how to set up rootless Docker.

- [ ] **Step 1: Failing tests** `TestToolsCommands`, `TestToolsTestWithoutRuntime` (exit status 1 and the setup hint), `TestDevWithoutRuntime` (starts), and `TestEveryRouteIsAudited`, which the existing check covers once `accept` is listed.
- [ ] **Step 2:** They fail.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `feat: tools commands`

### Task 9: Acceptance, example and documents

**Files:** Create `test/e2e/{tools,browser}_test.go`, `test/e2e/testdata/site/` (from `prototype/phase0/trial/site`); modify `docs/spec/examples/ux-review-team.yaml`, `docs/spec/{02-resources,03-agents-and-sandboxes,04-tools,10-roadmap}.md`, the README's quick start sections, the phase plan.

- [ ] **Step 1: Write the scenarios.**
  - `TestA13ToolServers`: a remote and a local test server receive the password as header, variable and file and send them back. Each decodes to the original; the transcript shows `[secret:...]`; after rotation all three change. `nowhere` finds the password in no file and no output.
  - `TestA10Browser`: two scripted visitors use the real browser image at once on a site listed by IP. Screenshots are artifacts, cookies are not shared, an unlisted site and a private address give `NetworkDenied`, and no container is left when the tasks end.
  - `TestA12Scripted`: the example team, with the site's address replaced, runs on scripted replies. The visits overlap, the checker starts after all three, a visitor's `tell` gets `Denied`, every observation links to a saved screenshot, and `/report.md` exists.
  - `TestToolsKillAnywhere`: kill `specterd` at random points of a run with a counting `write` tool. Every call ran at most once, and every started call has an outcome.
- [ ] **Step 2: Run them** with a rootless Docker. Fix what fails, each with a unit test that fails first.
- [ ] **Step 3: Run the same tests with Podman,** if the user has installed it. Until they pass, the documents call only Docker supported.
- [ ] **Step 4: Update the example:** `disk: 512Mi`, `--proxy-server` with `http://127.0.0.1:3128`, and `artifact_read` in the visitors' instructions. Update the spec for decisions 6, 7, 9, 11, 12 and 13, and for the socket and the checks.
- [ ] **Step 5:** `go vet ./...`, `go test ./... -race`, and three more runs of the container tests pass.
- [ ] **Step 6: Commit** `feat: browser and tool server acceptance tests`

### Task 10: One real UX review

**Only after the user approves the model and the token limit.** In phase 0 a team's review of the same site used 137,041 tokens and 1,369,600 cached ones, on another model and without screenshots.

- [ ] **Step 1: Ask,** proposing one run on `kimi-k3.2-flash` with `runBudget: {tokens: 600000, cachedTokens: 6000000}`.
- [ ] **Step 2: Run it** against the test site, which has nine known problems.
- [ ] **Step 3: Check A12** and count the problems found, including those that appear only on a phone or only with a keyboard. Look for the key in all files.
- [ ] **Step 4: Record** tokens, time and problems found in the phase plan. Mark M5 done.
- [ ] **Step 5: Commit** `docs: live check of M5`
