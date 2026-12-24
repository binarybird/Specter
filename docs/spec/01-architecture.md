# Architecture

## Components

```text
 specter CLI ──HTTPS──▶ Control plane ─────────▶ PostgreSQL  objects, messages,
                        ├─ API servers (several)             conversations, records
                        ├─ controllers, scheduler (one)
                        ├─ workspace service ───▶ Git repositories
                        └─────────┬─────────────▶ Blob store  artifacts, large outputs
                                  │ mTLS
                       ┌──────────┴─────────┐
                       ▼                    ▼
                    Host A ◀════Ergo═════▶ Host B
                    ├─ agent actors (many), each driving an engine
                    ├─ message router
                    ├─ tool gateway ──▶ remote MCP servers
                    ├─ model clients ─▶ model APIs
                    └─ sandbox manager ─▶ agent sandboxes, local tool servers
```

| Component | Responsibility |
|---|---|
| **API servers** | Authentication, validation, policy checks, and every read or write of durable state. Stateless; run several |
| **Controllers** | Compare specs with status and create, move or stop agents. One active at a time |
| **Scheduler** | Choose a host for each agent. Runs with the controllers |
| **Workspace service** | Own Git repositories; merge and check changes |
| **Host daemon** | Run one Ergo node, its agents, router, tool gateway, model clients and sandboxes |
| **PostgreSQL** | The only authority for durable state, apart from file contents |
| **Blob store** | Files stored by hash: S3-compatible, or a local directory on a single host |
| **CLI** | The main user interface |

One binary, `specterd`, runs as `control`, `host`, or both (`specterd dev` for a laptop).

### Agents and engines

An agent actor owns identity, inbox, tasks and policy. The part that decides what to do next is its **engine**. The built-in engine runs a model loop. It MUST use the same internal interface that a future [external agent](09-extensions.md#external-agents) will use, with no private shortcuts. This keeps that interface honest from the first phase.

## Division of work with Ergo

Ergo is an implementation detail that never appears in user specs. These claims were checked against the v3.3.0 source and docs (tag `v1.999.330`).

| Ergo provides | How Specter uses it |
|---|---|
| Lightweight processes with mailboxes | One actor per agent |
| Monitors that report when an actor ends | Noticing a crashed agent actor, which the host daemon then restarts |
| Cross-node sends, with optional confirmation | Carrying agent messages between hosts |
| Sender PIDs whose node is set by the receiving side from the connection | Checking which host a message came from |
| Static routes, consulted before discovery | Host-to-host routing supplied by the control plane |
| TLS and mutual TLS | Encrypting and authenticating host links |

| Ergo does not provide | Specter's answer |
|---|---|
| Desired state, placement, recovery on another host | Control plane |
| Durable messages (confirmation means "reached the mailbox") | Messages stored in PostgreSQL |
| CPU or memory limits per process | Work needing limits runs in sandboxes |
| Restart backoff | Host daemon applies its own |
| Exclusive leadership across a network split | PostgreSQL lease with epochs |
| Per-agent authorization | Policy checks by the API server and receiving host |

Ergo is used behind a small internal interface: start and stop an actor, send to an agent, report a lost peer. Nothing else in Specter imports it.

### Rules for using Ergo

1. **Callbacks must return quickly.** Ergo's `Call` blocks the actor, and `Kill` cannot interrupt a running callback. Model, tool and database work MUST run outside the callback and return its result as a message. This keeps every agent cancellable.
2. **Host nodes MUST turn off remote spawn, remote application start and proxying.** The first two and proxy accept are on by default. Hosts start agents only from assignments they receive from the control plane.
3. **Cross-host payloads MUST use one versioned byte envelope.** Ergo's encoding is strict about type changes by default, which would break rolling upgrades.
4. **Every host MUST receive the same explicit cookie.** An empty one becomes random. The cookie is not treated as authorization; see [Security](07-security.md).
5. **Mailboxes MUST have a size limit.** They are unlimited by default.
6. **Secrets MUST NOT be placed in Ergo process environments,** which can be exposed through inspection and inheritance.
7. **Do not use all-for-one or rest-for-one supervisors.** In v3.3.0, if a later child is disabled when an earlier one restarts, the supervisor never leaves its starting mode, and refuses to add, enable or disable children from then on (`act/supervisor_arfo.go`, `childStarted`). A test reproduced this. The host daemon restarts agents itself, so it does not need them.

## State

**PostgreSQL is the authority.** Actors hold working copies. An agent can be rebuilt on any host from stored state.

- Every object has a `revision`. Writes with a stale revision fail.
- An agent's conversations, inbox position and pending tool calls are committed at each step of a turn.
- Each start of an agent gets a higher **epoch**. Every write from an agent carries its epoch, and older epochs are rejected.

**Hosts never connect to the database.** They use the API servers over mutual TLS. The API server checks that each agent named in a request is assigned to the host making it. The database schema can then change without touching hosts, and a compromised host is held to its own agents.

API servers are stateless and all active. Only the controllers need a single leader, held through a database lease with its own epoch.

| Down | Effect |
|---|---|
| One API server | None; hosts use another |
| Controllers | Agents continue. New runs, placement and host recovery wait |
| All API servers, or PostgreSQL | Agents finish the step in hand, then pause until it returns |

The last row is the cost of this choice, so production clusters SHOULD run at least two API servers and a highly available PostgreSQL.

### Changes that span stores

Git repositories and the blob store cannot join a PostgreSQL transaction. One rule removes the ambiguity: **a file exists only once PostgreSQL refers to it.**

1. Write the content first: Git objects or a blob, both named by their hash.
2. In one transaction, record the reference and its audit entry. For a merge or publish, this moves the branch's commit in PostgreSQL, provided that it still has the expected old value.
3. Update the Git branch to match. PostgreSQL is the authority; the Git branch is a copy.

| Crash after | State | Recovery |
|---|---|---|
| Step 1 | Nothing has happened | Try again. Unreferenced content is deleted after 7 days |
| Step 2 | It has happened and is audited | The workspace service sets the Git branch from PostgreSQL before serving the repository |

This covers merges, publishing, artifacts, saved tool results and audit blobs. All reads resolve a branch through PostgreSQL, so none sees a change before it is committed.

Actions outside Specter cannot work this way. Tool calls therefore record their start first and may end as [unknown](03-agents-and-sandboxes.md#uncertain-tool-calls). Host actions, such as starting a sandbox, are repeated by controllers until the reported state matches.

## Placement

The scheduler filters hosts, then prefers the least loaded. It considers:

- free agent slots on the host;
- free sandbox CPU, memory and disk, using each `SandboxProfile` as the reservation;
- required host labels;
- capacity for the local tool servers a role may use;
- shared sandboxes and `run`-scoped local tool servers, whose agents MUST be placed on the same host.

An agent that fits nowhere stays `Pending` with a reason. v1 does not evict running agents to make room.

## Host loss

1. A host renews its lease through an API server every 5 seconds.
2. After 45 seconds without a renewal, the host stops starting turns and tool calls and freezes its sandboxes.
3. After 60 seconds, the control plane marks the host `Lost` and raises the epoch of each affected agent.
4. Agents are placed again and resume from their last committed step.
5. If the host returns, it unfreezes sandboxes whose agents still have the same epoch and destroys the rest.

A host cannot tell an outage of the control plane from its own isolation, so it freezes in both cases. After a wider outage, no host is marked `Lost` until renewals have been possible again for 60 seconds. These times favor riding out short interruptions over fast recovery, and can be configured.

The gap between steps 2 and 3 limits overlap. Epochs protect Specter's own state. They cannot undo external effects, so uncertain tool calls follow the rules in [Agents and sandboxes](03-agents-and-sandboxes.md#uncertain-tool-calls).

## Trust boundaries

| Zone | Trusted with | Not trusted with |
|---|---|---|
| Control plane | Everything | - |
| Host daemon | Secrets and state of agents assigned to it | Other hosts' agents or secrets |
| Model output | Nothing: every action is checked | - |
| Sandbox | Its mounts and granted secrets | Host, control plane, model keys, other sandboxes |
| Tool and message content | Nothing: treated as data | - |

## Scale targets

These are design targets to be measured, not results.

| Quantity | Target |
|---|---|
| Agents per cluster | 5,000 |
| Agents per host | 500, mostly idle or awaiting a model |
| Hosts | 50 |
| Active sandboxes per host | Bounded by reserved resources, typically 20 to 50 |
| Message acceptance to recipient inbox, p99 | 250 ms |

Model rate limits will usually bind first: 1,000 agents each taking one turn a minute need 1,000 requests a minute. `ModelEndpoint` limits are therefore shared across the cluster, and agents wait their turn fairly.

## Alternatives considered

**One process or container per agent.** Strong isolation and familiar tools, but thousands of agents that mostly wait on model calls would each carry process overhead. Rejected. Isolation applies where untrusted work runs, in sandboxes.

**Agents compiled as Go code.** Flexible, but each new role would need a build and a rollout, which defeats a spec-driven system. Rejected as the main path.

**Running on Kubernetes.** Its operators could manage hosts, but it offers nothing for hierarchy, message rules, budgets or conversation state. Specter does not depend on it. Specter hosts MAY be run on it.

**etcd for state.** Good for small objects, poor for conversations and messages. We would need a second database anyway. PostgreSQL alone is simpler.

**etcd or Saturn for host discovery.** Ergo's docs recommend etcd to about 50 to 70 nodes and Saturn beyond. The control plane already knows every host, so static routes avoid a second registry. If spike S2 fails, use Saturn.

**Hosts using the database directly.** Agents would survive a control plane outage, but every host would depend on the schema, and database rules would have to confine a compromised host. Several API servers give most of the resilience without that. Rejected.

**Ergo messaging without storage.** Faster, but messages would vanish on a crash. Kept only for messages marked `ephemeral`.
