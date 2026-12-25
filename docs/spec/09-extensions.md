# Extensions

## What can be extended, and how

| To add | Do this | Needs a Specter rebuild? |
|---|---|---|
| A role, team, rule set or message type | Write YAML | No |
| A tool | Supply an MCP server; see [Tools](04-tools.md) | No |
| A custom check on actions | `PolicyHook` | No |
| Reactions to events: chat, dashboards, follow-on systems | `EventSink` or the watch API | No |
| Something that starts runs, such as a schedule or ticket queue | Call the API to create a `TeamRun` | No |
| A model with an OpenAI-compatible API | `ModelEndpoint` | No |
| Something that keeps objects in a desired state | An outside [controller](#writing-a-controller), not yet in scope | No |
| Another model provider | Go `ModelProvider` interface | Yes |
| Another kind of sandbox | Go `SandboxDriver` interface | Yes |
| Agents in other languages | External engine, after v1 | No |

Deliberately fixed: resource kinds, powers, message kinds and failure actions. Their meanings interact, and security depends on them. New ones are changes to this spec.

## Policy hooks

An HTTPS service that is asked about an action before it happens.

```yaml
apiVersion: specter/v1alpha1
kind: PolicyHook
metadata: {name: change-control}
spec:
  url: https://policy.example.com/specter
  auth: {secretRef: {name: policy-token, key: token}}
  on: [toolCall]             # toolCall, message, taskCreate, runCreate, publish
  match: 'tool.effect == "write"'
  timeout: 3s
  onError: deny              # or allow
```

- The request holds the action, its arguments, and the project, run, agent and task. The response is `allow`, `deny` with a reason, or `approve` to send it to the operator.
- A hook can only **restrict**. It cannot permit what the spec forbids, or change the action.
- All matching hooks are asked at once, and the strictest answer wins.
- `onError` covers timeouts and bad responses.
- Hooks apply to the whole project and take effect at once, including for existing runs.
- They see message and tool content. Treat the service as trusted.
- They add delay, so use `match` to narrow them. `publish` means merging into `main`.

## Event sinks

Sends events to an HTTPS address.

```yaml
apiVersion: specter/v1alpha1
kind: EventSink
metadata: {name: notify-chat}
spec:
  url: https://hooks.example.com/specter
  signingSecretRef: {name: hook-signing, key: key}
  events: [run.finished, approval.requested, question.asked, budget.warning]
```

| Group | Events |
|---|---|
| Runs | `run.started`, `run.finished`, `run.paused` |
| Tasks | `task.created`, `task.finished`, `task.blocked`, `task.rejected` |
| Agents | `agent.started`, `agent.failed`, `agent.moved` |
| People | `approval.requested`, `question.asked`, `escalation.raised` |
| Workspaces | `workspace.merged`, `workspace.published`, `workspace.checkFailed` |
| Limits | `budget.warning`, `budget.exceeded`, `message.denied`, `message.deadLettered` |

- Each event has an ID, type, time, project, object references and a schema version. It has no prompt, message or file content; fetch that through the API.
- Requests are signed with HMAC-SHA256 over the time and body.
- Delivery is at least once, retried for 24 hours, and not strictly ordered. Receivers should discard repeated IDs.
- The same events are available from the watch API for programs that prefer to connect to Specter.

## Writing a controller

> **Out of scope for now.** This outline records the intended shape. The exception is Specter's own code: when a feature being built turns out to be a loop that compares desired with actual state, build it as a controller straight away, following the rules below.

A controller watches some objects, compares them with what should exist, and makes changes until the two agree. One could keep a `TeamRun` active for each open ticket, or replace a failed run. Specter's [own controllers](01-architecture.md) do the same for agents and placement.

An outside controller would be an ordinary API client, in any language. It could do nothing that its token does not allow, and its changes would be validated and audited like a person's.

| It needs | Status |
|---|---|
| Get, list, and apply with an operation ID and a revision check | Specified in [Operations](08-operations.md#requests-and-retries) |
| **Watch**, to learn of changes without polling | Specified there too |
| **Its own identity**, with a limited token | Partly specified: [roles](07-security.md#user-access) limit a user to certain projects and actions, and arrive in phase 5. Limits by kind, and identities for programs rather than people, are not designed |
| **Owner references**, so that what it creates can be traced to its cause and deleted with it | Not designed |
| **Its own status**, reported on the objects it manages | Not designed. Only Specter writes `status` |

Rules for any controller, inside Specter or outside:

- **Work from state, not events.** An event only says that it is time to look. After a restart or `RevisionExpired`, list everything and carry on.
- **Expect to be repeated.** Doing the same step twice MUST have the same result as doing it once. Derive the names of created objects from their cause, so that a repeat finds the existing one.
- **Check the revision** when changing an object that others may also change.
- **Have one active copy.** Inside Specter, a database lease with an epoch ensures this.
- **Retry with increasing delays,** and report what is wrong instead of retrying silently.

This does not include custom resource kinds. Kinds stay fixed, as explained under [What can be extended](#what-can-be-extended-and-how), so a controller works with the existing ones and keeps its own settings itself.

## Go interfaces

`ModelProvider` and `SandboxDriver` are internal in v1. They become public once a second implementation of each exists and has shown that the interface fits.

## External agents

Not in v1. This outline guides the internal engine interface, which the built-in engine uses from the first phase.

An external agent is a normal team member with a different engine. Its actor still runs on a host, so addressing, hierarchy, message rules, tasks, workspaces, tools and audit are unchanged.

```text
teammates ◀──▶ agent actor (host) ◀── engine interface ──▶ built-in model loop
               policy, inbox, epoch                    └─▶ gRPC over TLS ──▶ external agent
```

```yaml
spec:
  runtime: external
  external:
    mode: connect        # the agent connects in; "launch" would run it in a sandbox
    heartbeat: 15s
```

### Engine interface

Every message after `Hello` and `Welcome` names its conversation.

| From the engine | To the engine |
|---|---|
| `Hello` (token, protocol version) | `Welcome` (address, epoch, configuration, permitted contacts) |
| `ModelCall` (messages to add, and which delivered ones they include) | `ModelResult` (the reply, and what to tell a model that stops there) |
| `ToolCall`, including the messaging, task and workspace tools | `ToolResult` |
| `TaskUpdate` | `Opened` (a task, a review or the general conversation, with its history and unread messages), `Closed` |
| - | `Deliver` (a message or notice, repeated after a restart until it is read) |
| `Heartbeat`, `UsageReport` | `Pause`, `Resume`, `Stop` |

With `ModelCall`, Specter adds the opening instructions, calls the model with its own keys, and stores the reply. The engine never sees a key, and the call counts against budgets and the usage ledger. The built-in engine always works this way. An external engine may, or may call models itself.

`Hello`, `Heartbeat` and tokens matter only for remote engines. Everything else is the same for both.

- Tokens are short-lived and valid for one agent. A new connection raises the epoch and closes the old one.
- An engine that calls models itself reports the messages it has read with `Ack`. Until then they are delivered again. Engines discard duplicates by `id`.
- Errors use the names in [Coordination](05-coordination.md#failure-handling) and [Tools](04-tools.md#tool-errors).
- The interface MUST NOT expose Go or Ergo types.

### What cannot be guaranteed

Specter enforces everything that passes through the actor, but not an external agent's own model use, network access or files. If it calls models itself, its token use is self-reported and budgets are advisory. With `ModelCall`, they are enforced. `launch` mode restores sandbox limits.
