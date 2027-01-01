# Resources

## Common shape

```yaml
apiVersion: specter/v1alpha1
kind: Role
metadata:
  name: coder            # lowercase letters, digits and hyphens; 63 characters at most
  project: demo          # default: "default"
  labels: {area: api}    # optional, for selection
spec: {}                 # what you want
status: {}               # what is true now; written only by Specter
```

The server adds `metadata.uid`, `revision`, `createdAt` and `updatedAt`.

- `project` groups objects and user permissions. References resolve within the project.
- Unknown fields are errors, so typos do not pass silently.
- `apply` replaces the whole `spec`. Omitted fields take their defaults. `--if-revision` guards against overwriting someone else's change.
- An `apply` of several objects is one transaction: all are accepted or none.
- An object still referenced by another cannot be deleted. The error lists the referrers.
- Durations look like `30s`, `10m`, `4h`, `90d`. Sizes look like `512Mi`, `4Gi`.
- Definitions keep immutable past revisions, so any agent's exact configuration can be recovered. A revision is deleted only when it is not the current one, no run uses it, and no retained [configuration snapshot](07a-audit.md#configuration-snapshots) names it.

Every `status` has `observedRevision` and `conditions` (`type`, `status`, `reason`, `message`, `since`).

## Kinds

| Group | Kinds |
|---|---|
| **Definitions**: describe, start nothing | `Role`, `Team`, `RuleSet`, `ToolServer`, `SandboxProfile`, `ModelEndpoint` |
| **Running work** | `TeamRun`, `Task`, `Agent` (read-only) |
| **Data** | `Workspace`, `Secret` |
| **Integration** | `PolicyHook`, `EventSink` |
| **Cluster** | `Project`, `Host`, `User`, `AccessGrant`, `Token` |

The smallest useful setup is a `Secret`, `ModelEndpoint`, `Role`, `Team` and `TeamRun`.

## Role

| Field | Default | Meaning |
|---|---|---|
| `description` | required | Shown to teammates so they know whom to ask |
| `prompt.text` or `prompt.fromWorkspace` | required | Role instructions, inline or from a workspace path at a fixed commit |
| `model.endpointRef`, `model.name` | required | Model to use |
| `model.effort` | provider default | Passed to the provider adapter, which validates it for that model |
| `model.parameters` | `{}` | Provider-specific settings, added to each request. For `anthropic`, only settings the adapter knows; for `openai-compatible`, anything except what Specter sets itself |
| `ruleSets` | `[]` | Rule sets to include |
| `tools` | `[]` | `{serverRef, allow}`; `allow` lists tool names, and `["*"]` must be written explicitly |
| `toolRules` | `[]` | Rules on individual calls, including built-in tools; see [Tools](04-tools.md#tool-rules) |
| `sandbox` | none | `{profileRef, mode}`; see below |
| `secrets` | `[]` | `{secretRef, exposeAs}`: secrets placed in the agent's sandbox; see [Delivering a secret](#delivering-a-secret) |
| `budget` | none | Limit for **each task** the agent works on |
| `maxConcurrentTasks` | `1` | Tasks one agent may work on at a time |
| `context` | `{compactAt: 0.8}` | Fraction of the context window at which a conversation is [summarized](03-agents-and-sandboxes.md#summaries), from 0.2 to 0.9 |
| `restart` | `{maxRestarts: 5, window: 10m}` | Crash limits |
| `placement.hostLabels` | `{}` | Labels a host must have |
| `runtime` | `builtin` | `external` is reserved and rejected in v1 |

`sandbox.mode` is `agent` (one each) or `run` (shared by agents in the run using the same profile and mode). Omitting `sandbox` gives the agent no shell or file system.

Roles do not inherit from each other. Share text through `RuleSet`. A team may override `model`, `budget` and `placement` per member. It cannot add tools or secrets, so a role's reach is visible in one place.

## Team

A `Team` is a reusable definition. Applying one starts nothing.

| Field | Default | Meaning |
|---|---|---|
| `entrypoint` | - | Member that receives the run's task; its count must be 1 |
| `plan[]` | `[]` | Fixed tasks with dependencies; see [Coordination](05-coordination.md#plans). A team needs `entrypoint`, `plan`, or both |
| `interactive` | `false` | Whether a run may wait for a person; see [Working without people](05-coordination.md#working-without-people) |
| `members[]` | required | `{name, roleRef, count, overrides}` |
| `members[].count` | `1` | A number, or `{initial, max}` if agents may be spawned |
| `groups[]` | `[]` | `{name, members}` |
| `hierarchy[]` | `[]` | `{supervisor, over, powers}` |
| `messageTypes[]` | `[]` | `{name, schema}` in JSON Schema; `text` is built in |
| `topics[]` | `[]` | `{name, messageType}` |
| `communication` | deny all | `{allow, deny, limits, onFailure}`; see [Permission rules](05-coordination.md#permission-rules) and [Failure policy](05-coordination.md#policy) |
| `noDirectPath[]` | `[]` | Members that must have no direct path between them |
| `exports[]` | `[]` | Members that other teams may contact, and how |
| `workspaces[]` | `[]` | `{workspaceRef, isolation, access}` |
| `parameters[]` | `[]` | `{name, description, default}`; one without a `default` must be set by each run |
| `runBudget` | none | Default limit for each run |
| `maxConcurrentRuns` | none | Further runs wait as `Pending` |

Member and group names share one namespace within a team. `operator` and names starting with `topic:` or `service:` are reserved.

## TeamRun

One running instance of a team, with its own agents, conversations, sandboxes, budget and, by default, its own copy of workspace contents. Runs of the same team do not see or affect each other.

| Field | Default | Meaning |
|---|---|---|
| `teamRef` | required | A team, optionally at a revision: `feature-team@4` |
| `mode` | `task` | `task` ends with its task; `service` stays up and accepts many tasks |
| `task` | required for `task` mode | The root task: `input`, `resultSchema`, `deadline` |
| `parameters` | `{}` | Values for the team's parameters |
| `budget` | the team's `runBudget` | Limit for everything in the run |
| `workspaces` | `[]` | `{name, use}`: substitute a different workspace for one the team names |
| `onSuccess` | `keep` | `publish` merges the run's files into `main` |
| `paused` | `false` | Stops new turns for every agent in the run |

```text
Pending ─▶ Running ◀─▶ Paused
              └─▶ Succeeded | Failed | Cancelled
```

- A run **pins** the revisions of its team and everything the team refers to. Later edits affect new runs only. `specter run update` moves a run to newer revisions.
- When a run ends, its agents and sandboxes are removed. Its transcripts, workspace branch, records and artifacts remain for the retention period.
- `service` runs have no root task or deadline and suit shared teams that others consult. They SHOULD use `Project` budgets with a period, since a lifetime limit would eventually stop them.
- Apart from `paused`, `budget` and the pinned revisions, a run's `spec` cannot change after creation.

### Parameters

Parameters are ordinary, visible text, such as a site address. `{{param.NAME}}` works in the run's `task.input.text` and in the `input` of planned tasks. They are filled in once, when the run is created, and the inserted text is not searched for further templates.

Parameters cannot hold secrets. They also cannot be used in network rules, tools or access settings. Otherwise someone allowed only to start a run could widen what its agents can reach.

`status` reports the root task, agents by state, budget used, open tasks and failed deliveries.

## Task

The root task comes from the `TeamRun`. Agents create the rest. Users may add tasks to a `service` run.

| Field | Default | Meaning |
|---|---|---|
| `run` | required | The run it belongs to |
| `name` | required | Unique in the run. `root` is the run's own task; no other may have that name, even in a team without an entrypoint |
| `assignee` | the entrypoint | `{member}` or `{agent}` |
| `input` | required | `{text, data, files}`; `files` are workspace references |
| `dependsOn[]` | `[]` | Tasks in the same run that must succeed first; their results are added to the input |
| `onDependencyFailure` | `fail` | `run` starts the task anyway and includes the errors |
| `priority` | `0` | Higher starts first |
| `resultSchema` | none | JSON Schema that the result must satisfy |
| `review` | none | `{by, maxRounds}`; `maxRounds` defaults to 3 |
| `deadline` | the parent's, or `24h` | Time from creation to forced failure |
| `budget` | none | Limit for this task and its subtasks |
| `parent` | set by Specter | Task that created this one |

```text
Pending ─▶ Queued ─▶ Running ─▶ InReview ─▶ Merging ─▶ Succeeded
(waiting on          ▲  │ ▲         │           │
 dependencies)       │  ▼ └─────────┴───────────┘ rejected, conflict or failed check
                    Blocked
Any unfinished state ─▶ Failed | Cancelled
```

- `InReview` and `Merging` are skipped when they do not apply. `Merging` is described in [Workspaces](06-workspaces.md#merging).
- `Blocked` means that the task cannot go on without help, an approval, or its failed agent. A task that only waits for its subtasks stays `Running`. Unless the team is `interactive`, a task is `Blocked` only while the agent that created it can still help; otherwise it [fails at once](05-coordination.md#working-without-people).
- `status.reason` is always one of Specter's own words. What an agent says when it blocks its task is untrusted text, so it is kept apart in `status.note`, with the reason `AgentBlocked`.
- A message to the task's conversation resumes it, as does `specter task resume RUN/TASK "text"`. The exceptions are a limit that is fixed for the run, where only cancelling helps, and a failed agent, which must be resumed itself.
- Whoever created a task is told when it succeeds, fails, is cancelled by someone else, or blocks.
- Dependency cycles are rejected.
- Cancelling a task cancels its subtasks. When a task fails, its unfinished subtasks end with the same phase and reason.
- Agents may make a subtask depend only on other subtasks of the same task.
- A subtask's budget is taken from its parent's remaining budget.
- A task cannot succeed while it has unfinished subtasks.
- A task's `spec` is immutable. Cancel and recreate to change it.

### Queues

A task assigned to a member goes to an agent with spare capacity, choosing the one with the fewest open tasks. If none has capacity, it stays `Queued`, ordered by priority and then age. A task assigned to a particular agent waits for that agent. A supervisor with `spawn` is told when tasks have waited over 1 minute and the member is below its maximum.

A `Blocked` task still counts toward `maxConcurrentTasks`. A task at rest that has unfinished subtasks does not. This prevents a lead from being locked up by the work it delegated.

## Workspace

| Field | Default | Meaning |
|---|---|---|
| `files.maxSize`, `files.maxFileSize` | `5Gi`, `50Mi` | Limits |
| `files.import` | none | `{url, ref, auth}`: copy a Git repository once, at creation |
| `files.mergeOn` | `commit` | `commit`, `taskSuccess` or `explicit` |
| `files.checks[]` | `[]` | `{name, profileRef, command, timeout}`: must pass before a merge |
| `collections[]` | `[]` | `{name, schema, guarded}`; `format: specter-artifact` marks an artifact reference, and `guarded` lists fields only members with `write` may set |
| `retention` | `{runs: 30d, artifacts: 90d}` | How long finished runs' data is kept |

Behavior is in [Workspaces](06-workspaces.md). Until phase 3, `files.import`, `files.checks` and any `mergeOn` but `commit` are refused with `NotYetSupported`. Deleting a non-empty workspace needs `--delete-data`.

## SandboxProfile

| Field | Default | Meaning |
|---|---|---|
| `driver` | `container` | `microvm` is reserved |
| `image` | required | OCI image. A tag is resolved to a digest at first use, and stays that way for the revision of the profile. To move to a newer image, change the profile. Until registry logins are supported, pull private images by hand first |
| `resources` | required | `cpu`, `memory`, `disk`, `pids`, all enforced; optional `shm`. `disk` is the limit of each writable folder. While files are kept in memory, it may not exceed `memory` |
| `network.default` | `deny` | `allow` permits public addresses only, and must be chosen explicitly |
| `network.allow[]` | `[]` | `{host, port}` |
| `limits.commandTimeout` | `5m` | Per command |
| `limits.idleStop` | `15m` | Stops an unused sandbox |
| `env` | `{}` | Non-secret variables |

## ToolServer

An MCP server: either `remote`, which Specter calls, or `local`, which Specter runs. Exactly one must be set. See [Tools](04-tools.md).

| Field | Default | Meaning |
|---|---|---|
| `remote.url`, `remote.auth` | - | Called by the host, never by a sandbox. `auth` takes `secretRef` or `headers` |
| `local.profileRef` | required for `local` | Image, resources and network |
| `local.command`, `local.args` | the image's | What to run |
| `local.protocol` | `stdio` | `stdio` or `http` (with `local.port`) |
| `local.scope` | `task` | One server per `task`, `agent` or `run` |
| `local.secrets` | `[]` | `{secretRef, exposeAs}`; see [Delivering a secret](#delivering-a-secret) |
| `local.checkout` | `none` | `read` or `write` access to the calling task's workspace checkout |
| `local.artifacts` | none | Directory whose new files become workspace artifacts |
| `tools[]` | `[]` | `{name, effect, onUncertain, timeout}` |
| `parallelCalls` | `1` if `local`, `8` if `remote` | Calls one server instance handles at a time. Keep `1` for anything with state, such as a browser |
| `startTimeout` | `1m` | Time allowed to become ready, without downloading the image |
| `pinDefinitions` | `true` | Disable a tool if its description or inputs change |

These are refused with `NotYetSupported` until they are built: `local.checkout` in phase 3, and `local.protocol: http`, a `local.scope` other than `task`, `parallelCalls`, and `onUncertain: operator` in phase 2. Calls in one conversation run one at a time.

Three properties of a tool matter, and each has one job:

| Property | Set by | Used for |
|---|---|---|
| **Changes something?** | `effect`: `read` or `write`. Unlisted tools are `write` | Auditing in full, and running one at a time |
| **Safe to repeat?** | `onUncertain`; defaults to `retry` for `read` and `report` for `write` | Recovery. Set `retry` on a `write` tool that is safe to repeat, or `report` on a `read` tool that is not |
| **Sends data out?** | Worked out by Specter: every `remote` server, and any `local` one whose profile allows network access | Recording that data left, whatever the `effect` |

Mark a tool `read` only if it changes nothing, including the state of its own server. Moving a browser to a new page is a `write`.

## ModelEndpoint

| Field | Default | Meaning |
|---|---|---|
| `provider` | required | `anthropic` or `openai-compatible` in v1 |
| `url` | provider default | Base URL. Required for `openai-compatible`, for example `https://api.example.com/v1` |
| `auth.secretRef` | none | API key |
| `models[]` | required | `{name, contextWindow, images}`. `images: true` says that the model accepts images. Both may be left out for Claude models that Specter knows |
| `limits` | none | `concurrentRequests`, `requestsPerMinute`, `tokensPerMinute`, cluster-wide |

Specter takes addresses and keys only from these objects, never from environment variables of the host. A provider that redirects a request is not followed, because the key would go along.

| The call | What happens |
|---|---|
| Overload, server error, timeout, or a reply that stops halfway | Tried again for up to 10 minutes, waiting as long as the provider asks |
| Rejected key, no money or quota left, unknown model, bad request | The agent pauses at once with `ModelError` and the provider's message |
| The model declines, or its provider filters the reply | The task is `Blocked` with `ModelRefused` |
| The conversation does not fit | It is [summarized](03-agents-and-sandboxes.md#summaries) |

Nothing of an unfinished reply is kept, and none of its tool calls run.

## RuleSet

`text` (required) and `order` (default `100`). Lower `order` appears first, then by name. Rule sets shape model behavior; they are not enforcement.

## Secret

A secret holds sensitive values and can build new ones from them.

```yaml
apiVersion: specter/v1alpha1
kind: Secret
metadata: {name: orders-db}
spec:
  keys: [user, password]           # stored; set with `specter secret set`
  values: {host: db.internal}      # not sensitive; visible here
  derived:                         # built only when used
    url: "postgres://{{user | urlencode}}:{{password | urlencode}}@{{host}}/orders"
    basicAuth: "Basic {{concat(user, ':', password) | base64}}"
    config: '{"user": {{user | json}}, "password": {{password | json}}}'
```

| Field | Default | Meaning |
|---|---|---|
| `keys` | required | Names of stored values. They are write-only: set through a separate API call and never returned |
| `values` | `{}` | Plain values for use in templates |
| `derived` | `{}` | Templates, by key name |
| `usableBy` | any object in the project | Objects that may refer to this secret |

A `secretRef` is `{name, key}`. The key may be stored or derived, and the consumer cannot tell which. Entries in `values` cannot be referenced on their own. Names are letters, digits and underscores, not starting with a digit, and are unique across all three fields.

`usableBy` optionally lists the only objects that may refer to the secret, as `[{kind: ModelEndpoint, name: anthropic}]`. When it is set, only an `admin` may change the list **or the listed objects**. Otherwise an editor could, for example, point the endpoint at another address and collect the key. Set it on any valuable secret.

Secrets are not pinned by runs, so rotated values and corrected templates reach running work. Removing a stored key deletes its value, and is refused while anything refers to the key or a derived key that uses it.

### Secret templates

| Form | Result |
|---|---|
| `{{name}}` | The value of a key in `keys` or `values` |
| `{{concat(a, ':', b)}}` | Values and quoted text joined together |
| `{{... \| urlencode}}` | Percent-encoded, for any part of a URL |
| `{{... \| base64}}`, `{{... \| base64url}}` | Encoded with padding |
| `{{... \| json}}` | A quoted and escaped JSON string |
| `{{'{{'}}` | A literal `{{` |

- There is nothing else: no conditions, loops, file access or environment access.
- A template uses only its own secret. To combine credentials, store them in one secret.
- A derived key cannot refer to another derived key.
- Results are limited to 64 KiB.
- Templates are visible in the spec, so they MUST NOT contain sensitive text. `specter lint` warns about text that looks like a credential.

### Delivering a secret

Every consumer uses the same forms:

| Destination | Form | Used by |
|---|---|---|
| File in a sandbox | `{secretRef, exposeAs: {file: /secrets/db-url}}` | `Role.secrets`, `ToolServer.local.secrets` |
| Environment variable in a sandbox | `{secretRef, exposeAs: {env: DATABASE_URL}}` | The same |
| HTTP headers sent by Specter | `auth: {headers: [{name: X-Api-Key, secretRef: ...}]}` | `ToolServer.remote`, `PolicyHook`, `files.import` |
| Bearer token | `auth: {secretRef: ...}`, short for an `Authorization: Bearer` header | The same |
| Model provider | `auth: {secretRef: ...}`; the provider adapter chooses the header | `ModelEndpoint` |

`exposeAs` takes exactly one of `file` and `env`. Files are read-only, readable only by the sandbox user, and held in memory. Their path MUST be absolute and outside workspace mounts and artifact directories, so that a secret is not committed or published by accident. A header value containing a line break is refused.

Secrets cannot be used in prompts, task inputs, messages, parameters, tool arguments or `SandboxProfile.env`.

```yaml
# The same secret, used in two different ways
kind: ToolServer
spec:
  local:
    secrets:
      - {secretRef: {name: orders-db, key: url}, exposeAs: {env: DATABASE_URL}}
---
kind: ToolServer
spec:
  remote:
    url: https://reports.example.com/mcp
    auth:
      headers: [{name: Authorization, secretRef: {name: orders-db, key: basicAuth}}]
```

## Project

| Field | Default | Meaning |
|---|---|---|
| `quota` | none | `runs`, `agents`, `sandboxes`, `cpu`, `memory`, `workspaceStorage`, `auditStorage` |
| `budget` | none | See [Budgets](#budgets); may have a `period` |
| `transcripts.retention` | `90d` | After a run ends. Includes messages and tool results |
| `audit.retention` | `365d` | See [Audit](07a-audit.md#retention-and-backup) |

A project can be deleted only when it has no active runs, and only with `--delete-data`. Its audit entries remain.

## Host

Created when a host joins, and maintained by its daemon apart from `spec`.

| Field | Default | Meaning |
|---|---|---|
| `spec.labels` | `{}` | For `placement.hostLabels`. Set by an administrator, not by the host |
| `spec.unschedulable` | `false` | Accept no new agents; set by `drain` |
| `spec.maxAgents` | `500` | |
| `status.phase` | | `Ready`, `Draining`, `Lost` or `Removed` |
| `status.capacity`, `status.reserved` | | CPU, memory, disk and agent slots |
| `status.version`, `status.leaseExpires`, `status.certificate` | | The certificate's fingerprint and expiry, not its key |

## User, AccessGrant and Token

```yaml
apiVersion: specter/v1alpha1
kind: AccessGrant
metadata: {name: alice-demo}
spec:
  user: alice
  role: viewer             # viewer, operator, editor or admin
  project: demo            # or "*" for every project and the cluster
  transcripts: false       # default true
  audit: false             # default true
```

- Only an `admin` of the project concerned can create or change a grant. A `*` grant needs a `*` admin.
- A user's permissions are the sum of their grants. `transcripts: false` and `audit: false` leave that right out of one grant; they do not cancel another.
- Changes take effect on the next request. Open watches are checked again at least every minute.
- `User` has a name and a `disabled` flag. Disabling a user disables their tokens.
- A `Token` belongs to one user, has an expiry of at most 1 year, and may be limited to a project and a lower role. Its value is shown once.
- `specterd` prints a single-use token for the first administrator when a cluster is created.

## Conditions

Every object uses `Ready`, which is true when the object is usable at `observedRevision`. Other types add detail:

| Kind | Conditions |
|---|---|
| `TeamRun` | `Scheduled`, `BudgetAvailable`, `Complete` |
| `Task` | `DependenciesMet`, `Reviewed`, `Merged`, `Complete` |
| `Agent` | `Scheduled`, `Responsive` |
| `ToolServer` | `Reachable`, `DefinitionsAccepted` |
| `ModelEndpoint` | `Reachable`, `Authenticated` |
| `Workspace` | `Available`, `WithinLimits` |
| `Secret` | `ValuesSet` |
| `Host` | `LeaseCurrent` |

`reason` values are stable codes in the public API.

## PolicyHook and EventSink

Connections to outside systems, defined in [Extensions](09-extensions.md).

## Budgets

| Field | Counts |
|---|---|
| `tokens` | Uncached input, cache writes and output |
| `cachedTokens` | Input the provider served from its cache |
| `turns` | Model calls |
| `activeTime` | Time thinking or acting |

Agent loops resend their conversation each turn, so cached input is usually the largest count and the cheapest per token. Counting it separately keeps `tokens` meaningful. If a provider does not report caching, all input counts as `tokens`. Budgets are in tokens, not money: v1 does not track provider prices, which change.

Budgets apply at four levels: project, run, task, and `Role.budget` for one agent's work on one task. All are checked, and the tightest wins.

- Before each call, Specter sets aside the input plus the output expected from recent turns. Actual use replaces the estimate afterwards. A budget can therefore be exceeded, but only by calls already in progress.
- A limit from a role or a task is fixed when the run starts. Reaching it blocks that task only. A run's limit pauses its agents until it is raised.
- When a budget runs out, the work it covers fails with `BudgetExceeded`. If the team is `interactive`, it pauses instead: the supervisor and operator are told, and the operator may raise the budget, which resumes work, or cancel.
- At 80% used, the agent and its supervisor are told once.
- Subtask budgets are set aside from the parent and unused amounts are returned.
- Project budgets may add `period: day` or `month`, in UTC. A call counts toward the period in which it started.

### Usage ledger

Budgets are totals of an append-only ledger, with one line per model call:

| Step | Entry |
|---|---|
| Before the call | A reservation with an ID, naming the agent, task, run, endpoint and model |
| After it | The provider's reported usage, which replaces the reservation |
| Result lost | An estimate, marked as such. It is replaced if the provider's figures arrive within 24 hours, and otherwise stands |

A repeated call has its own reservation, because the provider probably charged for both. If the provider reports no usage, Specter counts locally and marks the line as estimated. Ledger lines are kept as long as audit entries, so they also show which model received each request.

When calls must wait for a `ModelEndpoint`, runs take turns, and then conversations within a run, so a large run cannot starve a small one.

## Validation

`apply` MUST reject:

- references to objects, members, groups, topics or message types that do not exist;
- a hierarchy containing a cycle, including a member supervising itself;
- a team with neither an `entrypoint` nor a `plan`, or a `count.max` above 1 for the entrypoint;
- a `mount` for a member without a sandbox;
- a `noDirectPath` entry contradicted by any path in the spec;
- a `toolRules` expression that does not compile;
- a secret template that does not parse or names an unknown key, and a `secretRef` to an undeclared key;
- a parameter that is undeclared, or missing with no default;
- a role or local tool server that exposes a secret to a sandbox with `network.default: allow`, unless it sets `acknowledgeExposure: true`.

A stored key may still be unset when a spec is applied. A run that needs it fails at once with `SecretNotSet` and the key's name, so set secrets before starting runs. If the team is `interactive`, the run stays `Pending` instead, and starts by itself once the key is set. Task deadlines count meanwhile.

It SHOULD warn about members no one can reach, failure policies that no supervisor hears of, supervisors that can assign but not talk, paths through shared resources between members who cannot message each other, and tool names that the server does not offer.
