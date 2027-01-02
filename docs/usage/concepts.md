# Concepts

| Concept | Purpose |
|---|---|
| **Role** | An agent's prompt, model, tools, secrets, sandbox, and limits |
| **Team** | Reusable members, hierarchy, message rules, and workspace access |
| **TeamRun** | One isolated running instance of a team |
| **Task** | A tracked unit of work with an assignee, dependencies, review, deadline, and result |
| **Workspace** | Durable shared files, records, and artifacts |
| **ToolServer** | A remote or locally hosted MCP server that provides tools |

## How it runs

Specter is written in Go. Agents are lightweight actors running on [Ergo](https://github.com/ergo-services/ergo), not one process or container per agent. A control plane reconciles desired state and stores durable state in PostgreSQL. Host daemons run agents, model clients, tool gateways, and sandboxes. Git repositories and a blob store hold workspace content.

## What is enforced

The central rule is: **prompts guide agents; the runtime enforces limits.** A model cannot grant itself a tool, impersonate another agent, bypass a message rule, or exceed its authority.

The specification explains each part: [resources](../spec/02-resources.md), [agents and sandboxes](../spec/03-agents-and-sandboxes.md), [tools](../spec/04-tools.md) and [coordination](../spec/05-coordination.md).
