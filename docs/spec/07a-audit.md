# Audit

The audit log answers **who did what, to what, with what authority, and what happened**. It is an append-only security record, not a second transcript or trace.

Its guarantees are:

- an audited state change and its audit entry commit together;
- the runtime, not a model or host, supplies the actor and specification revisions;
- refused actions are recorded as well as successful ones;
- a tool call with an uncertain external effect ends as `unknown`, never as a guess;
- entries remain after a run and its transcripts expire;
- secrets are never recorded;
- modifications can be detected against independently retained checkpoints.

Model calls, reads within Specter and accepted messages are traced rather than audited unless listed below. Every model call is also in the [usage ledger](02-resources.md#usage-ledger), which shows which provider received data, for whom and when, and is kept as long as the audit log. Git history, collection revisions and artifacts remain the records of workspace content. Event sinks are notifications, not the audit log.

## What is recorded

The following events are mandatory. Implementations MUST NOT sample them.

| Area | Events | Important detail |
|---|---|---|
| Users and access | Access grants, token creation and revocation, authentication failures | No token value. Successful authentication on every request is not recorded |
| Definitions | Apply and delete, including multi-object applies | Before and after revisions, and one transaction ID for the whole apply |
| Secrets | Set, rotate and delete; fetch or refusal by a host | Secret and key names, including the name of a derived key, host and purpose; never the value. A host fetches a key once for each start of an agent and after each change, so there is no entry for every call |
| Runs and tasks | Create, update, pause, resume, cancel, budget change and dead-letter action | Who acted and the authority used |
| Agents | Spawn, pause, resume, stop, move, fail and stale-epoch refusal | Agent address, host and epoch |
| Reviews and approvals | Request, approval, rejection and expiry | The exact call or result approved; one decision per request |
| Messages | Permission and schema refusals, rate limits, dead letters, resend and discard | Message ID and error; accepted routine messages are only traced |
| Failures | An agent's supervisor told of repeated failures or of an agent that broke | The class, how many, the last error, whether the agent was paused, and who was told, if anyone |
| Tools | Every denied call; every `write` or `shell` call; any `read` call requiring approval or a policy hook | Decision, start and result share one call ID |
| Data sent out | Every other `read` call to a tool server that can reach outside the cluster | One entry when it finishes: server, tool, size and hash of the arguments, not the arguments |
| Sensitive reads | A user reading a transcript or a dead letter, reading or cloning a workspace's content, or downloading an artifact or saved tool result. Listing file names is not one | One entry per request, or per session when following live |
| Policy hooks | Allow, deny, approval request, timeout and invalid response | Hook revision, decision and latency; no response body |
| Workspaces | Access refusals, pushes, merges, publishing, deletion and retention deletion | Source and target branches, commits and check results |
| Hosts and cluster | Join, drain, removal, loss, certificate revocation, backup restore | Actor or system identity and affected host |
| Audit | Query, export, checkpoint creation and retention deletion | One entry per request or batch, never one per returned entry |

A workspace commit is already attributable through Git, and a collection or [work log](06-workspaces.md#work-log) change carries its author and revision. They do not need duplicate audit entries unless their access is refused or they are merged or published.

An audit entry uses a stable dotted action such as `object.applied`, `message.denied`, `tool.started`, `tool.finished`, `approval.decided` or `secret.fetched`. Action and reason codes are part of the public API and MUST NOT change without a schema version change.

## Entry shape

```yaml
schema: specter.audit/v1alpha1
id: 01952f6c-89c2-7b30-b7c6-39a14ddba011
stream: demo                       # project name, or "cluster"
sequence: 18422
time: 2026-12-24T10:15:30.125Z
actor:
  kind: agent                      # user, agent, host or system
  id: 7d0f...                      # immutable identity
  name: add-rate-limiter/coder-0
  host: host-a
  epoch: 4
action: tool.finished
outcome: failed                    # allowed, denied, succeeded, failed or unknown
target:
  kind: ToolCall
  id: call-4821
  name: shell
context:
  request: req-91b2
  run: add-rate-limiter
  task: build
  toolCall: call-4821
  trace: 4bf92f3577b34da6a3ce929d0e0e4736
operation: op-5c1e
configuration: sha256:77ab...       # snapshot of every pinned revision
reason: {code: CommandFailed, message: "The command exited with status 1"}
details:
  command: [go, test, ./...]
  exitCode: 1
hash: 8f0b...                       # SHA-256 of the canonical entry without this field
```

Fields that do not apply are omitted.

| Field | Rule |
|---|---|
| `id` | A UUID assigned by the API server, unique across the cluster |
| `operation` | The [operation ID](08-operations.md#requests-and-retries) of the request that caused the entry. `(operation, action, target)` is unique, so a retry cannot add a second entry |
| `stream`, `sequence` | The project or cluster stream, and a monotonically increasing database sequence within it. Gaps left by rolled-back transactions are valid |
| `time` | UTC time assigned by the API server. `sequence`, not timestamps from different hosts, determines log order |
| `actor` | Derived from the authenticated user, host certificate and current agent assignment. A model cannot supply or alter it. `system` names the controller component |
| `action`, `outcome`, `reason` | Stable machine-readable values. A safe explanation may accompany the reason |
| `target` | The affected object, call or host, with immutable ID as well as its display name |
| `context` | Request, run, task, message, tool call and trace IDs as applicable. These join audit to other records without copying their content |
| `configuration` | The [snapshot](#configuration-snapshots) used to authorize an agent's action, which stays interpretable after later edits. For a user's change to an object, `target` has the revisions before and after |
| `details` | A small, action-specific JSON schema. Unknown fields are rejected when an entry is encoded |
| `hash` | SHA-256 over the RFC 8785 canonical JSON entry, excluding `hash` itself |

### Configuration snapshots

The full set of pinned revisions behind an agent's action is a **configuration snapshot**: a sorted list of kinds, names, UIDs and revisions, stored once and named by its SHA-256 hash. Entries carry only the hash. A snapshot, and the definition revisions it names, are kept while any retained entry or active run uses them. Exports include the snapshots and definitions that their entries need.

## Decisions and outcomes

A synchronous action normally has one entry. An action with a durable lifecycle has linked entries:

```text
write tool:  decision: denied
             decision: allowed | approved ─▶ started ─▶ succeeded | failed | unknown
```

- A denied call ends at the decision and has no `started` entry.
- `started` means Specter committed the intent before invoking anything outside its own state.
- `succeeded` or `failed` reports the invocation's recorded result, not whether its effect was desirable.
- `unknown` is mandatory when the start was committed but the result was lost. Recovery MUST NOT turn it into success or failure without evidence.
- A policy hook decision does not replace Specter's own allow, deny or approval decision; all applicable decisions are linked by the same request or call ID.
- A successful multi-object apply writes one entry per object in the same database transaction. All entries commit, or none does. An authorization-refused apply writes one denial entry for the request and changes no objects. Schema validation failures stay in request logs and are not audit events.

The tool's exact redacted arguments are on `tool.started`, so the approval, attempt and result can be compared. Results contain status, error, content hashes and artifact references, not arbitrary output or response bodies.

## Atomicity and failure

For actions on Specter state, the state change and audit entry MUST be in the same PostgreSQL transaction. For an external tool effect, `tool.started` MUST commit before invocation, and the result and `tool.finished` MUST commit together afterwards.

If a required audit entry cannot be written:

1. No new audited action may start. The caller receives `AuditUnavailable`; no external effect has been attempted.
2. A result that cannot be committed is recovered through the normal [uncertain call rules](03-agents-and-sandboxes.md#uncertain-tool-calls).
3. Read-only requests other than audit reads, model calls and delivery of already accepted messages MAY continue. A state transition that requires an audit entry waits rather than discarding the entry.
4. Specter raises an alert and sets one cluster condition, `AuditAvailable: False`, shown by every CLI command. Affected agents pause with the reason `AuditUnavailable`, rather than trying other actions that would also fail. It MUST NOT buffer unlimited entries in memory, silently drop them or sample them to recover.

Checkpoint creation, verification and export are asynchronous. Their failure does not stop work, but a late checkpoint MUST alert.

## Volume limits

Because nothing is sampled, a faulty agent could flood the log. Limits therefore act on the **actions**, before they create entries:

- An agent whose actions are refused 30 times in a minute is paused with `TooManyRefusals`, and its supervisor is told. That is one entry, and a paused agent makes no more.
- Users and tokens have [API rate limits](08-operations.md#requests-and-retries). Requests over the limit are counted in metrics, with one audit entry per user per minute.
- `Project.spec.quota.auditStorage` warns at 80%. At 100%, the project's runs pause until the quota or retention changes. Existing entries are never removed early.
- 5% of audit storage is reserved for administrators, so that a full log cannot block the actions needed to fix it.

## Immutability and verification

The application's database role can insert and read audit entries, but cannot update, delete or truncate them. Hosts have no database access. There is no update or delete audit API.

Each entry has a cryptographic hash.

### Closing a range

Concurrent transactions can commit out of order, so entry 11 may appear before entry 10. A checkpoint must not cover 11 and then have 10 arrive late:

1. Every transaction that writes audit entries first takes a **shared** advisory lock for its stream, then draws its sequence numbers, and holds the lock until it ends.
2. To close a range, the checkpointer takes the **exclusive** lock, reads the highest sequence number, and releases it. No transaction can then still hold a lower number. Any gap below it is from a rollback, and is permanent.
3. The checkpoint is computed afterwards, without the lock.

The exclusive lock waits for current writers and briefly holds up new ones, so it gives up after 1 second and tries again later. Audited transactions MUST be short and never wait on anything outside the database. The sequence MUST NOT cache numbers per connection. Writers follow step 1 from phase 1, though checkpoints arrive in phase 5.

### Checkpoints

Once an hour, and after a retention deletion, Specter creates a checkpoint for each project and the cluster stream over the closed range:

```yaml
schema: specter.auditCheckpoint/v1alpha1
stream: demo
firstSequence: 17001
lastSequence: 18422
count: 1387                       # sequence gaps are allowed
root: 91c2...                     # Merkle root of sequence and entry hash, in sequence order
previousCheckpoint: 6a10...
key: audit-2026-01
signature: 4d93...                # Ed25519 over the canonical checkpoint without signature
```

The private checkpoint signing key is separate from the secret-encryption master key. Public verification keys remain available after rotation, and every checkpoint names its key. Checkpoints are append-only and are included in backup and audit export.

`specter audit verify` recomputes entry hashes and checkpoint roots, checks sequence coverage and checkpoint linkage, and verifies signatures. A changed, deleted or inserted committed entry fails verification. A range already removed by retention is reported as unavailable for full verification unless an export exists; it is not silently treated as valid.

**Verification shows that recorded entries are unchanged. It cannot show that every action was recorded.** That depends on the code: each audited operation MUST go through one function that takes the change and its entry together, and a test MUST fail if a new API operation or built-in tool does not declare its audit events.

This detects accidental or unauthorized modification when the checkpoint is trusted. A database administrator able to rewrite both entries and checkpoints can defeat it, so checkpoints SHOULD be copied to independent, append-only storage. Cluster administrators are trusted under the [v1 security assumptions](07-security.md#assumptions); the log is not claimed to be proof against them.

## Content and privacy

Audit details are allowlisted per action. Arbitrary HTTP requests, model prompts, model responses, message bodies, tool results and file contents MUST NOT be copied into the log.

- Secret values, tokens, cookies and authorization headers are forbidden. Known secret values, including [derived ones](02-resources.md#secret-templates), are replaced with `[secret:name]` before storage, as elsewhere in Specter. Values set with `--allow-short` are too short to replace safely; see [Secrets](07-security.md#secrets).
- Exact arguments are kept for audited tool calls because they are needed to review authority. The messaging tools are the exception: their arguments are message bodies, so only size and hash are kept. Event producers must use the same secret scrubber as transcripts and collection records. Scrubbing catches accidents, not deliberately encoded secrets.
- An authorization-refused object apply stores the proposed spec or its redacted diff so the refusal is reviewable. Accepted changes refer to immutable object revisions instead of duplicating them.
- Inline `details` is limited to 64 KiB. Larger required arguments or diffs go to an immutable, content-hashed audit blob with the same access and retention as its entry. Ordinary workspace artifacts are not a substitute because they may expire sooner.
- Full command output and tool results remain in their existing transcript or artifact records. The audit entry carries references and hashes.

A project `viewer` may read audit entries and can be limited with `audit: false`, independently of `transcripts: false`. Cluster-stream entries require `admin`. Reading, querying and exporting audit data is itself audited once per request. The read entry commits before data is returned and is excluded from its own result by the request's snapshot.

## API and CLI

Audit entries are read-only records, not resource objects with `spec` and `status`. The public API supports get, cursor-paginated list, watch and export under `/v1/projects/{project}/audit`. Cluster entries use `/v1/audit`.

Filters MUST cover time, actor, action, outcome, target, run, task, request, trace and tool call. Results are ordered by stream and sequence. Export is JSON Lines containing canonical entries and their checkpoints; it is suitable for offline `verify` without access to Specter.

```text
specter audit list [--since TIME] [--until TIME] [--actor ACTOR]
                   [--action ACTION] [--outcome OUTCOME]
                   [--run RUN] [--task TASK] [--follow]
specter audit show ID
specter audit export --since TIME --until TIME -o FILE
specter audit verify [--file FILE] [--since TIME] [--until TIME]
```

Audit reads use the same permissions as the API. `specter audit verify` needs only read access to entries, checkpoints and public keys; verification of an export can run entirely offline.

## Retention and backup

`Project.spec.audit.retention` defaults to `365d`. Cluster entries use the cluster-wide default of `365d`. Longer investigations require an export or independent checkpoint copy; legal holds are not in v1.

A separate database role deletes expired partitions and audit blobs. It cannot delete live entries. A deletion writes one `audit.expired` entry recording the range, count and last checkpoint, not one entry per deleted record. Deleting a run or workspace does not delete its audit entries.

Backups MUST include audit tables, audit blobs, checkpoints and verification keys. The private signing key is backed up separately, like the master key. A restore MUST NOT renumber or rewrite restored entries; it writes `system.restored` and starts a new checkpoint, under a new signing key, linked to the last verified restored checkpoint. If an independent copy holds later checkpoints, `verify` reports the fork and the range that was lost.

Required operational signals are audit append failures, checkpoint age and failures, audit storage use, export failures and retention failures. The first two page the operator; an unaudited successful action is a release-blocking defect.

## Acceptance tests

1. **Atomic apply.** Apply several objects, retry the request with the same operation ID, and then attempt an apply for which one object is unauthorized. Every successful object has one entry with a shared transaction ID; retry produces no duplicates. The refused apply changes no objects and has one denial entry for the request. A schema-invalid apply is rejected without an audit entry.
2. **Attributed authority.** As an agent, spawn and pause another agent, then attempt both without the required power. Allowed and denied actions name the authenticated agent, current epoch, target, configuration snapshot and authority used. A model-supplied actor is ignored.
3. **Tool lifecycle.** Run approved, denied, successful, failed and crashed `write` calls. Their decisions, starts and results join by call ID. The crashed call ends `unknown`; no denied or unaudited call reaches the tool server.
4. **Audit outage.** Make audit insertion unavailable while a tool server records invocations. New audited calls return `AuditUnavailable` and cause no invocation. Non-audited reads and already accepted message delivery continue. Recovery neither loses nor duplicates entries.
5. **Redaction and access.** Put a secret in tool arguments and attempt to read audit without permission. The stored entry and export contain only `[secret:name]`; the refusal is audited. Large arguments resolve to an audit blob with the documented hash.
6. **Tamper detection.** Copy and independently retain checkpoints, then alter, delete and insert entries in test copies. `specter audit verify` detects each case, accepts an untouched export, and continues to verify checkpoints after signing-key rotation.
7. **Retention.** Expire an old partition using the application role and then the retention role. The application role cannot delete it; the retention role can delete only the expired range. The expiry entry and later checkpoint verify, and full verification reports the missing range honestly.
