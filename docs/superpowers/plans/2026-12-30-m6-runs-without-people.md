# M6: Runs Without People - Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** By default, a run never waits for a person: it ends by itself, and says why. Roles can forbid particular tool calls with `toolRules`.

**Architecture:** `Team.spec.interactive` is copied to the run when it starts. All blocking already goes through one function in `internal/control`; for a run that is not interactive, that function decides between `Blocked`, if the creating agent can help, and failing the task. Agents that would pause themselves fail instead, and the reconcile loop fails what they leave behind. Tool rules are compiled by a small package around CEL, which `spec` uses to check them and `host` to apply them.

**Tech Stack:** As in [M5](2026-12-30-m5-tools-and-sandboxes.md), plus `github.com/google/cel-go` v0.30.0 (Apache 2.0). Tried on Go 1.25.5: it compiles conditions, reports missing keys as errors, and stops at a cost limit. It adds up to about 10 MB to each program that uses it.

**Spec:** [Working without people](../../spec/05-coordination.md#working-without-people), [Tool rules](../../spec/04-tools.md#tool-rules), scenario A22 in the [roadmap](../../spec/10-roadmap.md#acceptance-scenarios), [phase 2 plan](2026-12-30-phase-2.md).

## Decisions made here

1. **`interactive: true` is accepted from now on** and means what phase 1 did: the run waits. The approved outline refused it until M11, but the code exists and is tested, and refusing it would leave no way to choose the old behavior. Approvals, the inbox and `onUncertain: operator` stay `NotYetSupported`, so `InteractiveDisabled` has no use until M11.
2. **Runs that exist when Specter is upgraded stay interactive.** They started under the old rules.
3. **"Can help" means:** the creator's conversation is open, and the message rules let that agent `tell` or `ask` the blocked task's agent. Otherwise failing at once is better than a wait that cannot end. A failed task's creator can still create another.
4. **A task may block three times.** The fourth fails it. Without this, a creator and its helper could go round until the deadline.
5. **A failed agent's tasks fail with the agent's own reason,** such as `ModelError`. They are not handed to another agent, because outside effects may be half done. The creator decides.
6. **Temporary trouble is retried for 1 hour** instead of 10 minutes. Nobody is there to restart the agent, and provider outages often last longer than 10 minutes.
7. **A refused reply in a general conversation ends that conversation,** not the agent. The asker gets `RecipientFailed`.
8. **Audit trouble is the one pause that ends by itself,** a minute later, because failing the run could not be recorded either.
9. **What an operator pauses stays paused.** That is a person's decision, not a wait that Specter caused.
10. **Rules are applied by the host,** where the other checks of a call are. A call that had already started before a crash is settled, not judged again.
11. **A denied call counts as a refusal,** so 30 in a minute stop the agent, as today.

## Global Constraints

Those of [M1](2026-12-24-m1-one-agent.md#global-constraints) to [M5](2026-12-30-m5-tools-and-sandboxes.md#global-constraints) still apply. In addition:

- "By default a run never waits for a person."
- "The value is fixed when a run starts."
- "The first match wins. With no match, an allowed tool runs." "If it fails to evaluate, the call is denied."
- `status.reason` holds only Specter's own words. An agent's text goes to `status.note`.
- `internal/control` changes durable state; locks are taken in the order run, workspace, rest. No CEL evaluation under a lock.
- Only `internal/toolrule` imports CEL.
- `go 1.25.5` stays in `go.mod`. The three jobs on GitHub pass, with at least 80% coverage.
- Work goes to branch `phase-2-m6` and reaches `main` by pull request.

## Review Focus

1. **A run was already going when Specter was upgraded, with a blocked task:** it must not fail on the first start. (Task 1)
2. **A task fails while its agent is in the middle of a tool call or has unanswered questions:** the result of the call is not lost silently, askers get `RecipientFailed`, work claims are freed, and the host does not crash on the closed conversation. (Task 2)
3. **The last agent of a member fails while other tasks are queued for that member, or an operator has paused the only other one:** queued tasks fail in the first case and wait in the second. (Task 3)
4. **A rule's `when` reads an argument the model left out, or loops over a huge list:** the call is denied with an explanation, quickly, and nothing panics. (Task 4)
5. **A secret is in a call's arguments when `specterd` is killed, and stored arguments are masked:** after the restart the rule must not decide differently about a call that had started. (Task 5)

## Files

| File | Responsibility |
|---|---|
| `internal/db/migrations/0010_unattended.sql` | New columns |
| `internal/control/unattended.go` (new) | Who can help, failing a run, what failed agents leave behind |
| `internal/control/tasks.go`, `reconcile.go`, `runs.go`, `assign.go` | Use it |
| `internal/toolrule/toolrule.go` (new) | Compile and evaluate a condition |
| `internal/spec/types.go`, `validate.go`, `validate_team.go` | `interactive`, `toolRules` |
| `internal/host/rules.go` (new) | Find and apply the rule for a call |
| `internal/host/talk.go`, `agent.go`, `servers.go`, `prompt.go`, `task_tools.go` | Use it; patience; what agents are told |
| `internal/cli/run.go` | Show the mode, and hints that fit it |
| `test/e2e/unattended_test.go` (new) | A22 |

### Task 1: The switch

**Files:** Create `0010_unattended.sql`; modify `internal/spec/types.go`, `internal/control/runs.go`, `tasks.go`, `internal/cli/run.go`; tests beside them.

```sql
ALTER TABLE runs ADD COLUMN interactive boolean NOT NULL DEFAULT true; -- runs that exist already
ALTER TABLE runs ALTER COLUMN interactive SET DEFAULT false;
ALTER TABLE tasks ADD COLUMN blocks int NOT NULL DEFAULT 0;
ALTER TABLE agents ADD COLUMN paused_at timestamptz;
```

**Interfaces - Produces:** `spec.Team.Interactive bool` (`json:"interactive,omitempty"`); `control.Run.Interactive bool`; `control.RunStatus.Interactive bool` (`json:"interactive"`).

- [ ] **Step 1: Write failing tests.** `TestInteractiveIsPinned`: a run of a team without the field has `Interactive == false`; the team is then applied with `interactive: true`; the first run is unchanged and a second has `true`; `run.created` has `details.interactive`. `TestMigrateKeepsRunsInteractive`: `dbtest.Upgraded` from `0009_tools.sql` with a blocked task from `testdata`; after `Reconcile` the run has `Interactive == true` and the task is still `Blocked`. In `cli`: `run show` prints `Interactive: yes` only when set.
- [ ] **Step 2:** `go test ./internal/control ./internal/cli -run 'Interactive'` - Expected: FAIL, unknown field.
- [ ] **Step 3: Implement.** `createRun` stores `team.Interactive`; `selectRun` and `scanRun` read the column. Nothing else reads the snapshot's value.
- [ ] **Step 4:** Add `interactive: true` to the test fixtures whose tests resume work: the resume, blocked, budget and review tests in `internal/control`, `internal/host` and `internal/cli`. No assertion changes. Run `go test ./...` - Expected: PASS.
- [ ] **Step 5: Commit** `feat: teams say whether a run may wait for a person`.

### Task 2: Tasks that cannot go on

**Files:** Create `internal/control/unattended.go`, `unattended_test.go`; modify `tasks.go` (`block`, `stopWork`, `endTask`), `assign.go` (`tellCreator`).

**Interfaces - Produces:**

```go
const maxBlocks = 3

// canHelp reports whether the agent that created a task can still help it on.
func (w *write) canHelp(ctx context.Context, run Run, t Task) (bool, error)
```

`block` keeps its signature. If `!run.Interactive`, it calls `endTask(ctx, run, t, "Failed", reason, nil)` when `over != nil`, when `t.blocks == maxBlocks`, or when `canHelp` is false. It stores `note` and `limit_reached` first, so that the status shows them. Otherwise it blocks as before and adds 1 to `blocks`.

- [ ] **Step 1: Write failing tests**, each with a team that is not interactive:
  - `TestRootFails`: `BlockTask(root, "No pen")` gives task and run `Failed`, reason `AgentBlocked`, note `No pen`, and no open conversation.
  - `TestStopReasonsFail`: the same for `ModelRefused`, `ReplyTooLong`, `ContextFull`, `ToolUnavailable`, `NoProgress`.
  - `TestCreatorHelps`: the lead may `tell` the writer; subtask `a` blocks and is `Blocked`; the lead's notice says so; its message sets `a` to `Running`.
  - `TestCreatorCannotReach`: without a message rule, `a` is `Failed` at once, and the lead's notice has the reason and the note.
  - `TestFourthBlockFails`: three rounds of block and message, then the fourth block gives `Failed`.
  - `TestLimitFails`: a task limit gives `Failed` with `BudgetExceeded`, and `Limit` is set.
  - `TestReviewsFail`: `ReviewRejected` after `maxRounds`, and `ReviewStalled`, both fail a planned task.
  - `TestFailedTaskLetsGo` (Review Focus 2): the task had a claim, an unanswered question from another agent, and an unread message; afterwards the claim is free, the asker has `RecipientFailed`, and the message is in the agent's general conversation.
  - `TestIdleCreatorFails`: the lead rests twice with `a` blocked; the lead's root task and the run are `Failed`.
- [ ] **Step 2:** `go test ./internal/control -run 'Root|Stop|Creator|Fourth|Limit|Reviews|LetsGo'` - Expected: FAIL, tasks are `Blocked`.
- [ ] **Step 3: Implement.** `canHelp`: `t.creator` is open, and `mayReach` allows `tell` or `ask` of type `text` from its agent to `t`'s agent. In `stopWork`, skip `abandon` and `passOn` if the task ended, since closing its conversation did both. In `tellCreator`, `Failed` with `AgentBlocked` or `ToolUnavailable` shows the note.
- [ ] **Step 4:** In `internal/host`, `TestBlockedTaskEndsRun`: a scripted model calls `task_block` as root, and the run ends `Failed` with no agent left running. Run `go test ./internal/control ./internal/host` - Expected: PASS.
- [ ] **Step 5: Commit** `feat: a task that nobody can help fails at once`.

### Task 3: Agents, budgets, secrets and outages

**Files:** Modify `internal/control/unattended.go`, `reconcile.go`, `tasks.go` (`SetAgentState`), `internal/host/agent.go`, `talk.go`, `servers.go`.

**Interfaces - Produces:**

```go
// failRun ends a run and all its tasks for a reason that belongs to the run.
func (w *write) failRun(ctx context.Context, run Run, reason string) error
// leaveNone fails tasks that no agent will take or finish. A step of advance, after followAgents.
func (w *write) leaveNone(ctx context.Context, run Run, now time.Time) error
// retryAudit wakes agents that paused with AuditUnavailable over a minute ago. A step of advance.
func (w *write) retryAudit(ctx context.Context, run Run, now time.Time) error
// patience is how long temporary trouble is retried: 1 hour, or 10 minutes in an interactive run.
// Options.Patience, if set, replaces both, for tests.
func (a *agent) patience() time.Duration
```

- [ ] **Step 1: Write failing tests in `control`**, not interactive:
  - `TestPauseBecomesFailure`: `SetAgentState("Paused", r)` for `ModelError`, `TooManyRefusals`, `SecretNotSet` gives agent `Failed` with that reason, and its `Running` and `Blocked` tasks fail with it.
  - `TestRunBudgetEndsRun`: the same call with a run limit gives run `Failed`, `BudgetExceeded`.
  - `TestQueueWithoutAgents` (Review Focus 3): both writers fail, and the queued task fails with `AgentFailed`; with one writer paused by an operator, it stays `Queued`.
  - `TestSecretNotSetFailsRun`: creating the run gives `Failed`, reason `SecretNotSet: <name>`; interactive stays `Pending`.
  - `TestAuditPauseEnds`: paused with `AuditUnavailable`; `Reconcile` at 59 s changes nothing, at 61 s the agent is `Pending`.
- [ ] **Step 2: Write failing tests in `host`:** `TestRefusalInGeneralTalk`: a refused reply ends the conversation, the asker gets `RecipientFailed`, and the agent finishes its own task. `TestPatience`: `patience()` is 1 hour, and 10 minutes if interactive. With `Options.Patience` set to 50 ms, a model that always gives a temporary error fails the agent with `ModelError`; one that recovers within it does not.
- [ ] **Step 3:** Run both - Expected: FAIL.
- [ ] **Step 4: Implement.** `SetAgentState` turns `Paused` into `Failed` unless the reason is `AuditUnavailable`; a limit of level `run` calls `failRun`. `followAgents` ends tasks with the agent's reason. `start` calls `failRun` when a key is unset. `talk.stop` sends general conversations to `StopTask`. `retryFor` gives way to `patience()` in both places that use it.
- [ ] **Step 5:** `go test -race ./internal/control ./internal/host` - Expected: PASS. **Commit** `feat: agents that cannot go on fail instead of waiting`.

### Task 4: Conditions and rules in specs

**Files:** Create `internal/toolrule/toolrule.go`, `toolrule_test.go`; modify `internal/spec/types.go`, `validate.go`; tests in `internal/spec/tools_test.go`.

**Interfaces - Produces:**

```go
package toolrule

type Input struct {
	Args                             json.RawMessage
	Task, Agent, Member, Run, Team string
}
type Condition struct{ /* a compiled program */ }

func Compile(when string) (*Condition, error)          // "" always holds; at most 4 KiB
func (c *Condition) Holds(ctx context.Context, in Input) (bool, error)
func Matches(pattern, tool string) bool                // "server/*" matches "server/x"
```

```go
package spec

type ToolRule struct {
	Tool   string `json:"tool"`
	When   string `json:"when,omitempty"`
	Action string `json:"action"` // allow, deny or approve
	Reason string `json:"reason,omitempty"`
}
var BuiltinTools []string // a test in host keeps it equal to the tools that exist
```

- [ ] **Step 1: Write failing tests.** `TestHolds`, a table: `args.n == 7` and `args.n > 5` with `{"n":7}` are true; `args.path.startsWith("/docs/")`; `run.team == "t" && agent.member == "coder"`; `args.missing == "x"` is an error; `has(args.missing)` is false; `args.s` with a string value is an error, not true. `TestCompileRefuses`: a syntax error, an unknown variable, `"text"`, and 5,000 characters. `TestCostLimit` (Review Focus 4): three nested `all` over 200 items fail in under a second. `TestToolRuleProblems`: `approve` is `NotYetSupported`; action `block`, an invalid `when`, `shel`, `browser/unlisted` and `other/*` are refused with the field's path; `reason` over 500 characters is refused.
- [ ] **Step 2:** `go test ./internal/toolrule ./internal/spec` - Expected: FAIL, no package.
- [ ] **Step 3: Implement.** `export GOTOOLCHAIN=local; go get github.com/google/cel-go@v0.30.0`. Variables `args` (dynamic), `task`, `agent`, `run` (maps of strings); `cel.CostLimit(100_000)`; the output type must be `bool` or dynamic. A dynamic result that is not a bool is an error.
- [ ] **Step 4:** Same command - Expected: PASS. `go mod tidy -diff` prints nothing, and `go.mod` still says `go 1.25.5`. Record how much `bin/specterd` grew.
- [ ] **Step 5: Commit** `feat: tool rules in roles, with conditions in CEL`.

### Task 5: Rules on every call

**Files:** Create `internal/host/rules.go`, `rules_test.go`; modify `internal/host/talk.go`, `host.go` (interface), `internal/control/tasks.go` (`DenyTool`).

**Interfaces - Produces:**

```go
type verdict struct {
	Denied bool
	Rule   int    // which rule decided, from 1; 0 for none
	Text   string // for the model
}
func (t *talk) judge(ctx context.Context, b builtinTool, args json.RawMessage) verdict
```

`Control.DenyTool` gets a `rule int` after `code`; if it is not 0, `tool.denied` has `details.rule`.

- [ ] **Step 1: Write failing tests** with a scripted model and a test tool server: `TestRuleDenies`: `{tool: files/write, when: 'args.path == "/etc"', action: deny, reason: "Stay in the workspace."}`; the server gets no call, the model gets `ToolDenied` with the reason, and one `tool.denied` entry has `rule: 1`. `TestFirstRuleWins`: `allow` before `deny` lets the call through. `TestRuleOnBuiltin`: `workspace_write` is denied by path. `TestRuleFailsClosed`: a missing argument denies, and the text names it. `TestStartedCallIsNotJudged` (Review Focus 5): a `write` call with a secret in its arguments starts, the host is killed, and after the restart the model gets `ToolOutcomeUnknown`, not `ToolDenied`.
- [ ] **Step 2:** `go test ./internal/host -run Rule` - Expected: FAIL, the calls run.
- [ ] **Step 3: Implement.** `callTool` calls `judge` after `checkArgs` and before the call is recorded as started. Conditions are compiled once per agent start. A server's tool is matched as `server/tool`, not by the model's name `server__tool`.
- [ ] **Step 4:** `go test -race ./internal/host ./internal/control` - Expected: PASS. **Commit** `feat: tool rules decide about every call`.

### Task 6: What agents and people are told

**Files:** Modify `internal/host/prompt.go`, `task_tools.go`, `internal/cli/run.go`, `README.md` (quick start only), `docs/spec/05-coordination.md`, `02-resources.md`, `10-roadmap.md`.

- [ ] **Step 1: Write failing tests.** `TestOpeningWithoutPeople`: a task's opening has, only if not interactive: `Nobody watches this run. Do not ask for confirmation or wait for a person. Decide for yourself, or call task_block and say what is missing.` The opening is the same bytes at every start. `TestFollowFailedRun`: `run show --follow` of a failed run exits 1 and names each failed task, its reason and note, and suggests no `resume` command.
- [ ] **Step 2:** Run - Expected: FAIL. **Step 3: Implement.** For a budget, the hint is to raise the limit and start another run; for `SecretNotSet`, `specter secret set`, then another run.
- [ ] **Step 4:** Correct the README's sentence about blocked tasks. In the spec, mark what is built. Check that every example still applies. `go test ./...` - Expected: PASS.
- [ ] **Step 5: Commit** `docs: runs without people`.

### Task 7: A22, end to end

**Files:** Create `test/e2e/unattended_test.go`.

- [ ] **Step 1: Write the test** with built programs, the scripted model service and a 24-hour deadline. One run per row, all at once: `task_block`; a refused reply; a task, role and run budget; a model service that refuses the key; a result rejected in every round; a reviewer that never decides; a local tool server where no container runtime is set up, which fails without retries; an unset secret. Each must be `Failed` with its reason within 60 seconds, without any command after `apply`. Another run's lead helps a blocked subtask with a message, and succeeds. At the end, no agent is `Active`, `Paused` or `Pending`.
- [ ] **Step 2:** `go test ./test/e2e -run Unattended -count=3` - Expected: PASS. Then make `canHelp` return true always: Expected: FAIL. Undo that.
- [ ] **Step 3:** Run everything: `go vet ./...`, `gofmt -l internal cmd test`, `go test ./...`, `go test -race ./internal/...`, and coverage with `.github/coverage.sh` at 80.
- [ ] **Step 4:** Record the results in the phase 2 plan. **Commit** `test: runs end without people`.

Then: one review of the whole branch by a fresh reviewer, fixes with tests, and the user's decision about the pull request. The container tests run on GitHub, since no rootless Docker is set up here. M6 needs no paid model call.
