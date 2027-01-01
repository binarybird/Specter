# Agents and sandboxes

## Agent identity

An agent's address is `<run>/<member>-<index>`, for example `add-rate-limiter/coder-0`. Within a run, `coder-0` is enough. The address survives restarts and moves. The epoch changes on every start.

## Conversations

An agent has separate conversations, so unrelated work does not mix:

- **One per task.** It starts fresh with the task's input and ends with the task.
- **One general conversation** for messages that belong to no current task.

An incoming message goes to a task's conversation if it concerns that task, its parent or its subtasks. A reply returns to the conversation that asked. Everything else goes to the general one.

Each conversation takes one turn at a time. Different conversations of the same agent may run at once. An agent whose task is in a long build can therefore still answer a general question. To avoid interference, the general conversation has only messaging, task, and read-only workspace tools. It is given a short, current summary of the agent's tasks.

A task's conversation can take new messages only between steps, so an ask about a busy task may wait. The sender is told that the recipient is busy.

Agents do not remember past tasks. To keep knowledge, write it to a workspace, using `isolation: none` if it should outlive the run.

Full transcripts are stored. The model may see less of them:

### Summaries

When a conversation reaches `context.compactAt`, the agent's own model writes a summary, which then replaces all earlier turns in the model's view. After that, the model sees its opening instructions, the task, the summary, and the questions it still has to answer, word for word. Unread messages come after it. The task and unread messages are never summarized away.

- Nothing else is kept from before, not even the last few turns, because some providers reject reasoning that is sent back after a changed beginning.
- The call uses the same opening and tools, so that cached input is reused. Its tokens count toward budgets, but it is not a turn.
- If the conversation does not fit even with a summary, the task is `Blocked` with `ContextFull`. Give smaller tasks, or use a model with a larger window.

### Cut replies

A reply that reaches its size limit loses its tool calls, and the model is told to use smaller steps. After three such replies in a row, the task is `Blocked` with `ReplyTooLong`. A limit in `model.parameters` replaces the usual 32,000 tokens.

## What the model sees

1. Specter's own section: identity, permitted contacts, tools, limits.
2. Rule sets, by `order`.
3. The role prompt.
4. The task.
5. The conversation.

The first section is generated from the spec, so an agent is told what it may do. The runtime enforces the same facts separately.

Items 1 to 4 MUST stay the same throughout a conversation; a configuration change that affects them starts a [new one](#generations). Changing facts, such as budget warnings, are added at the end as messages. Providers can then reuse cached input, which for long tasks decides most of the cost.

## Lifecycle

| State | Meaning |
|---|---|
| `Pending` | Waiting for a host |
| `Starting` | Loading conversation and configuration |
| `Active` | At least one conversation is thinking, acting or waiting |
| `Idle` | Nothing to do; uses no model or sandbox time |
| `Paused` | Stopped by a supervisor, operator, budget, [failure policy](05-coordination.md#policy) or spec |
| `Stopping` | Finishing the current step |
| `Stopped` | Ended normally |
| `Failed` | Crash limit reached or configuration unusable |

`Pending`, `Paused` and `Failed` always carry a reason. Each conversation of an active agent is `Thinking` (a model call is running or queued), `Acting` (running tools) or `Waiting` (for a reply, approval or subtask).

An agent wakes for a task, a message, a reply, a timer it set, or a control action. A conversation rests when a turn ends without a tool call and nothing is unread. If a task's conversation rests without the task being completed or blocked, the agent is reminded once, then the task is `Blocked` and its creator is told. It may rest without a reminder while something will wake it: an open question, a timer, or a subtask that can still go on. A queued subtask cannot, if blocked tasks or failed agents leave nobody to take it. When the last subtask that could go on gets stuck, the resting agent is woken and told. A paused agent is different: ending the pause is up to the operator, or for a [failure policy](05-coordination.md#policy) to its supervisor, so `--follow` reports it and the agent that waits is not disturbed.

### The general conversation

A message about a task goes to that task's conversation. Everything else goes to the agent's general conversation, as do questions about a task whose result is under review. There the agent can answer, send messages and look at its tasks. It cannot create, finish or block tasks, since a task needs a parent that ends with the run. It is told which tasks the agent has, but sees nothing of their conversations. It counts toward the run's budget, not the role's.

## The turn

Within one conversation:

1. Take unread messages, in order, up to a size limit.
2. Reserve budget and wait for a model slot.
3. Call the model outside the actor.
4. Commit the output and planned tool calls.
5. Put each tool call through the [tool checks](04-tools.md#every-call-in-order), then run it. `read` calls may run in parallel, up to the server's `parallelCalls`. `write` calls run one at a time.
6. Commit the results. Mark the messages consumed.
7. Continue, or rest.

Temporary model errors are retried with increasing delays for up to 10 minutes, honoring any delay the provider asks for. Permanent ones, such as a rejected key, pause the agent and notify its supervisor.

## Built-in tools

These appear only when the spec permits them. All others come from [tool servers](04-tools.md).

| Tool | Requires |
|---|---|
| `send`, `ask`, `await`, `multicast`, `gather`, `publish` | A matching message rule (`send` makes a `tell`) |
| `reply` | Another agent may ask this one. The tool list is fixed for a conversation, so it is there before a question is |
| `task_create`, `task_cancel`, `task_status` | `assign`, `cancel`, or either; only the agent's own subtasks |
| `task_complete`, `task_block` | An assigned task |
| `task_review` | A review conversation |
| `agent_spawn`, `agent_pause`, `agent_resume`, `agent_stop` | The matching power |
| `workspace_*`, `artifact_*`, `work_*` | Workspace access to that part. Those that change something need a task conversation |
| `shell`, `file_read`, `file_write` | A sandbox |
| `contacts` | Always available; see [Finding contacts](05-coordination.md#finding-contacts) |
| `set_timer` | Always available |
| `ask_operator` | Always available |

## Crashes and recovery

- If an actor crashes, its host restarts it with delays from 1 second up to 1 minute. Past `maxRestarts` in `window`, the agent becomes `Failed` and its supervisor is told.
- If a host is lost, the agent moves as described in [Architecture](01-architecture.md#host-loss).
- Recovery resumes from the last committed step. A model call that was cut off is repeated, and its usage is recorded as an estimate.
- Sandbox contents are lost, except for the workspace checkout, which is restored from its [latest autosave](06-workspaces.md#use-in-a-sandbox). The agent is told that its sandbox was reset. Local tool servers start clean.

### Uncertain tool calls

A tool call recorded as started but without a result may or may not have taken effect. That includes a call that timed out after its request was sent. Specter never guesses:

| `onUncertain` | Behavior |
|---|---|
| `retry` | Run it again. Default for `read` tools |
| `report` | Tell the agent that the outcome is unknown so it can check. Default for `write` tools and `shell` |
| `operator` | Pause until a human decides. Only in an `interactive` team |

## Configuration changes

Some configuration is fixed for a run, some for a conversation, and some is always live:

| | Applies |
|---|---|
| **Pinned**: `Team`, `Role`, `RuleSet`, `ToolServer`, `SandboxProfile`, `ModelEndpoint` models, workspace access | From the run's start until `specter run update` |
| **Per conversation**: accepted tool definitions | From the next conversation, without `run update` |
| **Live**: secret values and templates, `ModelEndpoint.limits`, policy hooks, project quotas and budgets, workspace checks and schemas, revocations | From the next checked action |

Live settings are those that protect the system or belong to something shared. Hosts learn of changes within seconds, but API servers and the tool gateway check current values at each action.

### Generations

The pinned revisions a conversation started with are its **generation**, and a conversation never changes generation. This keeps the start of the model's input stable, which provider caches rely on.

`specter run update RUN` moves a run to current revisions:

- By default, conversations in progress finish on their old generation. New ones use the new one. The general conversation moves when it is next at rest.
- With `--now`, each conversation ends after its current step. A new one continues the same task, starting with the task and a summary of the old conversation. Budget used and unread messages carry over.
- `--to-revision` goes back, in the same way.

This is mainly for `service` runs.

### Revocation

`specter apply --revoke` handles urgent removals. Any tool, secret, message rule or workspace access that the change removes is also withdrawn from running agents. It acts as a list of denials on top of the pinned configuration, and can only remove. The conversation continues: the tool may still appear in the agent's instructions, but calls to it are refused, and the agent is told. Sandboxes holding a removed secret are restarted.

### Shared definitions

- A workspace schema change applies to new writes at once, while the agent's instructions keep the schema that its run started with. It is refused if existing records would not fit, so running agents may see `InvalidRecord` with the new schema.
- Accepting a changed tool definition applies to every run using that `ToolServer` revision, from its next conversation on. Conversations in progress keep the tools they began with, and calls to the changed one end with `ToolChanged`.

## Sandboxes

A sandbox is where commands and local tool servers run. The agent itself always runs in the host daemon. The model has no direct access to the host.

The v1 driver runs OCI containers through the Docker Engine API, which Docker and Podman provide. The runtime MUST be rootless, meaning that it runs under an ordinary user account; Specter refuses one that does not. It tests what the runtime does, not its name. Until the acceptance tests also pass with Podman, only Docker is supported.

`specterd` uses the address given with `--containers`, or else the user's own socket: `docker.sock`, then `podman/podman.sock`, in `$XDG_RUNTIME_DIR`. It never uses the system's Docker by itself. Without a runtime it still starts, and only local tool servers do not work. It must be a static program, because it runs first in each sandbox.

Each sandbox MUST:

- run as a non-root user in a user namespace, with all capabilities dropped and no privilege gain;
- use the default seccomp profile and a read-only root, with writable `/tmp`, home and mounts;
- have CPU, memory, process and disk limits. For now its files are kept in memory, so they also count toward the memory limit and are gone when it stops;
- have no route to the control plane, database, other hosts, cloud metadata addresses or other sandboxes;
- reach the outside only through a host proxy that enforces the profile's `network` settings;
- never receive a container runtime socket or host path, except one socket for its own network, secrets and files, which is of no use to its programs.

**Each sandbox proves these restrictions from inside before its command starts.** If one does not hold, the sandbox is removed, and the error names it. Secrets are sent only after that, over the sandbox's own socket and never through the container runtime, which would write them to disk.

The proxy checks the requested hostname, resolves it itself, and refuses private addresses unless they are listed by IP, even with `network.default: allow`. It limits destinations, not what is sent to them.

Containers share the host kernel. The driver interface MUST allow stronger isolation later without changing roles.

### Room

The memory limits of all sandboxes together may not exceed three quarters of the machine's memory. A sandbox that does not fit is not started, and its tool reports `ToolUnavailable` with both numbers. There is no queue.

### Life of a sandbox

It starts on first use, stops after `idleStop`, and is removed with its agent. A `run` sandbox is removed with the run. Tool server sandboxes follow their [scope](04-tools.md#lifetime-of-a-local-server). Once files are kept on disk, stopping will keep them; removal and host loss will not.

### When limits are hit

| Limit | Result |
|---|---|
| Command timeout | Command killed; the agent sees `CommandTimeout` and partial output |
| Memory | Process killed; the agent sees `OutOfMemory` |
| Disk | Write fails; the agent sees `DiskFull` |
| Blocked network | Connection refused; the agent sees `NetworkDenied` with the host |
| Large output | The first and last parts are returned, and the whole is saved for `file_read` |

### Shared sandboxes

With `mode: run`, agents see each other's files, processes and exposed secrets. Use it only for members you would trust equally. For most collaboration, use a workspace.
