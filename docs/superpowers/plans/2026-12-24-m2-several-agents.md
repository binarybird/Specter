# M2: Several Agents - Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A team of several agents works through a plan, hands out and reviews tasks, and exchanges messages under the team's rules, using scripted replies and surviving `kill -9` at any point.

**Architecture:** Each agent stays one actor, but now holds several conversations: one for each task, one for each review, and a general one. A new controller loop moves tasks forward from stored state: dependencies, placement, deadlines, timers. Messages are accepted in PostgreSQL under the run's lock, and a live agent fetches what is new when told to look. One policy package decides who may talk to whom for sending, `contacts` and `can-send` alike.

**Tech Stack:** As in [M1](2026-12-24-m1-one-agent.md). No new dependencies.

**Spec:** [Coordination](../../spec/05-coordination.md), [Resources](../../spec/02-resources.md#task) (Team, Task, parameters), [Agents](../../spec/03-agents-and-sandboxes.md#conversations), [Audit](../../spec/07a-audit.md), and acceptance scenarios A8, A12 (order and refusal only) and A21 in the [roadmap](../../spec/10-roadmap.md#acceptance-scenarios).

## Decisions made here

The spec leaves these open, or M2 narrows them. Correct any that are wrong.

1. **The controller is real.** `internal/controller` runs one level-based loop, as the [rules for controllers](../../spec/09-extensions.md#writing-a-controller) ask. It takes over task expiry from the host. Every step locks the run's row and works from state, so a second copy would be harmless. The leader lease waits for phase 4, when there can be more than one control plane.
2. **A blocking `ask` is a tool call that stays open.** Its message ID is derived from the conversation and the call, so running the call again finds the same message. The agent runs it again whenever something changes, and after a restart, until there is an answer. No separate record of waits is needed.
3. **Tasks have names**, unique in a run, because models and people handle `build` better than a UUID. The run's own task is `root`, which no other task may use.
4. **Messages have short numbers** for models, such as `m12`, counted within the run.
5. **Whoever created a task is told** when it finishes, fails or blocks, in the conversation that created it. For planned tasks and `root`, the run's status and the CLI say so. The full escalation rules and operator inbox stay in phase 2.
6. **A blocked task can continue.** A message to its conversation resumes it, and so does `specter task resume RUN/TASK "text"`, which is new to the spec. In M1 the only way out was a new run, which costs too much with several agents.
7. **A role or task limit blocks that task, not the whole agent.** A run limit still pauses agents, as in M1.
8. **The general conversation cannot create tasks**, only look at them. A task needs a parent, so that nothing is left running when the run ends.
9. **A plain-text answer to an ask is not delivered.** The agent is reminded once to call `reply`. If it still does not, the asker gets `RecipientFailed` at once, not after 30 minutes.
10. **Still refused** with `NotYetSupported`: `multicast`, `gather`, `publish`, `topics`, `exports`, `noDirectPath`, `onFailure`, `rate`, `ephemeral`, `count: {initial, max}`, member `overrides`, `mode: service`, and every power except `assign`, `review` and `cancel`. `ask_operator` waits for the operator inbox. Signed receipts and the `delivered` state wait for a second host.
11. **`--follow` still polls.** Watch streams move to phase 2, because nothing in M2 needs them.

## Global Constraints

Those of [M1](2026-12-24-m1-one-agent.md#global-constraints) still apply. In addition:

- "Everything is denied unless allowed." "`deny` always wins."
- "Hierarchy grants no permission to exchange messages." Powers are never inherited.
- `contacts` "MUST use the same policy check as sending, so the two cannot disagree."
- "Acceptance decides everything." A message once accepted cannot later fail with `Denied` or `InboxFull`.
- "No committed turn sees a message twice."
- "An agent never reviews its own work."
- "A task cannot succeed while it has unfinished subtasks." "Cancelling a task cancels its subtasks."
- Limits: message body 256 KiB; inbox 1,000 unread; `depth` 16; thread 200 messages; ask deadline 30 minutes by default and 24 hours at most; contacts 100 addresses; `maxRounds` 3.
- The opening instructions and tool list never change within a conversation. New facts are added at the end.
- Lock order: the run's row first, then anything in the run.
- `{{run.input}}` and `{{param.NAME}}` are the only substitutions, made in one pass. Inserted text is not searched again.

## Review Focus

1. **`specterd` is killed while an agent waits for an answer:** after a restart there is still one question, and its answer arrives once. (Task 5)
2. **Two agents ask each other and wait:** the second gets `WaitCycle` instead of both hanging. (Task 4)
3. **An agent finishes its task while a message for it is unread:** the message moves to its general conversation and is still read. (Task 4)
4. **A planned task fails, or its agent reaches the crash limit:** the run ends, or says what it is waiting for. It never hangs silently. (Task 3)
5. **A data folder written by M1 is opened by M2:** old runs can still be shown, and unfinished ones continue. (Task 2)

## M1 leftovers fixed on the way

A refused tool call is recorded twice after a crash (Task 2). One agent's error delays the others (Task 2). A cancelled run logs a false crash (Task 2). `Sync` loads every assignment each time (Task 2). A project named `cluster` would share the cluster's audit log (Task 1).

## Files

| Path | Responsibility |
|---|---|
| `internal/spec/{types,validate}.go`, new `internal/spec/template.go` | Team fields, their checks, substitutions |
| `internal/policy/policy.go` (new) | Who may message whom, and who holds which power. Pure functions, no database |
| `internal/db/migrations/0003_several_agents.sql` (new) | Schema below |
| `internal/control/{conversation,tasks,runs}.go` | Changed for several conversations and tasks |
| `internal/control/{plan,reconcile,messages,reviews,contacts}.go` (new) | One subject each |
| `internal/controller/controller.go` (new) | The loop: when to reconcile, retries, logging |
| `internal/engine/` | Messages keyed by conversation; `Deliver` |
| `internal/host/agent.go`, new `internal/host/talk.go` | The actor; the state of one conversation |
| `internal/host/{tools,prompt}.go` | New tools; contacts and powers in the opening |
| `internal/server/`, `internal/cli/`, new `internal/cli/task.go` | Routes and commands |
| `examples/small-team/{team,script}.yaml` (new) | Runnable example |

---

### Task 1: Team fields and the policy

**Files:** Modify `internal/spec/{types,validate}.go`; create `internal/spec/template.go`, `internal/policy/policy.go`, `internal/spec/testdata/small-team.yaml`; test `internal/spec/spec_test.go`, `internal/policy/policy_test.go`.

**Interfaces - Produces:**

```go
// package spec: replaces the Later fields of Team and TeamRun
type Planned struct { Name, Assignee, Input string; DependsOn []string; OnDependencyFailure string // fail (default) or run
    Review *Review; ResultSchema json.RawMessage; Deadline Duration; Budget Budget }
type Review struct { By string; MaxRounds int }                       // default 3
type Group struct { Name string; Members []string }
type Authority struct { Supervisor string; Over, Powers []string }
type MessageType struct { Name string; Schema json.RawMessage }
type Communication struct { Allow, Deny []Rule; Limits MessageLimits }
type Rule struct { From, To, Kinds, Types []string }
type MessageLimits struct { Depth, ThreadMessages, Inbox int }        // defaults 16, 200, 1000
type Parameter struct { Name, Description string; Default *string }
// TeamRun.Parameters is map[string]string
func Fill(text string, params map[string]string, runInput *string) (string, error)

// package policy
type Decision struct { Allowed bool; Rule string }                    // Rule: "communication.allow[0]", "communication.deny[1]" or "no rule allows it"
func Message(t *spec.Team, from, to, kind, typ string) Decision       // member names
func Power(t *spec.Team, supervisor, member, power string) bool
func Permitted(t *spec.Team, from, to string) []Allowed               // Allowed{Kind string; Types []string}, sorted; empty means none
```

`testdata/small-team.yaml`, used by later tasks: members `lead` (entrypoint), `writer` with `count: 2`, and `checker`; group `workers` = writer, checker; hierarchy `{supervisor: lead, over: [workers], powers: [assign, cancel]}` and `{supervisor: checker, over: [writer], powers: [review]}`; allow `{from: [lead], to: [writer], kinds: [tell, ask], types: [text, question]}`; message type `question` requiring `topic`; parameter `tone` with default `plain`.

- [ ] **Step 1: Write the failing tests**

```go
func TestDecodeSmallTeam(t *testing.T)  // no problems; Limits == {16, 200, 1000}; writer Count == {2, 2}
func TestTeamProblems(t *testing.T)     // table: change, Code, Field
// entrypoint count 2                              InvalidValue     spec.members[0].count
// group named as a member                         DuplicateName    spec.groups[0].name
// group, hierarchy, rule or plan naming "nobody"  NotFound         the exact element, such as spec.hierarchy[0].over[0]
// lead over lead; or a over b and b over a        HierarchyCycle   spec.hierarchy[i]
// power spawn; kind gather; count {1, 3}; topics; rate   NotYetSupported   the field
// rule type "poem" that is not declared           NotFound         spec.communication.allow[0].types[0]
// messageType named text                          ReservedName     spec.messageTypes[0].name
// plan task named root                            ReservedName     spec.plan[0].name
// plan a dependsOn b, b dependsOn a               DependencyCycle  spec.plan[0].dependsOn
// review by a member without review over assignee MissingPower     spec.plan[0].review.by
// plan input with {{foo}} or {{param.nope}}       InvalidTemplate  spec.plan[0].input
// run without a required parameter; an undeclared one     Required, NotFound   spec.parameters.NAME
// run input "{{param.nope}}"                      InvalidTemplate  spec.task.input.text
// resultSchema on a run whose team has no entrypoint      InvalidValue spec.task.resultSchema
// metadata.project "cluster"                      ReservedName     metadata.project
func TestPlanWithoutEntrypoint(t *testing.T)   // accepted
func TestFill(t *testing.T)
// "{{param.a}}" with a="{{param.b}}" gives "{{param.b}}"; run input text "use {{braces}}" is left alone; "{{run.input}}" is inserted unsearched
func TestMessage(t *testing.T)                 // lead→writer ask question: allow[0]; writer→lead: no rule; a matching deny beats allow;
                                               // a deny with only from and to covers every kind and type; groups expand to their members
func TestPower(t *testing.T)                   // lead assigns writer; checker does not; lead does not review writer
```

- [ ] **Step 2:** `go test ./internal/spec/ ./internal/policy/` fails to compile.
- [ ] **Step 3: Implement.** Validation now accepts several members, fixed counts and plans. Until Task 3 can run them, `control.createRun` refuses a team with a plan or more than one agent with `NotYetSupported`; Task 3 removes that check.
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `feat: plans, hierarchy, message rules and parameters in teams`

### Task 2: Several conversations for each agent

**Files:** Create `0003_several_agents.sql`, `internal/host/talk.go`; modify `internal/control/{conversation,ledger,tasks,runs,reads}.go`, `internal/engine/{engine,builtin}.go`, `internal/host/{host,agent,prompt,tools}.go`, `docs/spec/09-extensions.md` (engine table); test the existing files and `internal/db/migrate_test.go`.

This task changes the structure only. A team still has one agent, and every M1 test that does not name a changed signature passes as it is.

Schema in `0003_several_agents.sql`:

| Table | Change |
|---|---|
| `conversations` (new) | `uid` pk; `run_uid`, `agent_uid`; `kind` (`task`, `review`, `general`); `task_uid` null for general; `open`, `resting` booleans; `waiting_for uuid[]` |
| `messages` | Renamed `turns`; `task_uid` becomes `conversation_uid` |
| `ledger` | `conversation_uid`; `task_uid` may be null |
| `agents` | `mark bigint`, raised whenever there is something new for the agent |
| `runs` | `result json` |
| `tasks` | `name` unique in the run; `member`; `agent_uid` may be null; `parent_uid`; `creator_conversation`; `depends_on uuid[]`; `run_anyway`; `priority`; `review jsonb`; `round int`; `budget jsonb`; `limit_reached jsonb`; `planned` |
| `inbox` (new) | `id` pk; `run_uid`, `number` unique; `to_agent`, `seq` unique; `from_agent` null for Specter; `kind` (`tell`, `ask`, `reply`, `notice`); `type`; `body json`; `thread`; `caused_by`; `depth`; `reply_to`; `task_uid`; `from_conversation`, `conversation`; `deadline`; `state` (`accepted`, `consumed`, `withdrawn`, `dead`); `answered`; `reason`; `created_at` |
| `reviews` (new) | `uid` pk; `task_uid`, `round` unique; `agent_uid`; `conversation_uid`; `decision`; `reasons` |
| `timers` (new) | `uid` pk; `conversation_uid`; `fire_at`; `note` |

Existing tasks become `root`, and each gets a conversation with the task's own UID, so its turns and ledger lines carry over.

**Interfaces - Produces:**

```go
// package control
type Conversation struct { UID, Kind string; Task *Task; Review *ReviewWork; Resting bool; Reminder string }
type Unread struct { ID, Conversation, Text string }
type Work struct { Mark int64; Conversations []Conversation; Unread []Unread }
type Wanted struct { AgentUID, Address, State string; Epoch, Mark int64 }
func (c *Control) Wanted(ctx) ([]Wanted, error)                        // replaces Assignments: one query, no definitions
func (c *Control) Work(ctx, AgentRef) (Work, error)                    // open conversations and unread messages
func (c *Control) Turns(ctx, conversationUID string) ([]model.Message, error)
func (c *Control) CommitReply(ctx, AgentRef, reservation string, appended []model.Message, read []string, reply model.Message, u *model.Usage, active time.Duration) (reminder string, err error)
func (c *Control) Changed() <-chan struct{}                            // closed at the next committed change; ask again for a new one
// Assignment loses Task. Reserve, CommitResult, DenyTool, FinishTask and BlockTask take a conversation UID.
// DenyTool also takes the record, so that the refusal and its result commit together.

// package engine: Task becomes Conversation in every message
type ModelCall struct { Conversation string; Append []model.Message; Read []string }   // Read: messages it has taken in
type Opened struct { Conversation, Kind string; History []model.Message; Resting bool; Reminder string } // replaces TaskAssigned
type Deliver struct { Conversation string; ID string; Message model.Message }
type ModelResult struct { Conversation string; Reply model.Message; Reminder string; Err *Error }
type ToolResult struct { Conversation string; Result model.ToolResult; Rest bool }     // Rest: wait for Deliver before calling the model
type Closed struct { Conversation string }                             // replaces TaskCancelled
```

The reminder rule moves from the engine to control, which knows what a conversation may wait for. An empty `Reminder` means that it may rest.

- [ ] **Step 1: Write the failing tests**

```go
func TestMigrateFromM1(t *testing.T)
// load testdata/m1.sql (one finished run, one Running run with 2 turns and a reserved line), migrate:
// both runs show their task "root"; the turns come back in order; used totals are unchanged; the running one finishes on a host
func TestDeliverWakes(t *testing.T)            // engine: resting, Deliver: ModelCall with the message appended and its ID in Read
func TestDeliverDuringCall(t *testing.T)       // engine: Deliver during a model call is held for the next ModelCall
func TestDeliverDuringTools(t *testing.T)      // engine: added only after the last tool result
func TestRestAllowed(t *testing.T)             // engine: a reply without tools and an empty Reminder: nothing is sent
func TestTwoConversationsAtOnce(t *testing.T)  // host: a stub Control gives two conversations; both model calls are open at the same time
func TestClosedStopsItsCallOnly(t *testing.T)  // host: closing one cancels its call, and the other's reply is committed
func TestDeniedOnceAfterCrash(t *testing.T)    // kill after DenyTool: one tool.denied entry, one tool result
func TestOneBadAgent(t *testing.T)             // StartAgent fails for one agent: the other still starts in the same Sync
func TestCancelIsNoCrash(t *testing.T)         // cancel between steps: no "agent crashed" log line
func TestRoleLimitBlocksTask(t *testing.T)     // replaces TestRoleLimitIsNamed: task Blocked, BudgetExceeded, Limit{role, turns}; agent not Paused
```

- [ ] **Step 2:** `go test ./internal/...` fails to compile.
- [ ] **Step 3: Implement.** `testdata/m1.sql` is a dump written by the M1 code at `8def483`. `talk` holds what `agent` held for its one task: history, `caching`, `calling`, `acting`, queued tools, and its own `context`. The actor keeps a map of them. On `look{}` it calls `Work` outside the actor, opens and closes conversations to match, and delivers messages that it has not delivered since it started. The host sends `look{}` when an agent's `Mark` rises. The role's budget counts by conversation.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `refactor: several conversations for each agent`

### Task 3: Plans, placement and the controller

**Files:** Create `internal/control/{plan,reconcile}.go`, `internal/controller/controller.go`; modify `internal/control/{runs,tasks,ledger}.go`, `internal/host/{host,prompt}.go`, `internal/server/dev.go`; test `internal/control/plan_test.go`, `internal/controller/controller_test.go`.

**Interfaces**
- Consumes: `spec.Fill`, `Control.Changed`.
- Produces:

```go
func (c *Control) ActiveRuns(ctx) ([]string, error)                    // runs that have not ended
func (c *Control) Reconcile(ctx, runUID string, now time.Time) error   // one transaction; safe to repeat
type Task struct { /* as before, plus */ Name, Member, Agent, Parent string; DependsOn []string; Round int; Limit *Limit }
type RunStatus struct { Run; Agents []AgentStatus; Tasks []Task; Result *Result }  // Task is gone

// package controller
func New(c Control, log *slog.Logger) *Controller                      // Control: ActiveRuns, Reconcile, Changed
func (c *Controller) Run(ctx context.Context) error                    // on every change, and every 500 ms
```

`Reconcile`, in this order, while the run is unfinished:

1. Fail tasks past their deadline, and their subtasks.
2. `Pending` with every dependency succeeded: `Queued`. With one failed or cancelled: `Failed`, reason `DependencyFailed`, or `Queued` if `onDependencyFailure: run`.
3. A failed agent's running tasks: `Blocked`, reason `AgentFailed`. When it has been resumed: `Running` again.
4. If the run is not paused, give each `Queued` task to the member's agent with spare capacity and the fewest open tasks, by priority and then age. `Paused` and `Failed` agents are passed over. This opens the task's conversation. A task waiting only on its own subtasks does not use capacity.
5. End the run if `root` ended, or with no entrypoint, if every planned task ended: `Succeeded` if all did, otherwise `Failed` with `TaskFailed`.

- [ ] **Step 1: Write the failing tests**

```go
func TestPlanOrder(t *testing.T)          // a, b, then c on both: c Pending until both succeed, and its first message has both results by name
func TestPlanThenEntrypoint(t *testing.T) // planned tasks have parent root; root starts last and has every result
func TestPlanResult(t *testing.T)         // no entrypoint, two final tasks x and y: Text has a heading for each; Data == {"x": ..., "y": ...}
func TestDependencyFails(t *testing.T)    // a fails: c Failed with DependencyFailed, unrelated b finishes, then the run is Failed with TaskFailed
func TestRunAnyway(t *testing.T)          // onDependencyFailure run: c starts and its input names a's failure
func TestPlacement(t *testing.T)          // writer count 2, three tasks: writer-0, writer-1, one Queued; it goes to the first to finish
func TestReconcileTwice(t *testing.T)     // a second call changes no row and adds no audit entry
func TestParametersFilled(t *testing.T)   // run input and plan input have the value, or the default; a later team edit changes nothing
func TestAgentFailed(t *testing.T)        // crash limit reached: its task Blocked with AgentFailed; `run resume` continues it to Succeeded
func TestTaskBudget(t *testing.T)         // task budget 3000: it is Blocked with Limit{task, tokens}; a sibling goes on
func TestControllerKeepsGoing(t *testing.T) // Reconcile fails for one run: logged once a minute at most, other runs advance
func TestApplyDuringRun(t *testing.T)     // A8: apply a new Role and member during a run: the run keeps its agents, and the next has the new one
```

- [ ] **Step 2:** `go test ./internal/control/ ./internal/controller/` fails to compile.
- [ ] **Step 3: Implement.** `createRun` adds an agent for each member and index, `Idle` until it has work, and fills templates before storing tasks. `ExpireTasks` is removed; cleaning old operation keys moves to the controller, once an hour. What a task has used, for its own budget, is its ledger lines plus, for each subtask, the larger of what that used and, while unfinished, its budget.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: plans, task placement and the controller`

### Task 4: Messages

**Files:** Create `internal/control/{messages,contacts}.go`; modify `reconcile.go`, `internal/audit/actions.go`; test `internal/control/messages_test.go`.

**Interfaces**
- Consumes: `policy.Message`, `policy.Permitted`.
- Produces:

```go
type Outgoing struct { ID, To, Kind, Type, Text string; Data json.RawMessage; Deadline time.Duration }
type Accepted struct { Number int64; Agent string; Busy bool }
type Answer struct { Number int64; From, Text string; Data json.RawMessage; Error string }
func MessageID(conversation, callID string) string                     // UUID version 5
func (c *Control) SendMessage(ctx, AgentRef, conversation string, m Outgoing, record func(Accepted) *model.Message) (Accepted, error)
func (c *Control) Reply(ctx, AgentRef, conversation string, number int64, r Outgoing, refuse bool, record ...model.Message) error
func (c *Control) Answers(ctx, AgentRef, conversation string, numbers []int64, record func([]Answer) model.Message) (done bool, err error)
func (c *Control) SetTimer(ctx, AgentRef, conversation string, after time.Duration, note string, record ...model.Message) error
func (c *Control) Contacts(ctx, agentUID, query string) (ContactList, error)  // ContactList{Contacts []Contact; More bool}
type Contact struct { Address, Description string; Allowed []policy.Allowed; Agents []ContactAgent } // ContactAgent{Address, State string; Waiting int}
func (c *Control) CanSend(ctx, run spec.Key, from, to, kind, typ string) (policy.Decision, error)
```

`SendMessage` checks in this order, in one transaction: known type and schema (`InvalidMessage`), size, recipient (`UnknownRecipient`), policy (`Denied`), depth and thread length (`LoopLimit`), inbox (`InboxFull`). The same `ID` again returns the first outcome. Refusals add a `message.denied` entry and count toward the 30 a minute.

- [ ] **Step 1: Write the failing tests**

```go
func TestSendAccepted(t *testing.T)       // tell to "writer": the idle agent gets it, then the one with the shorter inbox; never the sender
func TestSendRefused(t *testing.T)        // one row for each code above; nothing in any inbox; one message.denied entry with the code, without the body
func TestSendTwice(t *testing.T)          // the same ID: one message, the same number
func TestGroupAddress(t *testing.T)       // "workers" when only writer is permitted: Denied
func TestRouting(t *testing.T)            // from the lead about its subtask: the writer's task conversation; about anything else: its general one
func TestReadOnce(t *testing.T)           // CommitReply with Read, twice after a restart: consumed once; without a commit it is unread again
func TestInOrder(t *testing.T)            // 100 messages come back from Work in order
func TestReply(t *testing.T)              // allowed without a rule, once, to the asker only; a second one: InvalidMessage; refuse: Answer.Error Refused
func TestAskTimesOut(t *testing.T)        // past the deadline: Timeout, one message.deadLettered entry; a late reply is refused
func TestRecipientFailed(t *testing.T)    // the agent fails, or its conversation closes unanswered: RecipientFailed
func TestWaitCycle(t *testing.T)          // a waits on b, then b waits on a: WaitCycle, and also through a third agent;
                                          // no cycle if b would answer in a conversation that is not waiting
func TestUnreadMovesOnFinish(t *testing.T) // a tell unread when the task finishes is in the general conversation; its own open asks are withdrawn
func TestThreadLimits(t *testing.T)       // depth 17 and message 201 of a thread: LoopLimit
func TestTimer(t *testing.T)              // fires as a notice in its conversation; dropped with it; an 11th open timer is refused
func TestContacts(t *testing.T)           // A21: writer and workers rules as in small-team; checker's name and "zzz" give the same empty list
func TestContactsAgreeWithCanSend(t *testing.T) // for every pair, kind and type in small-team, and 200 random teams
```

- [ ] **Step 2:** `go test ./internal/control/` fails to compile.
- [ ] **Step 3: Implement.** The conversation is chosen when the message is accepted: the recipient's open one for the sender's task, its parent or a subtask, newest first, and otherwise the general one, created on first use. Dead-lettering after a deadline, 24 hours or a failed recipient, and firing timers, are steps in `Reconcile`. `waiting_for` holds the message IDs that a conversation is blocked on. Because the run is locked, two waits cannot start at the same instant, which closes the gap that the spec mentions. Correct that sentence in `05-coordination.md`.
- [ ] **Step 4:** `go test -race ./internal/control/` passes.
- [ ] **Step 5: Commit** `feat: messages between agents`

### Task 5: Message tools and the general conversation

**Files:** Modify `internal/host/{agent,talk,tools,prompt}.go`, `internal/model/scripted.go`; test `internal/host/messages_test.go`, `internal/host/helpers_test.go`, `internal/model/scripted_test.go`, `test/e2e/crash_test.go`.

**Interfaces**
- Consumes: Task 4.
- Produces: `func toolsFor(a control.Assignment, kind string) []builtinTool`, and in `tools.go` the result `errPending`: keep the call open and run it again after the next change.

| Tool | Arguments | Offered when |
|---|---|---|
| `send` | `{to, text, type?, data?}` | A rule lets this member `tell` someone |
| `ask` | `{to, text, type?, data?, wait?: true, deadline?}` | A rule lets it `ask` someone |
| `await` | `{messages: [m12]}` | As `ask` |
| `reply` | `{message, text, data?, refuse?}` | A rule lets someone `ask` it |
| `contacts` | `{query?}` | Always |
| `set_timer` | `{after, note}` | Always; 1 second to 24 hours |

In scripts, `match` may be a list, of which every text must appear, and `$message` in an argument stands for the newest message number in the request.

- [ ] **Step 1: Write the failing tests**

```go
func TestAskAndReply(t *testing.T)        // lead asks and waits; writer answers in its general conversation; the answer is the lead's tool result
func TestAskWithoutWaiting(t *testing.T)  // the lead goes on; the reply is delivered as a message; await on it returns at once
func TestAnswerWhileWorking(t *testing.T) // A11 in small: writer's task call has delay 2s, and the question is answered before it ends
func TestPlainTextAnswer(t *testing.T)    // text instead of reply: reminded once, then the asker gets RecipientFailed
func TestDeniedMessage(t *testing.T)      // writer sends to checker: tool result Denied saying what it may do; the run goes on
func TestPauseWhileWaiting(t *testing.T)  // paused during a blocking ask and resumed: the answer still arrives, and there is one question
func TestOpeningNamesContacts(t *testing.T) // members, descriptions and kinds; identical in every request of a conversation
func TestGeneralIsLimited(t *testing.T)   // no task_complete there; its first message has a one-line summary of the agent's tasks
func TestTimerWakes(t *testing.T)         // a task that set a timer rests without a reminder, then continues
func TestScriptMatchesAll(t *testing.T)
func TestKillWhileWaiting(t *testing.T)   // e2e: SIGKILL during a blocking ask, start again: one ask in the inbox, one answer, run Succeeded
```

- [ ] **Step 2:** `go test ./internal/host/ ./internal/model/` fails to compile.
- [ ] **Step 3: Implement.** Tool errors carry the code and a next step, such as "Denied: no rule lets you tell checker. Use contacts to see whom you may message." Incoming messages read `Message m12 from r1/lead-0 (ask). Answer with reply.`, then the text. Message IDs rely on call IDs being unique in a conversation. Scripts guarantee that, and M4 must do so for real providers.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: message tools and general conversations`

### Task 6: Assigning tasks

**Files:** Modify `internal/control/{tasks,reconcile}.go`, `internal/host/{tools,prompt}.go`; test `internal/control/assign_test.go`, `internal/host/assign_test.go`.

**Interfaces - Produces:**

```go
type NewTask struct { Name, Assignee, Text string; Data json.RawMessage; DependsOn []string; OnDependencyFailure string
    Review *spec.Review; ResultSchema json.RawMessage; Deadline time.Duration; Budget spec.Budget }  // Assignee: a member or an agent
func (c *Control) CreateTask(ctx, AgentRef, conversation string, t NewTask, record ...model.Message) error
func (c *Control) CancelTask(ctx, AgentRef, conversation, name string, record ...model.Message) error
func (c *Control) TaskStatus(ctx, AgentRef, conversation string) ([]Task, error)   // its own task, and the subtasks it created
```

| Tool | Offered when |
|---|---|
| `task_create` | It holds `assign` over someone; task conversations only |
| `task_cancel` | It holds `cancel` over someone; task conversations only |
| `task_status` | It holds either; also in the general conversation |

- [ ] **Step 1: Write the failing tests**

```go
func TestCreateTask(t *testing.T)         // parent is the creator's task; deadline defaults to the parent's; task.created names the agent as actor
func TestCreateTaskRefused(t *testing.T)
// no assign over the assignee: Denied, one tool.denied entry; a taken name: InvalidRequest; unknown dependency: NotFound;
// a budget above what the parent has left: BudgetExceeded; a deadline past the parent's: InvalidRequest
func TestCannotFinishWithSubtasks(t *testing.T) // task_complete: SubtasksOpen naming them, and the task stays Running
func TestCreatorIsTold(t *testing.T)      // a subtask that succeeds, fails or blocks: one notice, with the result or reason, in the creator's conversation
func TestCancelCascades(t *testing.T)     // a, its child b, its child c: all Cancelled; one task.finished entry for each
func TestLeadDelegates(t *testing.T)      // host: the lead creates two, rests without a reminder, gets both results, finishes; the run succeeds
func TestLeadIsNotLockedUp(t *testing.T)  // lead with maxConcurrentTasks 1 waiting on subtasks can take another task
func TestBlockedSubtaskSurfaces(t *testing.T) // the subtask blocks and the lead does nothing: the lead is reminded, then Blocked, and the run shows both
```

- [ ] **Step 2:** `go test ./internal/control/ ./internal/host/` fails to compile.
- [ ] **Step 3: Implement.** Only the subtasks of the caller's own task can be cancelled.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: agents assign and cancel tasks`

### Task 7: Reviews

**Files:** Create `internal/control/reviews.go`; modify `tasks.go`, `reconcile.go`, `internal/host/{tools,prompt}.go`, `internal/audit/actions.go`; test `internal/control/reviews_test.go`, `internal/host/review_test.go`.

**Interfaces - Produces:**

```go
type ReviewWork struct { UID string; Round int; Result Result; Earlier []string }  // Earlier: reasons given in past rounds
func (c *Control) DecideReview(ctx, AgentRef, conversation string, approve bool, reasons string, record ...model.Message) error
```

`task_review {decision: approve | reject, reasons?}` is offered only in a review conversation. `reasons` is required to reject. New audit actions: `review.requested`, `review.decided`.

- [ ] **Step 1: Write the failing tests**

```go
func TestApproved(t *testing.T)           // task_complete: InReview, then Succeeded; its dependents start only after approval
func TestRejectedThenApproved(t *testing.T) // the assignee gets the reasons in the same conversation; round 2 has a new review conversation listing them
func TestMaxRounds(t *testing.T)          // third rejection: Blocked with ReviewRejected, and the creator is told
func TestReviewerStalls(t *testing.T)     // rests twice without deciding: the task is Blocked with ReviewStalled
func TestOnlyTheReviewerDecides(t *testing.T) // another agent, or a second decision: refused; the assignee is never chosen
func TestReviewedInputs(t *testing.T)     // the review's first message has the task, its result and earlier reasons
func TestReviewSurvivesCrash(t *testing.T) // host: kill the reviewer during its call: one review, one decision, run Succeeded
func TestNoCallWhileInReview(t *testing.T) // the assignee makes no model call between handing in and the decision
```

- [ ] **Step 2:** `go test ./internal/control/ ./internal/host/` fails to compile.
- [ ] **Step 3: Implement.** `Reconcile` places a review on an agent of the `by` member, chosen as for tasks but without using capacity, since a review must not wait for unrelated work. Review calls count toward the run and the reviewer's role budget, not the task's.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: reviews`

### Task 8: API and CLI

**Files:** Modify `internal/control/{runs,reads}.go`, `internal/server/routes.go`, `internal/cli/{cli,run}.go`; create `internal/cli/task.go`; test `internal/server/server_test.go`, `internal/cli/cli_test.go`.

| Route under `/v1/projects/{p}/teamruns/{name}` | Command |
|---|---|
| `GET /agents/{agent}/transcript`: conversations, each with its kind, task and turns. Replaces `/transcript` | `agent transcript RUN/AGENT [--task NAME]` |
| `GET /agents/{agent}/contacts?query=` | `contacts RUN/AGENT [WORD]` |
| `GET /can-send?from=&to=&kind=&type=` | `can-send RUN/AGENT TO KIND [TYPE]`; prints the rule; exit 1 if refused |
| `POST /agents/{agent}/{pause,resume}` | `agent pause`, `agent resume`, `agent list RUN` |
| `POST /tasks/{task}/cancel` | `task cancel RUN/TASK` |
| `POST /tasks/{task}/resume` with `{text}` | `task resume RUN/TASK "text"` |
| - (from the run's status) | `task list RUN`, `task show RUN/TASK` |

`run TEAM "request"` gains `--param K=V`, repeatable. New audit actions: `agent.resumed`, `task.resumed`.

- [ ] **Step 1: Write the failing tests**

```go
func TestRunShowTeam(t *testing.T)        // tasks in creation order, indented under their parent, with phase, reason and agent; then agents
func TestFollowTeam(t *testing.T)         // prints a line only for what changed: "  build  Running  r1/writer-0"
func TestParams(t *testing.T)             // --param tone=formal reaches the task; an unknown or missing one names the parameter
func TestTaskResume(t *testing.T)         // a Blocked task continues with the text; a task that is not blocked is refused; ReviewRejected starts again at round 1
func TestTaskCancel(t *testing.T)         // cancelling root is refused, with "use `specter run cancel`"
func TestAgentPause(t *testing.T)         // it takes no new task, still accepts messages, and `run resume` leaves it paused
func TestContactsCommand(t *testing.T)    // A21 through the CLI, including state paused on the second call
func TestStuckTeam(t *testing.T)          // --follow stops when nothing can go on, naming the task, the reason and the command to use;
                                          // it goes on while another task is still running
func TestTranscripts(t *testing.T)        // one agent's conversations only; one transcript.read entry
```

- [ ] **Step 2:** `go test ./internal/server/ ./internal/cli/` fails to compile.
- [ ] **Step 3: Implement.** The CLI removes control characters from all new output, as it does now.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: team commands`

### Task 9: Acceptance, example and documents

**Files:** Create `examples/small-team/{team,script}.yaml`, `test/e2e/team_test.go`; modify `README`, `docs/spec/{02-resources,03-agents-and-sandboxes,05-coordination,08-operations,10-roadmap}.md`, `docs/superpowers/plans/2026-12-24-phase-1.md`.

The example is not tied to any one field of work: three agents gather notes in parallel, a checker reviews one of them, and a lead asks one question and writes the summary.

- [ ] **Step 1: Write the failing tests**

```go
func TestTeamQuickstart(t *testing.T)     // the README's team commands, as written; `usage` equals the script's total; every audit action expected, in order
func TestVisitOrder(t *testing.T)         // A12's order: three planned tasks overlap in time; the check starts after all three;
                                          // one agent's message to another is Denied, and the run succeeds
func TestContactsAcceptance(t *testing.T) // A21, over the API
func TestKillAnywhere(t *testing.T)       // run the example 10 times, each with one SIGKILL at a random moment (seed logged):
                                          // always Succeeded, same result, no task, message, review or audit entry twice
```

- [ ] **Step 2:** `go test ./test/e2e/` fails.
- [ ] **Step 3: Implement**, and bring the spec into line with the decisions above: task names, `task resume`, what the general conversation may do, plain-text answers, the wait check, and which failure notices phase 1 has.
- [ ] **Step 4:** `go vet ./... && go test -race ./...` passes, and `go test -race -count=5 ./internal/host/ ./internal/controller/ ./test/e2e/` too.
- [ ] **Step 5: Commit** `feat: team example and acceptance tests`

## Done when

1. `go vet ./...` and `go test -race ./...` pass from a clean checkout, with no Docker, keys or model calls.
2. A8, A21 and the order and refusal in A12 pass.
3. `kill -9` at any moment of the example loses nothing and records nothing twice.
4. The README's commands for one agent and for a team work as written, and a data folder from M1 still opens.
