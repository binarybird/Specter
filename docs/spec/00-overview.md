# Specter specification: overview

Status: draft for review. Target: v1 (`specter/v1alpha1`).

## Purpose

Specter runs teams of specialized AI agents from declarative specs. You describe roles, limits, hierarchy, permitted communication and shared workspaces in YAML. Specter starts the agents, enforces the rules, and keeps the running system matching the spec.

It is written in Go. Agents run as actors on [Ergo](https://github.com/ergo-services/ergo), which also carries messages between hosts.

## Problem

Splitting work across many agents with different roles needs more than a prompt per agent:

- New roles must be quick to define and start, without writing or compiling code.
- Each agent needs its own model, tools, rules, keys, budget and sandbox.
- Who may talk to whom, how, and what happens when a message is refused must be explicit and enforced.
- Authority must be explicit: who may assign, review, pause, stop or create agents.
- Agents need somewhere shared to put work, because messages alone do not support complex collaboration.

## Goals

1. **Spec-driven.** A new role or team is a YAML change, and one team definition can run many times at once.
2. **Enforced, not suggested.** Limits and permissions are applied by the runtime. A prompt cannot override them.
3. **Cheap agents.** Thousands of agents per cluster. An idle agent costs memory only.
4. **Predictable failure.** Every refused, lost or late message has a defined result.
5. **Recoverable.** Agents resume their conversations and tasks after a crash or host loss.
6. **Accountable.** Every action traces to an agent, a task and a spec revision.

## Non-goals for v1

- A workflow language. Teams can declare tasks with dependencies, but not loops or conditions. Beyond that, agents decide, within the rules.
- Autoscaling from load, multiple clusters, or a web UI.
- Isolation between mutually hostile customers. One organization operates a cluster.
- Non-Go agents. The protocol is reserved in [09-extensions.md](09-extensions.md).
- Defining tool logic in YAML. Tools come from MCP servers.
- Hosts other than Linux.
- Running general services or replacing a container orchestrator.

## Anti-goals

Specter has failed, even if it works, if:

- running one useful agent requires learning a dozen resources;
- a rule can be bypassed by persuading a model;
- users must understand Ergo to write a spec;
- it becomes Kubernetes with the nouns changed.

## What we take from Kubernetes

| Idea | Specter |
|---|---|
| Declarative objects with `spec` and `status` | Kept |
| Controllers that reconcile actual with desired state | Kept |
| Watchable API, dry runs, revision checks | Kept |
| Pods, Deployments, ReplicaSets | Dropped: an agent is an actor, and a team run is the unit you start |
| Services and cluster networking | Dropped: agents are addressed by name and governed by message rules |
| Interchangeable replicas | Dropped: agents have identity, memory and a place in a hierarchy |
| Custom resource types | Dropped for v1 |

New here: hierarchy and powers, message rules, tasks, shared workspaces, and token budgets.

## Glossary

- **Agent**: one running, addressable instance of a role.
- **Role**: reusable configuration for a kind of agent.
- **Team**: a reusable definition of members, hierarchy, message rules and workspaces.
- **Run**: one running instance of a team, a `TeamRun`.
- **Member**: a named entry in a team. One member may have several agents.
- **Group**: a named set of members in a team.
- **Task**: a tracked unit of work with an assignee, result and deadline.
- **Turn**: one model call and the handling of its output.
- **Conversation**: an agent's exchange with its model. There is one for each task, plus a general one.
- **Workspace**: shared files, records and artifacts.
- **Tool server**: an MCP server that provides tools, run by Specter or reached remotely.
- **Sandbox**: an isolated environment where commands and local tools run.
- **Host**: a machine running the Specter host daemon and one Ergo node.
- **Epoch**: a number that rises each time an agent is started, used to reject writes from stale copies.
- **Operator**: the human or humans responsible for a project.

## Reading order

1. [Architecture](01-architecture.md)
2. [Resources](02-resources.md)
3. [Agents and sandboxes](03-agents-and-sandboxes.md)
4. [Tools](04-tools.md)
5. [Coordination](05-coordination.md)
6. [Workspaces](06-workspaces.md)
7. [Security](07-security.md)
8. [Audit](07a-audit.md)
9. [Operations](08-operations.md)
10. [Extensions](09-extensions.md)
11. [Roadmap and acceptance](10-roadmap.md)
12. [Console](11-console.md)

## When to use a team

Start with one agent: a team with a single member. It gets the same limits, permissions, workspaces and audit as a larger one. In the [first comparison](10-roadmap.md#phase-0-result), it found as many problems as a team and used fewer tokens.

Add members for a reason:

- **Speed:** the work splits into parts that can run at the same time.
- **Separate permissions:** no single agent should hold every tool, secret or network rule.
- **Independent checking:** whoever checks the work should not be whoever did it.
- **Size:** the job does not fit in one agent's context. This is expected to help, but has not been tested.

When equal members share a job, give them the [work log](06-workspaces.md#work-log).

## Examples

Specter is generic. What a team does comes only from its spec, and nothing in Specter itself may depend on a particular kind of task. The examples exist to test the framework, and they do not define what it is for.

**UX review.** A team of agents uses your own website as visitors would and reports on its user experience. Three visitors (new to the site, on a phone, and using only a keyboard) each try the same goals in a real browser. A checker repeats the problems they report. A lead writes the report. It is one YAML file with no code: [examples/ux-review-team.yaml](examples/ux-review-team.yaml).

**Feature team.** This covers what the first example does not need: code, sandboxes with a shell, review, and merging parallel changes: [examples/feature-team.yaml](examples/feature-team.yaml).

**MUST**, **SHOULD** and **MAY** are requirements in the RFC 2119 sense.
