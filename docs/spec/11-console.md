# Console

Status: design for review. Nothing here is built yet.

`specter console` is a terminal program with two jobs: a live view of everything Specter runs, and a prompt where a person can ask for things in plain words.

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
3. **It is useful without a model.** Views and commands need no key and cost no tokens.

## Views

Projects, runs, agents, tasks, workspaces, tool servers, secrets (names and state, never values), usage, audit entries, and hosts once there are several. From a run, a person can open its agents, tasks and workspaces; from an agent, its transcript as it grows.

Lists show a page at a time and are filtered by the server, since there may be thousands of agents. Text from agents is shown without control characters.

## The prompt

| Input | Effect |
|---|---|
| `:runs`, `:agents fix-login`, `:pause add-limiter` | A command. No model is involved |
| `@coder-0 Use the v2 API.` | A message from the operator to that agent |
| Anything else | Goes to the assistant |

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

- **Watch,** as described in [Operations](08-operations.md#api): changes as server-sent events that can be resumed by revision, for a run, a project, or everything the user may see. Today `--follow` asks again every 0.3 seconds.
- **Lists across projects,** with pages, filters and totals.
- **A transcript that can be followed.** Opening it writes one `transcript.read` entry; what arrives while it stays open adds none.
- **A message from the operator** to an agent, with the action `operator.messaged`.

## Order

| Step | Content | When |
|---|---|---|
| C1 | Watch, views, commands, messages to agents | After M7 |
| C2 | The assistant | After phase 3's branches and merges |
| C3 | Inbox and approvals | With M11 |

C1 comes early because it shows what unattended teams do. A web interface is still out of scope; it could use the same API later.
