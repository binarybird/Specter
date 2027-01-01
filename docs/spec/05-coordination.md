# Coordination

This file defines who has authority over whom, who may talk to whom, how, and what happens when that fails.

## Hierarchy

A `hierarchy` entry gives a supervisor specific powers over members or groups.

| Power | Allows the supervisor to |
|---|---|
| `assign` | Give tasks |
| `review` | Approve or reject results |
| `pause`, `resume` | Suspend and continue an agent. An agent with `resume` can lift only a pause that a [failure policy](#policy) made: not an operator's, nor one for a spent budget |
| `cancel` | Cancel an agent's task |
| `spawn` | Start more agents of a member, up to its `count.max` |
| `stop` | End an agent, including one it spawned |

Rules:

1. Powers are only those listed. None implies another.
2. Powers are not inherited. If A supervises B and B supervises C, A has no power over C unless listed.
3. Hierarchy grants no permission to exchange messages. Tasks, results and reviews travel through the task system and need no message rule.
4. Cycles are rejected. A member may have several supervisors. The first one listed that still has a working agent receives escalations, whatever its powers.
5. **Spawning cannot create authority.** An agent can only start more agents of members already declared in the team, with their declared role and limits.
6. The operator holds every power over every agent.
7. Powers apply within one run. No agent has power over another run.

This is separate from crash supervision. Restarting a crashed actor is the host's job and involves no agent.

### Review

When a task has `review`, a finished result goes to an agent of the member named in `by`, who must hold `review` over the assignee. The reviewer works in a separate conversation for that review, and sees the task, the result and the task's branch. Rejection returns the task with reasons, in the conversation that produced the result. After `maxRounds` rejections the task becomes `Blocked` with `ReviewRejected` and escalates. Once it is resumed, it has as many rounds again. An agent never reviews its own work.

A review does not count toward the reviewer's `maxConcurrentTasks`, because it must not wait for unrelated work. If the reviewer's agent fails, another agent of the member takes over. If nobody is left, or the reviewer stops without deciding, the task becomes `Blocked` with `ReviewStalled`. In both cases it [fails instead](#working-without-people) if no agent can help. The author makes no model call while its result is under review.

## Message kinds

| Kind | Recipients | Reply | Sender waits? |
|---|---|---|---|
| `tell` | One agent | None | No |
| `ask` | One agent | One | Choice of `wait: true` or `false` |
| `multicast` | Every agent in a member or group | None | No |
| `gather` | Every agent in a member or group | One each | Choice; finishes on `all`, `any` or a number |
| `publish` | A topic's subscribers | None | No |

An address may be an agent (`coder-0`), a member (`coder`) or a group (`builders`). For `tell` and `ask`, naming a member or group sends to **one** suitable agent: idle first, then the shortest inbox. This holds even if another agent of that member works on a related task, so name the agent to reach that one. A `service` run is addressed as `service:<run>/<member>`. `operator` reaches the human inbox.

### Blocking and non-blocking asks

- **Blocking** (`wait: true`): the conversation enters `Waiting`. Its other messages queue. The reply, the deadline, or a control action ends the wait.
- **Non-blocking** (`wait: false`): the agent gets a handle and continues. The reply arrives in the same conversation, or it may later call `await` on one or more handles.

Only `reply` answers a question. Text that the model writes without calling it is not delivered. The agent is reminded once, and if it still does not reply, the asker gets `RecipientFailed` at once. It may first wait for a timer or an answer of its own. When a task reaches a fixed limit, questions it has read fail in the same way, and unread ones go to the agent's general conversation. `reply` with `refuse` declines, which gives the asker `Refused`.

Models see short numbers, such as `m12`, in place of message IDs. They count up within a run.

"Blocking" applies to the agent's reasoning, never to its actor. A waiting agent can always be paused, cancelled or stopped.

Every ask and gather has a deadline: 30 minutes by default, 24 hours at most. When a gather's deadline passes, it returns the replies received and names those missing.

## The envelope

| Field | Set by | Purpose |
|---|---|---|
| `id` | Runtime | Unique; used to discard duplicates |
| `from`, `fromEpoch` | Runtime | Sender identity; a model cannot set it |
| `to`, `kind`, `type`, `body` | Sender | Content, checked against policy and schema |
| `thread`, `causedBy`, `depth` | Runtime | Tracing and loop limits |
| `replyTo` | Runtime | Links a reply to its ask |
| `task` | Runtime | Task the sender was working on; used to choose the conversation |
| `receipt` | API server | Signature proving that the message was checked and accepted |
| `deadline` | Sender or default | Expiry |
| `durability` | Rule | `durable` (default) or `ephemeral` |

Bodies are limited to 256 KiB. Send larger content as a workspace reference. The recipient needs its own access to that workspace; a reference grants none.

## Permission rules

Everything is denied unless allowed.

```yaml
communication:
  allow:
    - from: [lead]
      to: [researcher, builders]
      kinds: [tell, ask, multicast, gather]
      types: [text, question]
      durability: durable        # optional
      rate: 30/m                 # optional, per sending agent
  deny:
    - {from: [reviewer], to: [coder], kinds: [tell]}
```

1. A message is permitted if any `allow` entry matches all of `from`, `to`, `kinds` and `types`, and no `deny` entry matches.
2. `deny` always wins. An omitted field in a `deny` entry matches everything.
3. A rule naming a member covers all its agents, including two agents of the same member talking to each other when it appears on both sides.
4. A reply to a permitted ask is always permitted, once, to the asker, before the deadline. A question that was read but not answered stays in view, word for word, when the conversation is [summarized](03-agents-and-sandboxes.md#summaries).
5. For group sends, **every** member of the group must be permitted. Otherwise nothing is sent.
6. Topics need `publish` to send and `subscribe` to receive.
7. A `rate`, such as `30/m`, belongs to the rule that permits the message: the first `allow` entry that matches the chosen recipient, which `can-send` shows. It counts the messages accepted from one sending agent in the last second, minute or hour (`s`, `m`, `h`). Refused messages and replies do not count.
8. In an [interactive](#working-without-people) team, `operator` can always be reached through `ask_operator`, limited to 10 per hour per agent.

### Finding contacts

An agent's opening instructions list the contacts it may message, but agents may be spawned, stopped or paused after that. The built-in `contacts` tool gives the current list, optionally filtered by a word in the address or description.

```text
contacts(query: "review")

- address: reviewer
  description: Reviews code changes
  allowed: [{kind: ask, types: [text, question]}]
  agents:
    - {address: reviewer-0, state: idle, waiting: 0}
    - {address: reviewer-1, state: working, waiting: 2}
```

- It lists only what the caller may message now: members, their agents, groups, topics it may publish to, `operator`, and exported members of `service` runs. Everything else is left out. A query that matches something not permitted returns the same empty result as one that matches nothing.
- It MUST use the same policy check as sending, so the two cannot disagree. A listing grants nothing: each message is still checked when sent.
- `state` is `idle`, `working`, `paused` or `failed`, and `waiting` counts unread messages. For another team's member, only the address, description and permitted kinds are shown. It never shows tasks or content.
- Results are limited to 100 addresses, and say when more were left out.
- `specter contacts <agent>` shows an operator the same list.

### Across teams

Both sides must agree. Only `service` runs can be contacted from outside, because other runs come and go. The sending team needs an `allow` entry for `service:<run>/<member>`. The receiving team must list the member in `exports`:

```yaml
exports:
  - {member: librarian, to: [feature-team], kinds: [ask], types: [text]}   # `to` lists teams
```

The receiving team's message types apply. Teams in different projects cannot communicate in v1. Two ordinary runs cannot message each other, even if they share a team definition.

### Where rules are enforced

An API server makes the decision, using the run's pinned policy. Hosts and models cannot bypass it. The sending host also checks first, only to give quicker errors.

## Information paths

Message rules are not the only way members influence each other. A record one member writes and another reads is a message in all but name. Specter treats each of these as a path:

| Path | Exists when |
|---|---|
| Message | A rule allows it |
| Task | One member can assign to or review the other: input flows down, results flow up |
| Files, collections, artifacts, work log | One can write and the other can read, in the same workspace |
| Shared sandbox | Both use `mode: run` with the same profile |
| Shared tool server | Both use a local server with `scope: run` |

`specter graph` shows all of them. `apply` warns when two members who cannot message each other are joined by another path, since that may be intended or an oversight.

Use `noDirectPath` to make it a rule:

```yaml
noDirectPath:
  - {from: [researcher], to: [reviewer], except: [collections, artifacts]}
```

The spec is rejected if any direct path leads from one to the other, apart from kinds listed in `except` (`message`, `task`, `files`, `collections`, `artifacts`, `workLog`, `sandbox`, `tool`). **Only direct paths count, as the name says.** Information can still pass through a third member, so this is not full isolation. `specter graph --indirect` shows those routes. For real isolation, use separate runs. Specter cannot see paths outside its control, such as two agents using the same remote service.

## Plans

When the steps are known, declare them instead of asking a model to work them out each time:

```yaml
plan:
  - {name: research, assignee: researcher, input: "Compare approaches to: {{run.input}}"}
  - {name: build, assignee: coder, input: "Implement the recommendation.", dependsOn: [research],
     review: {by: reviewer}}
  - {name: document, assignee: lead, input: "Write the change notes.", dependsOn: [build]}
```

- Specter creates these tasks when the run starts. Tasks without a dependency between them run in parallel.
- A task receives the results of those it depends on.
- With a `plan` and no `entrypoint`, the run succeeds when all planned tasks do. Its result is that of the tasks nothing else depends on.
- With both, planned tasks become subtasks of the root task. The entrypoint starts once they finish and has their results.
- Planned tasks count as assigned by the operator, so `assign` is not needed. Assignees may still create subtasks if they hold `assign`.
- When a planned task fails, those that depend on it fail with `DependencyFailed`, unless `onDependencyFailure` is `run`. The others finish first; then the run fails.
- `{{run.input}}` is the text of the run's input, followed by its data if there is any. `{{run.input}}` and [`{{param.NAME}}`](02-resources.md#parameters) are the only substitutions. Secrets are never available here.

Agents may set `dependsOn` on tasks they create as well, naming their other subtasks. Loops, conditions and retries are not part of plans. An agent handles those, or the task fails.

## Delivery

A durable message moves through these states. Each change is one PostgreSQL transaction.

```text
submitted ─▶ accepted ─▶ delivered ─▶ consumed
    │            └───────────┴──────▶ dead-lettered
    └─▶ refused
```

| State | What has been committed | Sender sees |
|---|---|---|
| `submitted` | Nothing. The sender's host has chosen the message `id` | - |
| `refused` | An audit entry | An error; see [Failure handling](#failure-handling) |
| `accepted` | The message, its recipient agent, its place in that agent's inbox, and its receipt | Success |
| `delivered` | The recipient's host has it | Nothing |
| `consumed` | The turn that read it, in the same transaction | Nothing |
| `dead-lettered` | The reason, and an audit entry | For an ask or gather, `Undeliverable`, `RecipientFailed` or `Timeout` |

**Acceptance decides everything.** Permission, schema, rate, loop limits and inbox space are all checked then, for every recipient. A message once accepted cannot later fail with `Denied` or `InboxFull`. A group send is accepted for all its recipients or for none. A message sent to a member is given to a particular agent at this point, and stays with that agent if it moves hosts.

**Carrying it.** The sending host passes the accepted message and its signed receipt to the recipient's host through Ergo. That host verifies the receipt and the current epoch, then reports delivery. If that is not recorded within 5 seconds, the control plane asks the host to fetch the message, with increasing delays. Ergo makes delivery fast. PostgreSQL makes sure nothing is lost, and the receipt means that a receiving host need not trust the sending one.

**Retrying.** If the sender's host gets no answer, it submits again with the same `id`. The API server returns the original outcome. `id` is unique for as long as the message is retained, so nothing is accepted twice.

**Order.** Each inbox has a sequence number, assigned at acceptance while its row is locked. This holds whichever API server handles the message. A sending agent's messages to one recipient are submitted one at a time, so they keep their order. The receiving host presents messages by number, and fetches any that are missing before going on. There is no promised order between different senders.

**Consumption.** An agent may see a message, crash, and see it again if that turn was never committed. No committed turn sees a message twice.

**Dead letters.** A message goes to the dead-letter list if its deadline passes, its recipient fails or stops for good, or 24 hours go by. Resending creates a **new** message with a new `id`, a new deadline and `resendOf`. It is checked against the run's rules and loop limits, but not against rates, because an operator decided. It keeps the original sender's name, with the operator recorded as the one who resent it. A dead letter can be resent once, while its run goes on. If its recipient has failed, another agent of the same member gets it. If the task that asked has ended, the answer goes to its agent's general conversation. When a resent message fails, that is not counted against its sender.

An inbox holds 1,000 unread messages by default. Paused and moving agents still accept messages. Asks, gathers and tasks are always durable. A topic message is stored for each agent subscribed when it was published. Later subscribers do not receive it.

### Ephemeral messages

Only `tell` and `publish` may be ephemeral. They are not stored and have no receipt. The receiving host checks policy itself, and confirms that the sender is assigned to the host the message came from. They arrive at most once and may be lost, including when the inbox is full.

## Failure handling

Every failure gives the sender a typed error, writes an audit record, and then follows policy. The error reaches the model as a tool result that says what failed and what it may do instead.

| Error | Cause | Class | Retried by Specter? |
|---|---|---|---|
| `Denied` | No rule allows it | `denied` | No |
| `InvalidMessage` | Unknown type, schema mismatch or too large | `invalid` | No |
| `UnknownRecipient` | No such agent, member or team | `invalid` | No |
| `RateLimited` | Over the rule's `rate` | `limited` | No; the error says when to retry |
| `InboxFull` | Recipient's inbox is full | `limited` | No |
| `LoopLimit` | Thread is too deep or too long | `limited` | No |
| `WaitCycle` | The wait would create a deadlock. The question is not sent | `limited` | No |
| `BudgetExceeded` | Sender has no budget left | `limited` | No |
| `Undeliverable` | Retry period ended | `undeliverable` | Already done |
| `RecipientFailed` | Recipient has failed, or stopped without replying | `undeliverable` | No |
| `Timeout` | No reply before the deadline | `timeout` | No |
| `Refused` | Recipient declined through `reply` | `refused` | No |
| `AuditUnavailable` | A required audit entry could not be written | `unavailable` | No; the sender may retry after recovery |

Changes to tasks have typed errors as well:

| Error | Cause |
|---|---|
| `SubtasksOpen` | The task has unfinished subtasks |
| `Denied` | The agent lacks the power |
| `BudgetExceeded` | The parent has less left than the new subtask's budget |
| `NotFound` | No such member, agent or subtask |
| `InvalidRequest` | The request does not fit the state, such as a name that is taken or a deadline after the parent's |
| `ConversationEnded` | The conversation ended before the change arrived, so nothing was changed |

`Denied` does not reveal whether a recipient outside the team exists.

### Policy

```yaml
onFailure:
  denied: {action: return, escalateAfter: 3}
  timeout: {action: return}
  undeliverable: {action: escalate}
```

| Action | Effect |
|---|---|
| `return` | The sender gets the error and decides. Default for all classes |
| `escalate` | As `return`, and the sender's supervisor is told. With no supervisor, the operator is, or if the team is not interactive, the run's status and the audit log show it |
| `pause` | As `escalate`, and the sender is paused |

`escalateAfter: N` acts once the same agent has had N failures of that class within an hour. Until then the sender only gets its error. Without it, `escalate` and `pause` act on the first failure, and `return` never tells anyone. `unavailable` has no policy, because an audit outage cannot be recorded or escalated.

- **What a supervisor is told:** who had how many failures of which class, and the last reason; nothing that the agent wrote. It is told in the conversation that gave the agent its unfinished task, or else in its general conversation. If the conversation that was told of a pause waits for an answer, the notice moves to the general one, where the supervisor can call `agent_resume` while the question stays open. About one agent and class it is told at most once an hour, so that a confused agent cannot spend its supervisor's budget. The run's status and the audit log (`failure.escalated`) show each time that it was told, and the audit log has every refusal.
- **A pause** is always told, to a supervisor that holds `resume` if there is one, and the count starts again. That supervisor calls `agent_resume`. If the team is not interactive, a paused agent fails at once if no working agent holds `resume` over it, and otherwise after 10 minutes. Its tasks then [fail](#working-without-people). The 10 minutes do not pass while the run is paused.
- **What Specter causes itself does not count,** such as a question that ends because its sender's task or run has ended, or because the task it was about was cancelled or failed. Neither does answering a question that has expired, because nobody tells the agent that it did.
- **An agent that breaks** is reported in the same way, whatever the policy: when it fails, or is paused for a fault such as a rejected key or 30 refusals in a minute. If it fails and its supervisor created its task, the notice about that task is enough.
- `apply` warns about a member whose policy escalates or pauses while no supervisor could hear of it, or could resume it.

`Undeliverable`, `RecipientFailed` and expired messages are also kept in the project's **dead-letter list** for 14 days, where an operator can inspect, resend or discard them, each as `RUN/m12`. The list shows no content. Reading one message does, and is audited. Refused messages are only in the audit log, because resending them would fail again.

## Loops and deadlocks

- **Depth:** each message caused by another adds 1 to `depth`. The limit is 16. The cause is the last `tell` or `ask` that the sender's conversation read. Answers do not count, so a long task may ask many questions.
- **Length:** a thread, meaning a message and everything sent in response to it, is limited to 200 messages.
- **Waiting:** before a blocking wait, Specter checks who is waiting on whom. If the wait would close a circle, it fails with `WaitCycle`. Changes to one run happen in turn, so two waits cannot start at the same instant and escape this check. The mandatory deadline remains the backstop.

Set `communication.limits` (`depth`, `threadMessages`, `inbox`) to change these.

## Working without people

By default a run never waits for a person. `Team.spec.interactive: true` changes that. The value is fixed when a run starts.

In a team that is **not** interactive:

| What happens | Result |
|---|---|
| A task cannot go on, and an agent created it that may message its agent | The task is `Blocked` and its creator is told. It may help with a message, cancel the task, or do without it |
| The same, but no agent created the task, or that agent may not message this one | The task fails at once, with the reason |
| A task becomes `Blocked` for the fourth time | It fails, so that two agents cannot go round in circles |
| The creator stops without helping | It is reminded once. If it still does nothing, its own task cannot go on, and these rules apply to that one |
| A task reaches a fixed limit | It fails with `BudgetExceeded` |
| The run's budget is spent | The run fails with `BudgetExceeded` |
| An agent fails, or can no longer work: its model refuses the key, for example, or it was refused 30 times in a minute | The agent is `Failed`, and so are its tasks, with the reason. Other agents of the member go on |
| No agent is left that could take a queued task | The task fails with `AgentFailed` |
| A secret is not set when the run starts | The run fails with `SecretNotSet` |
| A model or tool server is unavailable for a while | Calls are repeated for up to an hour, then the agent or task fails |
| Audit entries cannot be written | The agent pauses, and tries again every minute |

A failed task tells its creator, who may create another. A failed root task ends the run. So every run ends by itself, and `specter run show` says why. [Deadlines](02-resources.md#task) remain the last resort.

- The [operator inbox](#humans), approvals, `ask_operator` and `onUncertain: operator` need an interactive team. Without it, `operator` is not among an agent's contacts, and a team that uses one of them is refused with `InteractiveDisabled`.
- An operator can still pause, resume, cancel and raise budgets at any time. Nothing ever requires it. What an operator pauses stays paused until resumed, or until its deadline.
- Anyone who may edit a team may make it interactive.

## Humans

This section applies to [interactive](#working-without-people) teams.

`operator` is an address backed by an inbox. Escalations, questions and [tool approvals](04-tools.md#approvals) arrive there. People read it in the CLI, and an [event sink](09-extensions.md#event-sinks) can forward new items to chat or email.
