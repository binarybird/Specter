# C1b: Live Updates, Fleet Lists and Operator Messages - Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A console can show everything that runs, as it changes, without asking again and again, and a person can say something to an agent.

**Architecture:** Triggers in PostgreSQL note which object each transaction changed. A watch is a long answer with one JSON value a line, like `TestToolServer` today: first the present state, then each object again when it has changed. It can go on after a break from the position it last saw. Summaries of runs and agents across projects come from single queries. An operator's message takes the path that `specter task resume` uses already.

**Tech Stack:** As before. No new dependency.

**Spec:** [Console, What the API needs](../../spec/11-console.md#what-the-api-needs), [Operations, API](../../spec/08-operations.md#api)

## What it looks like

```console
$ specter run list --all-projects
$ specter run show fix-login --follow
$ specter agent transcript fix-login/coder-0 --follow
$ specter agent message fix-login/coder-0 "Use the v2 API."
```

```go
err := c.WatchAll(ctx, client.WatchOptions{}, func(e api.Event) error { ... })
```

| Operation | Address | Answer |
|---|---|---|
| `ListProjects` | `GET /v1/projects` | `List[ProjectSummary]`: name, runs by phase, active agents, tokens used |
| `ListAllRuns` | `GET /v1/runs?project&phase&word&after&limit` | `Page[RunSummary]`, newest first |
| `ListAllAgents` | `GET /v1/agents?project&run&state&after&limit` | `Page[AgentSummary]`, by project, run and name |
| `WatchAll` | `GET /v1/watch?project&after` | lines of `Event` |
| `WatchRun` | `GET /v1/projects/{project}/teamruns/{name}/watch?after` | lines of `RunEvent`, with the whole run |
| `WatchTranscript` | `GET .../agents/{agent}/transcript/watch?after` | lines of `TurnEvent` |
| `SendMessage` | `POST .../agents/{agent}/messages` | `Sent`: the message's ID and the task it went to, if any |

## Decisions made here

1. **JSON lines instead of server-sent events.** The spec names server-sent events, whose main advantage is in web pages, and Specter refuses those. The server, the client and the tests can stream lines already, and every language reads them. The spec is changed.
2. **A watch tells the present state, not history.** If a run changes ten times in a moment, the watcher gets the last state once. Consoles need no more, and a slow reader cannot fall behind. What happened in between is in the audit log.
3. **Events:** `reset` (forget what you know; the present state follows), `changed`, `deleted`, and `bookmark` (you are up to date). Each has a `position`. The spec's `added` and `modified` become `changed`, since the reader knows whether it is new. A new watch begins with `reset`.
4. **Going on after a break:** `after=POSITION` sends only what has changed since. Changes are kept for one hour. With an older position, or one from another database, the answer is `410 RevisionExpired`. The Go client reconnects by itself, and starts anew on that error, which the reader sees as a `reset`.
5. **The position is the oldest transaction that was still open** (`pg_snapshot_xmin`), not a counter. With a counter, a transaction that began earlier and ends later would be skipped for good. The price is that something may be sent twice. The server leaves out what it has just sent unchanged, and readers MUST accept repeats.
6. **Triggers write the changes,** not the Go code, so that no present or future statement can forget to. The table is `changes (uid, xid, kind, project, name, deleted, at)`, one row for each object and transaction.
7. **`WatchAll` sends summaries.** A run's `RunSummary` is complete, and other objects come with their kind, project, name and revision only. Sending the whole status of a run with a thousand agents at each step would be too much. `WatchRun` sends the whole run, at most four times a second.
8. **A bookmark comes at least every 15 seconds.** The Go client takes 45 seconds without any line as a lost connection.
9. **A followed transcript** sends turns with their conversation and number; a repeated number replaces the earlier one. Each opening, also after a break, writes one `transcript.read`. What arrives while it is open writes none.
10. **A message from the operator** goes to the agent's newest open task, unless that is in review or has reached a limit that is fixed, and else to its general conversation. It begins with "The operator says:", as with `task resume`. A blocked task goes on, and an idle agent wakes, which uses the run's budget. A paused agent reads it when it is resumed. If the agent has failed or stopped, or the run has ended, the answer is `RecipientFailed`. This works in every team, interactive or not: nothing ever waits for it. The audit log records `operator.messaged` without the text.
11. **Pages get `next`,** an opaque value to pass as `after`. `limit` is 100 if left out, and 500 at most.
12. **At most 100 watches at a time.** More get `429 RateLimited`. A watch holds no database connection between its looks.
13. **`GET /v1/version` lists `watch` and `operator-messages`** among its features.

**Not in C1b:** the console itself (C1c); answers to the operator, which need the inbox (M11); `specter get --watch`; tokens with fewer rights; lists of tasks across runs.

## Global Constraints

Those of [C1a](2027-01-01-c1a-api-and-client.md#global-constraints) and the milestones before it still apply. In addition:

- "**No run ever waits for the console.** Opening, closing or losing it changes nothing." A watch takes no lock that a run needs.
- Only additions to `api/openapi.json`; the pipeline's check must pass.
- `specterd` stops within 5 seconds, also with open watches.
- Work goes to branch `console-live` and reaches `main` by pull request, with at least 80% coverage. No paid model calls.

## Review Focus

1. **A change is never reported:** two transactions overlap, or a table that the status uses has no trigger. (Tasks 1, 3)
2. **A watch outlives its use:** the reader has gone, reads nothing, or the server stops. (Task 3)
3. **The reader comes back** after 1 minute, after 2 hours, and after the database was replaced. (Tasks 1, 3, 4)
4. **A run or project is deleted,** and created again with the same name, while it is watched. (Task 3)
5. **An operator's message arrives at a bad moment:** the task is in review, blocked, over its limit or just ending; the text holds a secret; the request is repeated. (Task 5)

## Files

| File | Responsibility |
|---|---|
| `internal/db/migrations/0012_changes.sql` (new) | Table `changes`, its horizon, triggers, `turns.xid` |
| `internal/control/changes.go` (new) | Position, what changed since, forgetting old changes |
| `internal/control/fleet.go` (new) | Summaries of projects, runs and agents |
| `internal/control/operate.go` | `SendMessage`, `TurnsSince` |
| `internal/server/watch.go` (new) | The three watches, their number and end |
| `api/live.go` (new) | `Event`, `RunEvent`, `TurnEvent`, `RunSummary`, `AgentSummary`, `ProjectSummary`, `MessageRequest`, `Sent` |
| `client/watch.go` (new) | Reading lines, reconnecting |
| `internal/cli/{run,task}.go` | `--follow`, `--all-projects`, `agent message` |

---

### Task 1: What changed since

**Files:** Create `internal/db/migrations/0012_changes.sql`, `internal/control/changes.go`; modify `internal/control/reconcile.go` (`DeleteOldOperations`); test `internal/control/changes_test.go`.

**Interfaces:** Produces `type ChangedObject struct { UID string; Key spec.Key; Revision int64; Deleted bool }`, `(*Control) ChangesSince(ctx, position string, project string) (all []ChangedObject, next string, err error)`, where an empty `position` returns everything that exists; an expired or impossible one is refused with `RevisionExpired`.

- [ ] **Step 1: Write failing tests.**
  - `TestChangesOverlap`: transaction A writes to run `r1` and stays open; B changes `r2` and commits; `ChangesSince` gives `r2`; A commits; the next call from the returned position gives `r1`.
  - `TestEveryStatusChangeIsNoted`: one change to each of `objects`, `runs`, `agents`, `tasks`, `reviews`, `ledger`, `escalations`, `commits`, `records`, `artifacts`, `work_items` is followed by exactly its run or object.
  - `TestDeletedIsNoted`: a deleted run is reported once with its key and `Deleted`, though its parts go in the same transaction.
  - `TestChangesExpire`: after `DeleteOldOperations` at now + 61 minutes, the old position gives `RevisionExpired`, and so does a position above the database's newest transaction. One from before, with nothing deleted since, still works.
- [ ] **Step 2:** `go test ./internal/control -run Change` - Expected: FAIL.
- [ ] **Step 3: Implement.** The position and the rows come from one repeatable read transaction: `pg_snapshot_xmin(pg_current_snapshot())` and `xid >= position`. Triggers on parts of a run insert its `uid` only, `ON CONFLICT (uid, xid) DO UPDATE SET deleted = changes.deleted OR excluded.deleted`; the trigger on `objects` also fills in kind, project and name. On `agents` the trigger ignores updates of `mark` alone. The horizon is the highest `xid` that was forgotten.
- [ ] **Step 4:** the same command, then `go test ./internal/control ./internal/db` - Expected: PASS. **Commit** `feat: the database notes what changed`.

### Task 2: Lists across projects

**Files:** Create `api/live.go`, `internal/control/fleet.go`; modify `api/values.go` (`Page.Next string json:"next,omitempty"`), `internal/server/routes.go`, `client/operations.go`; regenerate `api/openapi.json`; test `internal/control/fleet_test.go`, `internal/server/fleet_test.go`.

**Interfaces:** Produces
- `api.RunSummary{UID, Project, Name, Team, Phase, Reason string; Paused, Interactive bool; CreatedAt time.Time; EndedAt *time.Time; Budget, Used Budget; Tasks TaskCounts; Agents AgentCounts}`; `TaskCounts{Total, Ended, Failed, Blocked int}`; `AgentCounts{Total, Active, Paused, Failed int}`; `AgentSummary{Project, Run, Address, State, Reason, Message, Task string; Waiting bool}`; `ProjectSummary{Name string; Runs map[string]int; ActiveAgents int; Used Budget}`
- `(*Control) Runs(ctx, FleetFilter) ([]api.RunSummary, next string, error)`, `Agents`, `Projects`; `FleetFilter{Project, Run, Phase, State, Word, After string; Limit int; UIDs []string}`
- client methods `(*Client) ListProjects(ctx)`, `ListAllRuns(ctx, RunFilter)`, `ListAllAgents(ctx, AgentFilter)`

- [ ] **Step 1: Write failing tests.** `TestFleet`: two projects with three runs (running with a blocked task, paused, failed) give these counts, and `Used` equals that of `GetObject`. `TestFleetPages`: with `limit=1`, `next` leads through all runs once, though another run starts after the first page. `TestFleetFilters`: each filter alone; an unknown phase gives an empty page, a bad `after` or `limit` `InvalidRequest`. `TestFleetIsOneQuery`: 300 runs take as many statements as 3.
- [ ] **Step 2:** `go test ./internal/control ./internal/server -run Fleet` - Expected: FAIL.
- [ ] **Step 3: Implement,** with one statement for each list, and pages by `(created_at, uid)` or `(project, run, member, idx)`.
- [ ] **Step 4:** the same command, `go test ./internal/server -run OpenAPIFile -update`, then `go test ./api ./client ./internal/server ./internal/control` and `go run ./.github/compat` against the file of `main` - Expected: PASS. **Commit** `feat: runs and agents of all projects in one list`.

### Task 3: Watches

**Files:** Create `internal/server/watch.go`; modify `internal/server/{routes,server,dev}.go`, `api/{live,errors}.go` (`RateLimited`, `RevisionExpired`), `internal/control/operate.go`; test `internal/server/watch_test.go`.

**Interfaces:**
- Consumes: `ChangesSince`, `Runs` with `UIDs`, `Changed()`, the `stream` type of `tools.go`.
- Produces: `api.Event{Type, Position string; Object *api.ObjectRef; Run *api.RunSummary}` with `ObjectRef{UID string; Key; Revision int64}`, `api.RunEvent{Type, Position string; Run *api.Run}`, `api.TurnEvent{Type, Position, Conversation, Kind, Task string; Number int64; Turn *api.Turn}`; `(*Control) TurnsSince(ctx, agentUID, position string) ([]NumberedTurn, next string, err error)`.

- [ ] **Step 1: Write failing tests,** against a real server:
  - `TestWatchAll`: `reset`, all objects, `bookmark`; after `PauseRun` a `changed` with `paused`; after a delete a `deleted`; with `project`, nothing of other projects.
  - `TestWatchRunMatchesGet`: while a scripted run goes from start to end, the last event before each bookmark equals `GetObject`, and the end is `Succeeded`.
  - `TestWatchRunGone`: the run is deleted and created again under the same name: `deleted`, then `changed` with another UID.
  - `TestWatchGoesOn`: with `after`, only later changes come and no `reset`; an expired one gives 410 as an ordinary error answer.
  - `TestWatchTranscript`: each turn once and in order; one `transcript.read` for the opening; secrets and `raw` do not appear.
  - `TestWatchEnds`: the count of open watches returns to 0 when the reader closes, and when it stops reading for the write limit of 30 seconds (shortened in the test). `Dev` returns within 5 seconds with a watch open. The 101st watch gets 429.
- [ ] **Step 2:** `go test ./internal/server -run Watch` - Expected: FAIL.
- [ ] **Step 3: Implement** one loop for all three: wait for `Changed()` or one second, at least 250 ms apart; look; send what differs from what was last sent; send a bookmark after a batch and every 15 seconds. The first look happens before the answer begins, so that refusals have their status. `RegisterOnShutdown` ends the watches.
- [ ] **Step 4:** `go test -race ./internal/server` - Expected: PASS. **Commit** `feat: watch runs, projects and transcripts`.

### Task 4: The client follows

**Files:** Create `client/watch.go`; modify `client/client_test.go` (operations whose answer is lines).

**Interfaces:** Produces `(*Client) WatchAll(ctx, WatchOptions{Project, After string}, func(api.Event) error) error`, `(*Project) WatchRun(ctx, name string, WatchOptions, func(api.RunEvent) error) error`, `(*Project) WatchTranscript(ctx, run, agent string, WatchOptions, func(api.TurnEvent) error) error`. They return when `ctx` ends, the function returns an error, or the server refuses for good.

- [ ] **Step 1: Write failing tests.** `TestWatchReconnects`: the server breaks off after an event; the client returns with its last position. `TestWatchStartsAnew`: on `RevisionExpired` it asks again without a position. `TestWatchSilence`: no line for the limit (shortened) counts as a break. `TestWatchStops`: `NotFound`, `Unauthenticated`, an error of the function, and a cancelled context end it at once. `TestWatchLongOutage`: it keeps trying while nothing listens, at most 5 seconds apart, but fails at once if the first connection is refused.
- [ ] **Step 2:** `go test ./client -run Watch` - Expected: FAIL.
- [ ] **Step 3: Implement** on top of `stream`.
- [ ] **Step 4:** `go test -race ./client` - Expected: PASS. **Commit** `feat: the client follows changes`.

### Task 5: Messages from the operator

**Files:** Modify `internal/control/operate.go`, `internal/audit/actions.go` (`"operator.messaged": {[]string{"message"}}`), `internal/server/routes.go`, `client/operations.go`; test `internal/control/operate_test.go`, `internal/server/server_test.go`.

**Interfaces:** Produces `(*Control) SendMessage(ctx, by Caller, k spec.Key, agent, text string) (api.Sent, error)`; `(*Project) SendMessage(ctx, run, agent, text string) (*api.Sent, error)`.

- [ ] **Step 1: Write failing tests.** `TestOperatorMessage`, one case each: a running task gets it in its conversation; an idle agent wakes with a general conversation; a blocked task runs again; a task in review, or over a fixed limit, leaves it to the general conversation; a paused agent stays paused and has it unread; a failed agent and an ended run give `RecipientFailed`; empty text gives `InvalidRequest`, and one over 256 KiB too. The same key sends one message. A known secret is hidden in what is stored. The audit entry has the actor and the message's ID, and not the text. `TestOperatorMessageUnattended`: a run of a team that is not interactive still ends by itself after a message that nobody answers.
- [ ] **Step 2:** `go test ./internal/control ./internal/server -run Operator` - Expected: FAIL.
- [ ] **Step 3: Implement** with `onAgent`, `clean` and `notice`.
- [ ] **Step 4:** the same command - Expected: PASS. **Commit** `feat: the operator can message an agent`.

### Task 6: Commands, documents and the whole check

**Files:** Modify `internal/cli/{cli,run,task}.go`; `docs/spec/{08-operations,10-roadmap,11-console}.md`, `docs/api-clients.md`; test `internal/cli/{cli,team}_test.go`, `test/e2e/team_test.go`.

- [ ] **Step 1: Write failing tests.** `TestFollowWatches`: `run --follow` makes one request for a whole run, prints the same lines as today, and still stops when a run cannot go on: it looks at the last state again after one quiet second, because no event tells it that nothing will happen. `TestTranscriptFollow`, `TestRunListAll`, `TestAgentMessage`: the output of each. In `test/e2e`: `specterd` is killed and started again while `run --follow` runs; the command goes on and ends with the result.
- [ ] **Step 2:** `go test ./internal/cli ./test/e2e -run 'Follow|ListAll|AgentMessage'` - Expected: FAIL.
- [ ] **Step 3: Implement,** and write the documents: watches, lists and messages in `08-operations.md`, with decisions 1 to 5 in place of the present text on watches; C1b as built in `11-console.md` and `10-roadmap.md`; a Python example of a watch in `docs/api-clients.md`, tried against a local server.
- [ ] **Step 4: Measure** with a throwaway script, in about a minute: 200 runs with 5 agents each and 20 watches. Note the time from a change to its event (goal: under 1 second) and what the triggers add to a reply's commit (goal: under 10%). If a goal is missed, say so in the report and do not hide it.
- [ ] **Step 5:** `go vet ./...`, `gofmt`, `go mod tidy -diff`, the whole suite with `.github/coverage.sh` at 80, and the race run - Expected: PASS. **Commit** `feat: specter follows instead of asking again`.

Then: one review of the whole branch by a fresh reviewer, fixes with tests, and the user's decision about the pull request.
