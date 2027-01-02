# Specter

[![Build](https://github.com/binarybird/specter/actions/workflows/build.yml/badge.svg?branch=main)](https://github.com/binarybird/specter/actions/workflows/build.yml)

Specter is a **spec-driven runtime for one or many specialized AI agents**. You describe agents, authority, communication, tools, secrets, budgets, and shared workspaces in YAML. Specter runs the resulting system, enforces its rules, and recovers its work after failures.

The central rule is: **prompts guide agents; the runtime enforces limits.** A model cannot grant itself a tool, impersonate another agent, bypass a message rule, or exceed its authority.

## What Specter provides

- **Declarative roles and teams.** Reuse a role across teams and run the same team many times with pinned configuration revisions.
- **Explicit authority.** Control who may assign, review, pause, resume, spawn, stop, or cancel work.
- **Governed communication.** Messages are denied by default, with typed content, deadlines, delivery rules, and predictable failures.
- **Tools and isolation.** Agents use MCP tools; commands and local tool servers run in resource-limited, network-controlled sandboxes.
- **Shared work.** Workspaces combine Git-backed files, structured collections, and content-addressed artifacts.
- **Durable execution.** Tasks, conversations, messages, and tool-call state survive crashes and host loss.
- **A live console.** See every run, agent and transcript as it changes, and step in when you want to. No run ever waits for it.
- **Budgets and accountability.** Model use is limited and measured, while audited actions are tied to an actor, task, and configuration revision.

## Core concepts

| Concept | Purpose |
|---|---|
| **Role** | An agent's prompt, model, tools, secrets, sandbox, and limits |
| **Team** | Reusable members, hierarchy, message rules, and workspace access |
| **TeamRun** | One isolated running instance of a team |
| **Task** | A tracked unit of work with an assignee, dependencies, review, deadline, and result |
| **Workspace** | Durable shared files, records, and artifacts |
| **ToolServer** | A remote or locally hosted MCP server that provides tools |

Specter is written in Go. Agents are lightweight actors running on [Ergo](https://github.com/ergo-services/ergo), not one process or container per agent. A control plane reconciles desired state and stores durable state in PostgreSQL. Host daemons run agents, model clients, tool gateways, and sandboxes. Git repositories and a blob store hold workspace content.

## Start with one agent

A team is not automatically better than a single agent. Start with a one-member team, which receives the same limits, permissions, workspaces, and audit as a larger one. Add members when you need parallelism, separate permissions, independent checking, or more context than one agent provides.

An early, limited prototype comparison found that the tested team did **not** find more problems than a single agent and used more uncached tokens. Specter's development therefore prioritizes making one agent work well before expanding coordination. See the [phase 0 result](docs/spec/10-roadmap.md#phase-0-result) for the evidence and its limitations.

## Quick start

This runs a one-agent team, and then a larger one, on your machine. You need Go 1.25 or later and Git 2.32 or later; PostgreSQL is downloaded and run for you. In the first examples the agents' replies come from a script, so nothing is spent and you need no account with a model provider. [The last one](#a-real-model) calls a real model.

These examples need no containers. Tool servers that Specter runs itself, such as a browser, also need a [rootless Docker](https://docs.docker.com/engine/security/rootless/).

Build Specter and start it:

```console
$ CGO_ENABLED=0 go build -o bin/ ./cmd/...
$ ./bin/specterd dev --script examples/one-agent/script.yaml
```

Leave it running. In a second terminal, in the same folder, create the team and give it a request:

```console
$ ./bin/specter apply -f examples/one-agent/team.yaml
$ ./bin/specter run hello "Welcome a new member" --follow
```

The first line printed is the run's name, such as `hello-k3x9qa`. Use it in place of `RUN` to see what happened:

```console
$ ./bin/specter agent transcript RUN/greeter-0
$ ./bin/specter usage RUN
$ ./bin/specter audit list --run RUN
```

### A team

The second example is a team that works from a plan. Three agents gather notes at the same time, a checker rejects one of the results and approves the next, and a lead asks a question and writes the summary. Stop `specterd` with Ctrl+C and start it with the other script:

```console
$ ./bin/specterd dev --script examples/small-team/script.yaml
```

Then, in the second terminal:

```console
$ ./bin/specter apply -f examples/small-team/team.yaml
$ ./bin/specter run notes "A marine clock" --param audience=sailors --follow
```

See who did what, and who may message whom:

```console
$ ./bin/specter run show RUN
$ ./bin/specter task show RUN/origins
$ ./bin/specter agent transcript RUN/checker-0
$ ./bin/specter contacts RUN/lead-0
$ ./bin/specter usage RUN
$ ./bin/specter audit list --run RUN
```

A run never waits for you. A task that cannot go on is `Blocked` only while the agent that created it can help; otherwise it fails, and `run show` says why. To help blocked tasks yourself with `specter task resume RUN/TASK "text"`, set `interactive: true` in the team's spec.

### Shared work

In the third example, agents share a workspace. Three equal readers divide a folder of documents among themselves with a work log, so that nobody reads one twice. They save quotations as artifacts and record findings, a checker confirms those, and a lead writes a report. Stop `specterd` and start it with the third script:

```console
$ ./bin/specterd dev --script examples/shared-work/script.yaml
```

Then, in the second terminal, create the team, put the documents in its workspace, and start a run:

```console
$ ./bin/specter apply -f examples/shared-work/team.yaml
$ ./bin/specter workspace push notes examples/shared-work/files
$ ./bin/specter run study "What does the garden need?" --follow
```

See who did what, and read the result:

```console
$ ./bin/specter run show RUN
$ ./bin/specter workspace work notes --run RUN
$ ./bin/specter workspace records notes findings --run RUN
$ ./bin/specter workspace artifacts notes --run RUN
$ ./bin/specter workspace diff notes --run RUN
$ ./bin/specter workspace cat notes /reports/summary.md --run RUN
```

A run works on its own copy. What you push reaches the runs that start after it.

### A real model

Without a script, `specterd` calls the providers that your endpoints name. You need an API key from your provider. Stop `specterd` and start it again:

```console
$ ./bin/specterd dev
```

Then, in the second terminal, create the team, give it your key, and start a run:

```console
$ ./bin/specter apply -f examples/first-model/team.yaml
$ ./bin/specter secret set model-provider apiKey
$ ./bin/specter run first "Explain to a child why the sea has tides" --follow
$ ./bin/specter usage RUN
```

`secret set` asks for the key and does not show it. Specter stores it encrypted, and never prints it or shows it to an agent. Each run of this team ends at 20,000 tokens. A reply that is already under way when it gets there still counts, so a run can go somewhat over.

The example uses Anthropic's API. For a provider with an OpenAI-compatible API, change these lines in `team.yaml`, with your provider's address, the model's name and the size of its context window:

```yaml
# in the ModelEndpoint
  provider: openai-compatible
  url: https://api.example.com/v1
  models:
    - {name: MODEL, contextWindow: 128000}
# in the Role
  model: {endpointRef: models, name: MODEL}
```

Everything is kept in `.specter/`. If `specterd` is stopped, or killed, during a run, start it again and the run continues.

## Watch it in the console

`specter-console` is a live view of everything that Specter runs, in the terminal. It is a program of its own. Build it, and start it in the folder where `specterd` runs:

```sh
CGO_ENABLED=0 go build -C console -o ../bin/
./bin/specter-console
```

```text
specter  all projects  1 running · 2 agents active · 510k tokens               ● live
Runs (3)
 RUN                PHASE                 TASKS  TOKENS  AGE │ feature-k3x9qa
 feature-k3x9qa     Running                 3/5    412k   4m │ Running
 study-xh2zsf       Succeeded               5/5    6.2k   2h │
 notes-b7q2md       Failed: BudgetExceeded  2/5     92k   3h │ team      feature
                                                             │ tasks     3 of 5 ended
Enter open · ↑↓ move · / filter · : command · ? help · q quit
```

- **Look:** open a run to see its tasks, agents, escalations and result, then an agent to follow its transcript as it grows. Workspaces, tool servers, secrets (never their values), usage and the audit log have views too.
- **Step in:** `:run TEAM REQUEST` starts a run. `:pause`, `:resume`, `:cancel` and `:budget` act on what is open or selected, and `@coder-0 Use the v2 API.` tells an agent something.
- **Leave:** nothing stops. If `specterd` goes away, the console says so and goes on once it is back.

[The console](docs/console.md) explains all keys and commands. It uses only the public API, so you can also [write your own](docs/api-clients.md).

## Examples

Specter is task-agnostic; these examples exercise the framework rather than define its only uses:

- [UX review team](docs/spec/examples/ux-review-team.yaml) — several browser-using visitors, an independent checker, and a lead producing a report.
- [Feature team](docs/spec/examples/feature-team.yaml) — research, coding, review, sandboxes, and merging parallel changes.

## Project status and documentation

The v1 specification (`specter/v1alpha1`) is under active development. The [specification overview](docs/spec/00-overview.md) explains the goals, non-goals, and reading order. The [roadmap and acceptance scenarios](docs/spec/10-roadmap.md) record what has been tested and what remains to be built.

## License

[MIT](LICENSE)
