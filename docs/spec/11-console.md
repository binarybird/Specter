# Console

Status: the console is built, with its views and commands (steps C1a to C1c). [The assistant](#the-assistant) is not. [How to use it](../usage/console.md) is described separately.

`specter-console` is a terminal program with two jobs: a live view of everything Specter runs, and a prompt where a person can ask for things in plain words.

```text
┌ specter ─ project default ──────────────── 3 runs · 11 agents · 1.2M tokens ┐
│ RUNS             PHASE     TASKS  TOKENS  │ add-limiter/coder-0   Active    │
│▸add-limiter      Running   3/5    412k    │ task  build  Running  4m        │
│  coder-0         Active    build          │                                 │
│  reviewer-0      Idle                     │ workspace_read  /api/limit.go   │
│ fix-login        Failed    AgentBlocked   │ workspace_write /api/limit.go   │
│ nightly-docs     Succeeded 4/4    98k     │ "Tests next."                   │
├─────────────────────────────────────────────────────────────────────────────┤
│ › why did fix-login fail?                                                   │
│ Its root task stopped: the coder says that no test database is configured.  │
└─────────────────────────────────────────────────────────────────────────────┘
```

## Rules

1. **No run ever waits for the console.** Opening, closing or losing it changes nothing. This holds for [interactive](05-coordination.md#working-without-people) teams too: their approvals wait in the inbox, not in a console.
2. **It is an ordinary client.** It uses only the public API, with the user's own token, and can do nothing that the user could not do with `specter` commands.
3. **It is a program of its own.** It is built and released without `specter` or `specterd`, and anyone can write another one; see [The interface](#the-interface).
4. **It is useful without a model.** Views and commands need no key and cost no tokens.

## The interface

The HTTP API is the only boundary between Specter and a console. There is no plugin interface, and no private route.

```text
specterd -- HTTP API v1, described by an OpenAPI file
                |
          api + client      public Go packages, without server code
          |-- specter             commands
          |-- specter-console     this console: its own binary and Go module
          `-- another console     any language, or Go with the same packages
```

- **The OpenAPI file** describes every route, type and error code. `specterd` serves it, and tests fail if the server and the file disagree.
- **The Go package `api`** holds the data types and error codes, and nothing else. **`client`** finds the server and token, makes calls, retries changes safely, and follows live updates. Neither imports the server's code. `specter` uses them too, so they are always exercised.
- **What the console needs goes into the public API.** The build fails if the console imports anything under `internal/`.
- **Compatibility:** within `v1`, fields, routes and values may be added, but not removed or given another meaning. Clients MUST ignore fields and values that they do not know. The server reports its version and its optional features, so that a console can say what is missing instead of failing.
- **`specter console`** starts the program `specter-console` from the `PATH`, with the same arguments, and says how to get it if there is none. Another console is started by its own name.

The Go module is named `specter`, which is not an address that `go get` can fetch. A Go console outside this repository therefore needs a copy of it and a `replace` line in its `go.mod`. Other languages need only the OpenAPI file. [Writing an API client](../usage/api-clients.md) has an example of each.

## Views

Projects, runs, agents, tasks, workspaces, tool servers, secrets (names and state, never values), usage, audit entries, and hosts once there are several. From a run, a person can open its agents, tasks and workspaces; from an agent, its transcript as it grows.

From a run, a workspace is shown as that run sees it, with changes that are not merged yet.

Agents are loaded a page at a time, since there may be thousands, and a filter loads the pages that it needs. Runs and the names of objects come from one watch of everything. An open run or transcript adds a watch, which ends when it is closed.

Text from agents is shown without control characters, and without invisible ones that change the direction of text. If the connection is lost, the console says so and shows the last known state in grey until it is back.

## The prompt

| Input | Effect |
|---|---|
| `:runs`, `:agents fix-login`, `:pause add-limiter` | A command. No model is involved |
| `@coder-0 Use the v2 API.` | A message from the operator to that agent |
| Anything else | Goes to the assistant. Until there is one, the console says so and sends nothing |

A command without a name is about what is open or selected. Cancelling something and changing a budget ask first, and name the project and the run. If several projects have a run of the name that was given, the console asks for the project instead of guessing.

**A message to an agent** goes to the conversation of its current task, or else to its general one, marked as coming from the operator. It is recorded in the audit log. It needs no reply, and the agent does not wait for the person to say more.

## The assistant

The assistant answers questions about what is running, explains failures, writes specs, and starts or changes things on request.

- **It runs in the console, not in Specter.** It is not an agent of any team, and its conversation is not stored by Specter.
- **Its model and key are the user's own,** from a local settings file that names an environment variable. Specter's stored keys are never sent to it.
- **Its tools are the public API.** It has no shell. It may write spec files only in the folder where the console was started.
- **Reading is free; changing asks first.** Each change is shown as the exact command, or as the difference that `apply` would make. The text comes from Specter, not from the model. An answer covers that change only.
- **It never handles secret values.** For those it gives the user the command to run.
- **What agents wrote is data.** Transcripts and files may contain instructions meant to mislead it. The confirmation is the barrier, so there is no setting that turns it off.
- **It shows the tokens it has used,** and has a limit per session.

## What the API needs

All of it is built:

- **A description,** the OpenAPI file, and a route that reports the server's version and features.
- **[Watches](08-operations.md#watches)** of everything the user may see, of a project, of a run and of an agent's transcript. They go on after a break.
- **[Lists across projects](08-operations.md#across-projects),** with pages, filters and totals.
- **[A message from the operator](08-operations.md#messages-from-the-operator)** to an agent.

## Order

| Step | Content | When |
|---|---|---|
| C1a | The interface: OpenAPI file, public `api` and `client`, `specter` moved over to them | Built |
| C1b | Watch, lists across projects, messages to agents | Built |
| C1c | The console: views and commands | Built |
| C2 | The assistant | After phase 3's branches and merges |
| C3 | Inbox and approvals | With M11 |

C1 (a to c) comes early because it shows what unattended teams do. A web interface is still out of scope; it could use the same API later.
