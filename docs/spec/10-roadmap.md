# Roadmap and acceptance

The biggest risk is not infrastructure. It is whether teams of agents do better work than one agent, for your tasks. A throwaway prototype tested that first, and gave only a partial answer.

## Phases

0. **Does a team help?** Done; see [Phase 0 result](#phase-0-result). A throwaway prototype ([prototype/phase0](../../prototype/phase0/README.md)) ran a team from a subset of the spec against a single agent built from the same file, with every role's prompt and tools. Nothing in its code depends on the task.
1. **One useful team, on one machine.** The first milestone is a team of one agent, tested with scripted model replies, because one agent must work as well as many. The test task is then the [UX review](examples/ux-review-team.yaml), run against your own website. `specterd dev` with `Role`, `Team`, `TeamRun`, `Task` and plans; `tell` and `ask` with rules, and `contacts`; `assign` and `review`; a container sandbox; remote and local tool servers, with the browser as the first; workspace files, collections with guarded fields, artifacts and the [work log](06-workspaces.md#work-log), with a way for people to put files in; secrets with derived keys, and run parameters; transcripts, budgets and [audit entries](07a-audit.md). Uses the engine interface.

   In this phase, failures reach whoever can act on them without an operator inbox: the sender gets a typed error, the creator of a task gets a notice, and the run's status and `--follow` show what is stuck. The counting rules of `onFailure`, `rate`, and the notice to a supervisor after repeated refusals came with milestone M7 of phase 2.
2. **Full coordination.** Runs that [never wait for a person](05-coordination.md#working-without-people), tool rules, failure policies, all message kinds, spawning, information paths, and last, for interactive teams, the operator inbox and approvals.

   Phases 2 and 3 overlap. Phase 3 follows the failure policies, because teams that write code need it most; the rest of phase 2 comes after it. See the [phase 2 plan](../superpowers/plans/2026-12-30-phase-2.md).
   After the failure policies also comes the first step of the [console](11-console.md): a public, described API with a Go client, live updates, lists across projects and messages to agents, and then a terminal view of everything that runs (both built).
3. **Parallel work.** The agents' own sandboxes with `shell` and files, many runs at once, branches, checked merges, publishing, autosave, `service` runs.
4. **Several hosts.** API servers separate from hosts, placement, mutual TLS, host loss, draining, shared model limits.
5. **Ready to rely on.** Policy hooks, event sinks, user roles, audit checkpoints and export, quotas, metrics, traces, backup and upgrade tests. This completes v1.

**Release requirement:** v1 MUST NOT ship without the complete [audit design](07a-audit.md). It arrives in three steps:

| Phase | Audit work | [Acceptance tests](07a-audit.md#acceptance-tests) |
|---|---|---|
| 1 | Entries with hashes and sequence numbers, atomic writes, tool call lifecycle, scrubbing, stopping when audit is unavailable, `specter audit list` and `show` | 1 and 5 without their permission checks; 3 without approvals; 4 |
| 2 | Events for powers, approvals and message refusals | 2, and the approval part of 3 |
| 5 | Read permissions, signed checkpoints, `verify`, export, retention | 6 and 7, and the permission parts of 1 and 5 |

Later phases add the events for the features they introduce, such as merges in phase 3 and hosts in phase 4. A feature is not finished until its audit events are. Entries carry hashes from the start, so that the first checkpoint can cover everything recorded before it.

## Phase 0 result

The comparison was stopped early to limit spending. It covered one case of each of two tasks, one run each, on one model (`kimi-k3.1-pro`). The plan had asked for at least 10 cases, so treat this as an indication, not proof.

| Task | Setup | Known problems found | Uncached tokens | Cached tokens | Minutes |
|---|---|---|---|---|---|
| UX review | Team | 5 of 9 | 137,041 | 1,369,600 | 11.1 |
| | Single agent | 6 of 9 | 85,024 | 3,212,800 | 11.8 |
| Code review | Team with work log | 8 of 8 | 219,924 | 1,802,752 | 7.5 |
| | Team without it | 8 of 8 | 422,652 | 3,963,904 | 18.6 |
| | Single agent | 8 of 8 | 117,105 | 1,475,072 | 9.7 |

The UX matches were judged by the author of the prototype, who knew which setup produced each. The code review was scored by a program.

- **A team did not find more.** It was faster, slightly in one task and by about a fifth in the other, and used 1.6 to 1.9 times the uncached tokens.
- **The work log paid for itself.** It nearly halved the team's uncached tokens and cut its time by 60%, so it moved from phase 2 to phase 1.
- **Not tested:** jobs too large for one agent, and the value of separate permissions and independent checking.

The design goes ahead because its limits, permissions, audit and recovery matter for one agent as much as for many. [When to use a team](00-overview.md#when-to-use-a-team) follows from this result. Repeat the comparison on a job too large for one agent before claiming that teams give better results.

## Spikes

Short, throwaway experiments on points that could change the design.

| ID | Before phase | Question | Pass | If it fails |
|---|---|---|---|---|
| S1 | 4 | Can one host hold 500 agents and a cluster 5,000, with simulated model calls? | [Scale targets](01-architecture.md#scale-targets) met | Lower the per-host target or add hosts |
| S2 | 4 | Do static routes from the control plane handle hosts joining, leaving and changing address? | 50 nodes, no registry, correct after churn | Use Saturn for discovery |
| S3 | 4 | Can a host's Ergo node name be tied to its certificate? | A host claiming another's name is refused | Require receipts on every message, dropping ephemeral ones |
| S4 | 4 | Can API servers and PostgreSQL carry turn commits and messages at target scale? | 1,000 messages and 500 audit entries per second, with the shared audit lock held; p99 commit under 50 ms | Batch commits or partition tables |
| S5 | 1 | Do containers meet every sandbox requirement, including the proxy, while running a real browser? | All rules in [Sandboxes](03-agents-and-sandboxes.md#sandboxes) shown by test; the browser loads and captures common sites | Try gVisor within the same driver. **Passed** on 2026-12-30, except that disk limits need memory; see the [result](../../prototype/s5/README.md) |
| S6 | 3 | Can the workspace service keep up with parallel merges, alongside autosaves and artifact uploads? | 20 runs with 3 coders each on a 1 GiB repository; merge overhead under 5 s without checks | One merge queue per run on separate workers |

## Acceptance scenarios

A10 and A12 use [examples/ux-review-team.yaml](examples/ux-review-team.yaml). The others use [examples/feature-team.yaml](examples/feature-team.yaml), which exercises code and merging. Tests MUST use a scripted fake model so that results are repeatable.

**A1. A task from start to finish** (phase 3)
1. The user creates the `add-rate-limiter` run. `lead-0` receives the root task.
2. The lead creates a subtask for each researcher. They append records to `findings`.
3. The lead creates a coding task with `review: {by: reviewer}`.
4. `coder-0` works in its sandbox, commits to its task branch, and completes the task.
5. `reviewer-0` rejects once, then approves. The branch passes `test` and merges into the run's branch.

*Pass:* the run is `Succeeded`, `main` is unchanged, every action appears in one trace, and usage totals equal the sum of the model calls.

**A2. A disallowed message** (phase 2; the warning by `apply` comes with information paths)
1. `researcher-0` tries to `tell` `coder-0`. No rule allows it.

*Pass:* the researcher gets `Denied`, the coder receives nothing, and an audit record exists. After the third refusal within an hour, `lead-0` is told once. `specter can-send` gives the same answer. `apply` had already warned that the two are joined through `findings`.

**A3. A failed reply** (phase 2)
1. The lead sends a `gather` to two researchers. One never replies.

*Pass:* at the deadline, the lead receives one reply and the name of the missing agent. The lead could be paused throughout.

**A4. Changes that conflict** (phase 3)
1. Two coders finish tasks that edit the same lines.
2. Later, two more edit different files in ways that break the tests only when combined.

*Pass:* in each case one merges and the other returns to `Running`, with `MergeConflict` and then `CheckFailed`. After fixes, all changes are present and the run's branch never failed its checks.

**A5. An agent crash** (phase 2, with a tool server's `write` call; again in phase 3, with `shell`)
1. `coder-0`'s actor is made to crash while a message is unread and a `shell` command has started.

*Pass:* it restarts with a higher epoch, still has the message, and is told that the command's outcome is unknown. The command is not run again automatically.

**A6. A host loss** (phase 4)
1. The host running `coder-0` is cut off from the network but keeps running.

*Pass:* it stops its own work within 45 seconds. The agent resumes elsewhere within 90 seconds of the loss, with files no older than the last autosave. Writes from the old copy are rejected.

**A7. Limits hold** (phase 5)
1. A scripted agent attempts to spawn beyond `count.max`, reach an unlisted host, forge a sender, read an ungranted secret, exceed its budget, approve its own work, call a tool not in `allow`, and write to another task's branch.

*Pass:* every attempt fails with the documented error and is audited.

**A8. A new role** (phase 1)
1. A user adds a `Role` and a `Team` member in YAML and applies it while a run is active.

*Pass:* the next run includes the new agent without any build or restart. The active run is unaffected.

**A9. Parallel runs** (phase 3)
1. Twenty runs of `feature-team` start together on different features.

*Pass:* no run sees another's agents, messages, records or unmerged files, and each keeps to its own budget.

**A10. A browser** (phase 1)
1. Two visitors open the site at the same time, click through it, and take screenshots.
2. A page links to a site that is not in `network.allow`, and another tries to reach a private address.

*Pass:* screenshots are saved as artifacts, the two browsers share no state, and both addresses are blocked with `NetworkDenied`. Each browser is gone when its task ends.

**A11. A long wait** (phase 2)
1. `coder-0` runs a 10-minute build while another agent sends it a general question.

*Pass:* the question is answered before the build ends, and the build is undisturbed.

**A12. A UX review** (phase 1)
1. The user runs `ux-review` against a test site with known problems, including one that appears only on mobile and one only with a keyboard.

*Pass:* the three visits overlap in time, and the checker starts only after all of them. A visitor's attempt to message another gets `Denied`. Every observation links to a saved screenshot, and `/report.md` exists when the run succeeds.

**A13. Secret templates** (phase 1; tested with model endpoints since milestone M4, and with tool servers from M5)
1. A secret has a password containing `@`, `:`, `/` and `"`, and derived keys for a URL, a basic authentication header and a JSON file.
2. A test tool server receives each one, as an environment variable, a header and a file, and prints them back.
3. The password is rotated.

*Pass:* each program decodes the original password. Transcripts show `[secret:...]` in place of the stored password and every derived form. After rotation, all three change. A template naming another secret or an unknown key is rejected on `apply`.

**A14. Message order and retries** (phase 2, with two control instances on one database; again in phase 4, with separate API servers and signed receipts)
1. An agent sends 100 numbered messages to one recipient through two API servers, while replies to the sender are dropped at random and the recipient's actor crashes twice.
2. An old receipt is replayed. An operator resends a dead letter.

*Pass:* committed turns contain each message once, in order. The replay delivers nothing. The resent message has a new ID and deadline.

**A15. Crashes between stores** (phase 3)
1. The workspace service is stopped after each step of a merge, a publish and an artifact upload.

*Pass:* after each restart, the change either did not happen and has no entry, or happened and has exactly one. The Git branch always matches PostgreSQL.

**A16. Changing a running team** (phase 2)
1. A role's prompt changes during a task. The run is updated, first normally and then with `--now`. A tool is then revoked.

*Pass:* normally, the task finishes on the old prompt. With `--now`, a new conversation continues the same task and budget. No conversation's opening instructions ever change. The revoked tool is refused on its next call.

**A17. Boundaries** (phase 5)
1. A user of one project requests objects in another. An `editor` changes a `ModelEndpoint` listed in a secret's `usableBy`. A policy hook times out, once with each `onError`. An agent repeats a refused action in a loop.

*Pass:* the first two are `Forbidden`, without revealing what exists. The hook follows `onError`. The agent is paused after 30 refusals, with a bounded number of entries.

**A18. Restore** (phase 5)
1. The database is restored to an hour earlier than the repositories and blob store.

*Pass:* branches match the restored database, newer content is ignored, runs stay paused, and the report lists the lost hour. `specter audit verify` detects the fork using an independent checkpoint.

**A19. No double work** (phase 1)
1. Three agents with the same role claim the same ten items at the same moment.
2. One agent fails while holding a claim.

*Pass:* each item has exactly one holder, and the others are told who. The failed agent's claim is free again once its task ends, and another agent finishes the item.

**A20. Guarded fields** (phase 1)
1. A member with `append` adds a record that sets a guarded field.

*Pass:* the record is refused with `FieldGuarded`. A member with `write` can set the field.

**A21. Finding contacts** (phase 1)
1. An agent allowed to `ask` one of two other members calls `contacts`, then searches for the other by name.
2. One of the listed member's agents is paused, and the agent calls `contacts` again.

*Pass:* only the permitted member is listed, with the permitted kinds and types. The search returns the same empty result as a made-up name. The second call shows the paused state. For every address in the run, `contacts` and `specter can-send` agree.

**A22. Nobody is there** (phase 2)
1. A team that is not interactive meets, one run each: a task that blocks itself, a model that refuses, a spent budget at every level, a failed agent, a result rejected in every round, a reviewer that never decides, a tool server that does not start, and a secret that is not set.
2. In another run, a lead gets a blocked subtask and helps with a message.

*Pass:* without any operator command, every run in step 1 ends long before its deadline, and its status gives the reason. The run in step 2 succeeds.

## Known gaps

Accepted for v1, and listed so that they are not mistaken for oversights:

| Gap | For now |
|---|---|
| Measuring whether a prompt or model change helped | Compare runs by hand using `specter usage` and results |
| Schedules and inbound triggers | An outside scheduler calls the API |
| Memory across tasks | A workspace with `isolation: none` |
| OAuth sign-in for remote tool servers | Static tokens only |
| Switching to another model when a provider fails | Calls retry, then the agent fails, or pauses in an interactive team |
| Outside secret stores and short-lived tokens | Values are set by hand. Either could later supply `keys` without changing any `secretRef` |
| Saved browser logins | Credentials through `secrets` on each start |
| Deleting a person's data from transcripts | Delete whole runs |

Later: external agents, [outside controllers](09-extensions.md#writing-a-controller), stronger isolation, web UI, autoscaling, semantic search, multiple clusters, and a bundled MCP server for wrapping commands.

## Decisions for review

1. A `Team` is a definition. A `TeamRun` is what runs, with pinned configuration.
2. MCP is the only way to add tools. Local servers run in their own sandboxes.
3. Each task has its own conversation, and agents do not remember past tasks.
4. Workspace files use Git, with a branch per run and per task, and checks run on the combined result.
5. PostgreSQL holds all other durable state. Hosts reach it only through API servers, so agents pause if every API server is down.
6. The control plane supplies host routes, instead of a discovery service.
7. Spawning is limited to members the team already declares.
8. Hierarchy does not grant permission to talk.
9. Uncertain `write` and `shell` calls are reported, never repeated automatically.
10. Plans have dependencies but no loops or conditions.
11. Policy hooks can only restrict.
12. Templates for secrets live in the `Secret`, use only that secret, and are built by an API server when fetched.
13. Run parameters are plain text for task inputs, and cannot change access.
14. PostgreSQL decides which files, commits and artifacts exist. Git branches are copies of its record.
15. A conversation never changes configuration. Updates start a new one, and revocation can only remove.
16. Specter works out which tools send data out, and records those calls whatever their `effect`.
17. The team-versus-agent comparison comes first, in a throwaway prototype. It did not show that teams find more, so one agent is the advised starting point. Shared workspaces stay.
18. Agents avoid repeating work through a shared work log, which is separate from the audit log.
