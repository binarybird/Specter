# Tools

## MCP is the only way to add a tool

Every tool that is not built into Specter comes from an MCP server. The spec describes how to **reach or run** a server, and never the tool's own logic.

Why not define tools in YAML as well:

- Inputs, descriptions, results and errors would need a second format that does the same job as MCP.
- Tool logic in YAML grows into a poor programming language.
- One path means one place for permissions, approvals, timeouts, audit and sandboxing.
- Existing MCP servers work unchanged, and yours stay usable outside Specter.

The cost is that even a small script needs a server around it. A bundled server that wraps configured commands may come later. It would still be an MCP server, so nothing else would change.

**Built-in tools** are the exception. Messaging, tasks, workspaces and `shell` depend on Specter's own state and checks. Built-in and MCP tools pass through the same checks and logs.

## Remote and local servers

| | `remote` | `local` |
|---|---|---|
| Runs | Elsewhere | In a sandbox that Specter manages |
| Credentials | Held by the host | Exposed only to that server's sandbox |
| Good for | Hosted services | Browsers, compilers, databases, anything stateful |

A local server never runs directly on the host, and never in the agent's own sandbox. The agent can use the tool but cannot read its secrets or files.

## Example: a browser

```yaml
apiVersion: specter/v1alpha1
kind: ToolServer
metadata: {name: browser}
spec:
  local:
    profileRef: browser          # image, CPU, memory, shared memory, network
    args: [--headless, --isolated, --no-sandbox, --output-dir, /artifacts]
    protocol: stdio
    scope: task                  # each task gets a clean browser
    artifacts: /artifacts        # screenshots become workspace artifacts
  tools:
    - {name: browser_navigate, effect: write, timeout: 1m}   # moves the browser
    - {name: browser_snapshot, effect: read}
    - {name: browser_click, effect: write}
```

A role then opts in:

```yaml
tools:
  - {serverRef: browser, allow: [browser_navigate, browser_snapshot, browser_click]}
toolRules:
  - {tool: browser/browser_click, action: approve}
```

This uses the Playwright MCP server; full versions, for desktop and mobile, are in the [UX review example](examples/ux-review-team.yaml). `--no-sandbox` turns off Chromium's inner sandbox, which usually cannot start inside a restricted container. Specter's sandbox is then the only barrier, so a browser MUST NOT share a sandbox with anything else.

Browsers need care:

- **Pages are untrusted input.** See [prompt injection](07-security.md#prompt-injection).
- **Reading can leak data.** A URL can carry information out, so `effect: read` does not mean harmless. Specter records [calls that send data out](07a-audit.md#what-is-recorded), whatever their effect. Prefer `network.allow` when the sites are known.
- **Logins are not kept.** v1 local servers start clean. Supply credentials through `secrets`. Saved sessions come later.
- **Some tools run arbitrary code.** Leave tools such as `browser_run_code_unsafe` out of `allow`.

## Lifetime of a local server

1. It starts on first use, on the same host as its agent.
2. It is ready once MCP initialization succeeds within `startTimeout`.
3. State lasts for the `scope`: a `task`, an `agent` or a whole `run`. Calls to a server with `run` scope come from several agents, which share its state.
4. It stops after `idleStop`. The next call starts a clean one, and the agent is told that the state was reset.
5. If it crashes, the call follows [uncertain call rules](03-agents-and-sandboxes.md#uncertain-tool-calls), and the server restarts with increasing delays. After 5 failures in 10 minutes, its tools report `ToolUnavailable`.

Its sandbox counts toward host capacity. The scheduler reserves room for the local servers a role may use, because a browser can cost more than the agent.

## Files in and out

- `checkout: read` or `write` mounts the calling task's workspace checkout at `/workspace`. Use it for tools such as linters. It requires `scope: task` and never exceeds the agent's own access.
- `artifacts` turns new files in a directory into workspace [artifacts](06-workspaces.md#artifacts). The agent gets references. It needs `artifacts: write` in some workspace; the first listed is used.
- Images in results go to the model if it accepts them. Otherwise they are saved as artifacts.
- Results over 64 KiB are shortened, and the whole result is saved.

## Discovery and changes

When a server connects, Specter lists its tools and hides any not in `allow`. The first time it sees a tool, it records the description and input schema for that `ToolServer` revision. If they later change, the tool is disabled with `ToolChanged` until someone runs `specter tools accept`. Accepting applies to that `ToolServer` revision, for current and future runs. For a server that changes often, run it as a `local` server with a fixed image. A server could otherwise alter an agent's instructions through a tool description.

`effect` comes from your spec, not from the server's own hints. Specter does not support MCP features by which a server asks the client for model output or user input, or sees its files. Requests for them are refused.

## Tool rules

`Role.toolRules` checks each call, built-in or MCP, after `allow`:

```yaml
toolRules:
  - tool: shell
    when: 'args.command.contains("git push")'
    action: deny
    reason: "Commit to the workspace instead."
  - tool: deploy/release
    when: 'args.environment == "production"'
    action: approve
  - {tool: deploy/release, action: allow}
```

- `tool` is a built-in name, or `server/tool`. `server/*` matches all of a server's tools.
- `when` is a [CEL](https://cel.dev) expression over `args`, `task`, `agent` and `run`. Omitted, it always matches. If it fails to evaluate, the call is denied.
- `action` is `allow`, `deny` or `approve`. The first match wins. With no match, an allowed tool runs.
- `reason` is shown to the agent.
- A [policy hook](09-extensions.md#policy-hooks) may further restrict a call that passes, but never permit one that was refused.

**Rules on `shell` text are guidance, not a barrier.** A model can write the same command many ways. To truly prevent something, remove the means: no credential, no network route, or no write access.

### Approvals

An `approve` call waits in the operator inbox with its exact arguments. Approval covers that call only. If unanswered after 24 hours, it counts as refused. Meanwhile the task is `Blocked`, and the agent's general conversation continues.

## Every call, in order

1. Is the tool in the agent's list?
2. Do the arguments match the tool's schema?
3. What do `toolRules` say?
4. Do policy hooks object?
5. Is approval needed, and given?
6. Record the call as started, run it, record the result.

## Tool errors

| Error | Meaning |
|---|---|
| `ToolDenied` | Not allowed, or refused by a rule, hook or approver |
| `ToolInvalidArguments` | Arguments do not match the schema |
| `ToolTimeout` | Over the tool's `timeout`; default 2 minutes. Used when the request was never sent, or when `onUncertain` is `retry` and repeats also failed |
| `ToolUnavailable` | Server cannot start or be reached |
| `ToolChanged` | Definition changed and has not been accepted |
| `ToolOutcomeUnknown` | Sent, but the result was lost or did not arrive in time |
| `AuditUnavailable` | The required audit entry could not be written; the call was not started. See [Audit](07a-audit.md#atomicity-and-failure) |
