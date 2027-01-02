# Specter

[![Build](https://github.com/binarybird/specter/actions/workflows/build.yml/badge.svg?branch=main)](https://github.com/binarybird/specter/actions/workflows/build.yml)

Specter is a **spec-driven runtime for one or many specialized AI agents**. You describe agents, authority, communication, tools, secrets, budgets, and shared workspaces in YAML. Specter runs the resulting system, enforces its rules, and recovers its work after failures.

The central rule is: **prompts guide agents; the runtime enforces limits.** A model cannot grant itself a tool, impersonate another agent, bypass a message rule, or exceed its authority.

![A run in the console: two agents review a website while a message is written to one of them](docs/usage/images/run.png)

## What Specter provides

- **Declarative roles and teams.** Reuse a role across teams and run the same team many times with pinned configuration revisions.
- **Explicit authority.** Control who may assign, review, pause, resume, spawn, stop, or cancel work.
- **Governed communication.** Messages are denied by default, with typed content, deadlines, delivery rules, and predictable failures.
- **Tools and isolation.** Agents use MCP tools; commands and local tool servers run in resource-limited, network-controlled sandboxes.
- **Shared work.** Workspaces combine Git-backed files, structured collections, and content-addressed artifacts.
- **Durable execution.** Tasks, conversations, messages, and tool-call state survive crashes and host loss.
- **A live console.** See every run, agent and transcript as it changes, and step in when you want to. No run ever waits for it.
- **Budgets and accountability.** Model use is limited and measured, while audited actions are tied to an actor, task, and configuration revision.

## See it work

Here a small team reviews the user experience of a demo shop. One agent visits it with a desktop browser and another with a phone's, and a lead writes the report.

**Follow any agent.** Its transcript shows each tool that it calls, and what came back:

![A transcript: an agent opens a page, takes a screenshot and reads the page](docs/usage/images/transcript.png)

**Keep the result.** Agents leave files, records and evidence in a shared workspace. This is the lead's report:

![The report: the three changes that would help visitors most, with links to screenshots](docs/usage/images/report.png)

**Know what it took.** Every run shows its tasks, agents, result and the tokens used of its budget:

![The finished run: three of three tasks succeeded, with 187k of 300k tokens used](docs/usage/images/result.png)

## Try it

You need Go 1.25 or later and Git 2.32 or later. This example uses scripted replies, so it costs nothing and needs no account:

```console
$ CGO_ENABLED=0 go build -o bin/ ./cmd/...
$ ./bin/specterd dev --script examples/one-agent/script.yaml
```

In a second terminal, in the same folder:

```console
$ ./bin/specter apply -f examples/one-agent/team.yaml
$ ./bin/specter run hello "Welcome a new member" --follow
```

To watch in the console, build and start it:

```sh
CGO_ENABLED=0 go build -C console -o ../bin/
./bin/specter-console
```

## Learn more

- [Quick start](docs/usage/quick-start.md): the same in more detail, and then with a real model
- [Teams and shared work](docs/usage/teams.md): plans, reviews and workspaces
- [The console](docs/usage/console.md): all views, keys and commands
- [Concepts](docs/usage/concepts.md): roles, teams, runs, tasks and workspaces
- [Writing an API client](docs/usage/api-clients.md): use Specter from your own programs
- [Specification](docs/spec/00-overview.md) and [roadmap](docs/spec/10-roadmap.md): how everything works, what has been tested and what is still to come

Specter is under active development, and its v1 specification (`specter/v1alpha1`) may still change.

## License

[MIT](LICENSE)
