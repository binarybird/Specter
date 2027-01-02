# Operations

## API

JSON over HTTPS at `/v1/projects/{project}/{kind}/{name}`. It supports get, list, apply, delete and [watch](#watches). Actions such as pause and approve are sub-paths. The CLI uses only this public API.

**The description.** [`api/openapi.json`](../../api/openapi.json) describes every operation, type and error in OpenAPI 3.1. The server also serves it, at `/v1/openapi.json`. Tests make every operation succeed and fail, and compare each answer with the file. [Writing an API client](../usage/api-clients.md) shows how to use it.

**The version.** `GET /v1/version` gives the version of the server, that of the API (`v1`), and the optional features that this server has. Like everything else, both need a token.

**Changes within `v1`.** Operations, optional parameters, fields, values and error codes may be added. None is removed, renamed or given another type or meaning, and nothing optional becomes required in a request. Clients MUST ignore fields, and accept values, that they do not know. The pipeline compares the file of each pull request with that of `main`. The definitions inside `spec` follow their own version, `v1alpha1`, and are not compared; see [Upgrades](#upgrades).

Requests from web pages, which carry an `Origin`, are refused.

### Requests and retries

- **Operation ID.** Every request that changes something carries an `Idempotency-Key`, chosen by the caller. The CLI creates one and reuses it on retries. Without one, the request is refused.
- The key, a hash of the request and the outcome are committed with the change and kept for 7 days. The same key and request returns the original outcome. The same key with a different request fails with `IdempotencyConflict`. Keys are separate for each user and host.
- **Request ID.** The server gives every request, including reads, an ID for logs and support.
- **Revisions.** `If-Match` with a revision refuses the change if the object has moved on. Pause, resume and cancel do not need it.
- **Lists** that can be long return a page, and `more` says whether something was left out. The lists of all runs and of all agents give an opaque `next` with it, to pass as `after`; `limit` is 100 if left out, and 500 at most. Planned: the same for every list.
- **Rate limits** default to 20 requests a second per user and 1,000 per host. Over the limit gives `RateLimited` and a time to retry.

Each request is checked in this order: TLS, authentication, rate limit, permission, request format, idempotency, validation, then revision. A caller without permission learns nothing about whether an object exists.

### Across projects

`GET /v1/projects` shows what goes on in each project. `GET /v1/runs` lists the runs of all projects, newest first, with their tasks and agents counted. `GET /v1/agents` lists all agents by project, run and name. The server filters them, as there may be thousands.

### Watches

A watch is an answer that goes on, with one JSON value a line. There are three: of everything (`/v1/watch`, or one project of it), of one run, and of one agent's transcript.

| Event | Meaning |
|---|---|
| `reset` | Forget what you know. Everything there is follows |
| `changed` | Something is new or has changed, and this is how it is now |
| `deleted` | Something is gone |
| `bookmark` | You are up to date. To go on from here later, pass its `position` as `after` |

- **It tells how things are, not what happened.** If a run changes ten times in a moment, the reader gets its last state once. What happened in between is in the audit log.
- **Repeats are possible,** and readers MUST accept them. Nothing is left out. In a transcript, a turn with a number that its conversation had before takes the earlier one's place.
- **The `uid` identifies an object,** not its name: a run may be deleted and another created with the same name. The deletion then comes first.
- **After a break,** `after` gives only what has changed since. Changes are kept for 1 hour. An older position, or one from another database or from before a restore, fails with `RevisionExpired`; ask again without one.
- **A bookmark comes at least every 15 seconds.** A reader that gets nothing for 45 seconds SHOULD take the connection as lost.
- **The watch of everything sends summaries:** a run with its counts, and other objects by kind, name and revision. The watch of a run sends the whole run.
- **Runs do not notice them.** A watch takes no locks, and holds no connection to the database while it waits. Only two look at a time; with many watches of large runs, news comes later, but agents are not held up. A reader that takes nothing for 30 seconds is cut off. At most 100 watches are open at a time; another gets `RateLimited`. `run --follow` uses one, and `agent transcript --follow` two.
- **Each opening of a transcript,** also after a break, writes one `transcript.read` entry. What arrives while it is open writes none.

### Messages from the operator

`POST .../agents/{agent}/messages` tells an agent something. It goes to the conversation of the agent's current task, and otherwise to its general one, and begins with "The operator says:".

- A blocked task goes on with it, and an idle agent wakes. Both use the run's budget. A task that is in review, or has reached a limit that is fixed, is left alone. If the task ends before the agent has read the message, it goes to the general conversation; if the run ends first, nobody reads it.
- A paused agent reads it once it is resumed. If the agent has failed or stopped, or the run has ended, the answer is `RecipientFailed`.
- It works in every team. Nothing waits for it, and the agent does not answer.
- The audit log records `operator.messaged` with the message's ID, without its text.

### Errors

```json
{"code": "RevisionConflict", "message": "Role coder is at revision 8, not 7.",
 "request": "req-91b2", "retry": "no", "fields": []}
```

`code` is stable. `retry` is `no`, `sameKey` (the outcome is unknown, so repeat with the same key) or `after` with a delay.

| HTTP | Codes |
|---|---|
| 400 | `InvalidRequest`, `InvalidPath`, `SecretTooShort`, `SecretTooLarge`, `SecretDetected` |
| 401 | `Unauthenticated` |
| 403 | `Forbidden`, `Denied` (by the team's rules), `SecretNotAllowed` |
| 404 | `NotFound`, `UnknownRecipient` |
| 409 | `StillReferenced`, `HasData`, `IdempotencyConflict`, `MergeConflict`, `Conflict`, `RecipientFailed`, `InboxFull`, `LoopLimit`, `SecretNotSet`, `SecretInvalid` |
| 410 | `RevisionExpired` |
| 412 | `RevisionConflict` |
| 413 | `FileTooLarge`, `WorkspaceFull` |
| 422 | `ValidationFailed` with `fields` |
| 429 | `RateLimited` (so far only for watches), `QuotaExceeded` (with quotas) |
| 503 | `Unavailable`, `AuditUnavailable` |

## CLI

```text
specter apply -f DIR [--dry-run] [--if-revision N]   show or make changes
specter diff -f DIR                                  compare files with the cluster
specter lint -f DIR                                  check offline, including risky designs
specter apply -f DIR --revoke                        also withdraw removed access from live runs
specter get KIND [NAME] [-o yaml] [--watch]
specter describe KIND NAME                           status, conditions, recent events
specter delete KIND NAME [--delete-data]             --delete-data: also what a workspace holds

specter run TEAM "request" [--param K=V] [--follow]  start a run and stream progress
specter run list [--all-projects] | show [--follow] | pause | resume | cancel
specter run update RUN [--now] [--to-revision N]     move a run to other revisions
specter run budget RUN --tokens N                    raise a limit
specter task list RUN | show RUN/TASK | cancel RUN/TASK
specter task resume RUN/TASK "text"                  give a blocked task what it needs
specter agent list | pause | resume | stop
specter agent transcript AGENT [--task NAME] [--follow]
specter agent message AGENT "text"                   tell an agent something; it does not answer
specter contacts AGENT [WORD]                        whom an agent may message now
specter graph TEAM [--indirect]                      show hierarchy and every information path
specter can-send FROM TO KIND [TYPE]                 explain which rule decides

specter inbox                                        questions, approvals, escalations
specter approve | reject ID
specter dead-letters list [--run RUN] | show | resend [--deadline 30m] | discard   RUN/m12
specter workspace show WS                            size of each part
specter workspace ls | cat | log | diff | records | artifacts | work   WS ... [--run RUN]
specter workspace artifact WS ID [-o FILE]
specter workspace push WS DIR [--message TEXT] [--delete]    put a folder's files on main
specter workspace clone | publish
specter tools list | test SERVER                     what it offers; start it once to see
specter tools accept SERVER [TOOL...] [--dry-run]    show what changed, and accept it
specter secret set NAME KEY                          reads standard input, dropping one final line break;
                                                     creates the secret if needed, but adds no key
                                                     to an existing one, since the next apply would remove it
specter secret show NAME                             keys, which are unset, templates and users; never values
specter secret check NAME                            confirm that derived keys can be built, without showing them
specter usage [--by team|run|agent|task|model]
specter audit list | show | export | verify                  query and verify the audit log
specter host list | drain | remove
specter access list | grant | revoke
specter token create | list | revoke
specter keys list | rotate | revoke
```

`--follow` ends with the run, and with an error if the run failed. In an [interactive](05-coordination.md#working-without-people) team it also ends with an error when nothing in the run can go on by itself. It names each task or agent that needs help, the reason, and the command to use. `specter agent pause` holds until `specter agent resume`; resuming the whole run does not lift it. Following a transcript ends with the run too. Both go on by themselves after a break, also if `specterd` was restarted.

A first run should look like this:

```text
$ specter secret set anthropic-key apiKey < key.txt
$ specter apply -f examples/ux-review-team.yaml
14 objects created
$ specter run show ux-review-1 --follow
ux-review-1  Running
  first-time-0  added 6 records to ux-reviews
  mobile-0  added 9 records to ux-reviews
  checker-0  changed 8 records in ux-reviews
  lead-0  made 1 commit in ux-reviews
$ specter workspace cat ux-reviews /report.md --run ux-review-1
```

## Logs, traces and metrics

- **Logs** are structured and carry project, run, agent, epoch and task. Prompt and message content is left out unless enabled.
- **Traces** follow a task through turns, model calls, tool calls and messages, across agents and hosts. Export uses OpenTelemetry.
- **Metrics** use the Prometheus format. Task and message IDs are never labels, and agent-level labels are off by default because there may be thousands.

Required metrics: agents by state; turns; model latency, errors, tokens and queue time; messages by kind and result; delivery delay; budget used; task queue time; merges, conflicts and failed checks; tool calls by server and result; sandbox count and start time; host load; dead letters.

Suggested alerts: dead letters rising, agents `Failed`, hosts `Lost`, a budget above 80%, model queue time above 1 minute, and approvals waiting over 1 hour.

## Usage and quotas

Token use is recorded for each model call by agent, task, run, team and model. `Project.spec.quota` limits runs, agents, sandboxes, reserved CPU and memory, workspace storage, and budget by period.

## Hosts

- **Add:** create a single-use join token, then run `specterd host --join`.
- **Drain:** no new agents. Idle agents move now; busy ones move after their current step. Workspace checkouts are autosaved first. Commands still running after 10 minutes are stopped.
- **Remove:** after draining, or by force if lost. Its certificate is revoked.

## Upgrades

Order: database, control plane, then hosts one at a time by draining. Hosts depend only on the API, not the database schema. A control plane MUST support hosts one minor version older. Database changes MUST work with the previous control plane version, so a failed upgrade can be reversed. Object versions are converted on read, and `v1alpha1` may change between releases with a documented conversion.

## Backup

Back up PostgreSQL with point-in-time recovery, the workspace repositories, the blob store, and, **separately**, the master key and audit checkpoint signing key. Without the master key, secrets cannot be recovered. Audit verification and restore requirements are in [Audit](07a-audit.md#retention-and-backup).

Restore the repositories and blob store to the same time as the database or later. Newer content there does no harm: PostgreSQL decides [what exists](01-architecture.md#changes-that-span-stores), so anything it does not know about is ignored and later removed. Missing content is the real danger, so back up the database **first**, then the others.

`specterd restore` then:

1. raises every epoch and pauses every run;
2. sets Git branches from PostgreSQL, and lists any referenced commit or blob that is missing;
3. marks unfinished tool calls as unknown;
4. writes a report of what may have happened outside Specter after the restored time: tool calls in progress, publishing, and the period lost;
5. waits for an operator to resume runs.

Nothing resumes by itself, because work done after the restored time may already have had effects.

## When dependencies fail

| Failure | Effect |
|---|---|
| Controllers down | Agents continue; no new runs, placement or host recovery |
| All API servers or PostgreSQL down | Agents finish the current step, then pause; sandboxes freeze after 45 seconds; both resume by themselves |
| Workspace service down | File operations are retried, then fail with an error the agent can see |
| Blob store down | Artifacts and large outputs are unavailable |
| A tool server down | Its tools report `ToolUnavailable`; other work continues |
| A policy hook down | Its `onError` setting applies |
| Model API down | Calls retry for up to 10 minutes, then agents pause |
| One host down | Its agents move after about 60 seconds |
