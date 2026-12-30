# Workspaces

A workspace is durable shared storage for a team's work. Messages say that something happened. Workspaces hold the thing itself.

| Part | For | Changes by |
|---|---|---|
| **Files** | Code and documents | Committing to a branch, then merging |
| **Collections** | Structured records: findings, decisions, lists | Adding or updating records |
| **Artifacts** | Screenshots, reports, downloads | Adding only; never edited |
| **Work log** | Who is doing what, and what is already done | Claiming and finishing items |

**Phase 1 has no task branches yet.** Until merging and publishing arrive in phase 3, each commit goes straight to the run's branch, or to `main` with `isolation: none`, which is what `mergeOn: commit` amounts to. Task branches, `workspace_update`, `workspace_merge`, checks, publishing, mounts, `files.import`, `clone` and change events are refused or not offered until then.

## Isolation between runs

`Team.spec.workspaces[].isolation` decides what a run sees:

| Value | Files | Collections, artifacts and work log |
|---|---|---|
| `run` (default) | Its own branch, started from `main` | Its own, starting empty |
| `none` | Works against `main` | Shared with everyone using the workspace |

Twenty runs can therefore work on one codebase at once. Use `none` for knowledge that should build up over time. A team may use one of each.

## Access

Granted per member in `Team.spec.workspaces[].access`:

| Field | Values |
|---|---|
| `members` | Members or groups |
| `files` | `none` (default), `read`, `write`, `merge`, `publish`; each includes those before it |
| `collections` | `none` (default), `read`, `append`, `write` |
| `artifacts` | `none` (default), `read`, `write` |
| `workLog` | `none` (default), `read`, `claim` |
| `paths` | Optional prefixes that limit `files`, such as `[/docs]` |
| `mount` | Optional path in the agent's sandbox |

If several entries match, the most permissive applies. The API server checks every operation.

## Files

Files are stored in a Git repository that Specter manages. This gives us branches, history, diffs and merging without inventing them, and lets people use ordinary Git tools with `specter workspace clone`.

### Branches

```text
main ───────────────●───────────────────▶   published results
  └─ run/add-rate-limiter ──●────●──────▶   what the run's team shares
        ├─ task/a1 (coder-0) ──┘    │
        └─ task/b2 (coder-1) ───────┘
```

- Each task that writes files gets its own branch from the run's branch, or from `main` with `isolation: none`. No one else can write to it.
- Teammates with `read` see the run's branch by default, and may read any task branch in the run. This is how a reviewer sees unmerged work.
- History is never rewritten.

Committing never conflicts with other agents. Conflicts appear when merging, where they can be handled deliberately.

### Changing a file that others change too

Reading a file gives its `revision`, which depends only on its content. Changing or deleting an existing file needs that revision. If the file is no longer as the agent last read it, nothing is written, and the agent gets `MergeConflict` with the current text and revision. Changes to different files never conflict.

Only work on a task can change a workspace. General and review conversations can read.

### Putting files in

`specter workspace push WORKSPACE DIR` commits a folder's files to `main`, and runs that start afterwards begin with them. With `--delete`, files that are not in the folder are removed. It sends regular files only, and names what it skips: links, `.git`, and any data folder of Specter, which holds the access token. Pushing such a folder itself, or one inside it, is refused. Pushing the same files again changes nothing.

### Merging

`files.mergeOn` sets when a task's branch joins the run's branch:

| Value | When | Suits |
|---|---|---|
| `commit` (default) | After each commit | Notes and documents |
| `taskSuccess` | When the task finishes and passes review | Code |
| `explicit` | When a member with `merge` calls `workspace_merge` | A dedicated integrator |

Merges into a branch happen one at a time:

1. Combine the task branch with the **latest** target, as Git does.
2. Run every check in `files.checks` on the combined result, in a fresh sandbox.
3. If all pass, move the target forward. Otherwise leave it untouched.

| Problem | Result |
|---|---|
| Overlapping edits | `MergeConflict` with the files and both versions. The agent merges the run's branch into its own, resolves it, and tries again |
| A check fails | `CheckFailed` with its output. The agent fixes its branch |
| The third failure in a row | The task is `Blocked` and escalates |

Testing the combined result matters. Two changes to different files can merge cleanly and still break each other.

Checks MUST NOT receive secrets, since they run code that agents wrote. Checks come from the workspace spec, so agents cannot remove them, though they can edit the tests a check runs. Have a reviewer look at test changes.

### Publishing to `main`

A run's files reach `main` through `onSuccess: publish`, a member with `publish` access, or a user running `specter workspace publish`. All use the same merge steps. The default is to leave the branch for a person to review.

Pushing to an outside Git host is not built in. Use a tool server that holds the credential, and set the rules for protected branches on that host.

### Tools

| Tool | Behavior |
|---|---|
| `workspace_list`, `workspace_read`, `workspace_search` | From any readable branch or commit |
| `workspace_write` | Change one file and commit |
| `workspace_commit` | Commit several files, or the sandbox checkout |
| `workspace_update` | Merge the run's branch into the task's |
| `workspace_merge` | With `mergeOn: explicit` |
| `workspace_history`, `workspace_diff` | Inspect changes |

## Use in a sandbox

With `mount`, each task gets a checkout of its branch at `<mount>/<task>`, a private copy that ordinary programs can use. `workspace_commit` saves changes to the task's branch. The checkout has no credentials and cannot push elsewhere.

**Work in progress is saved.** Every 5 minutes of activity, before a sandbox stops, and when a host drains, Specter copies uncommitted files to a hidden autosave commit. After a sandbox is lost, the new one starts from the latest autosave, and the agent is told. At most a few minutes of files are lost, along with anything outside the mount.

With only `read` access, commits are refused.

### Paths and safety

- Paths are relative, in UTF-8, and use `/`. Absolute paths, `..`, `.git`, and names that differ only by case are refused.
- Access rules in `paths` apply after links are followed. Links that point outside the checkout are rejected on commit.
- A commit containing a known secret value is refused with `SecretDetected`, since replacing the value would corrupt the file. Autosave leaves that file out and tells the agent.

## Collections

| Tool | Behavior |
|---|---|
| `workspace_append` | Add a record; never conflicts |
| `workspace_query` | Filter by field values, sort and page |
| `workspace_record_update`, `workspace_record_delete` | Require `write` and the record's current revision; otherwise `RecordConflict` |

Records have short IDs such as `r12`, counted within the workspace. In a query, `null` finds records that do not have the field. Records are checked against the collection's schema, and a field with `format: specter-artifact` must name an artifact that the run can see. Each carries its author, task, time and revision. Schema changes that would invalidate existing records are refused. Collections are not branched: a record is visible at once to the run, or to everyone with `isolation: none`.

Use a collection rather than a file when many agents add items at once.

`guarded` lists fields that only members with `write` may set. An append that includes one is refused with `FieldGuarded`. This keeps a claim apart from its confirmation: a visitor can report a problem, but only the checker can mark it `confirmed`.

```yaml
collections:
  - name: observations
    guarded: [confirmed]
    schema: {...}
```

A guarded field cannot also be required, because then members with `append` could add nothing.

A member with `write` can still confirm a record of its own. Where that matters, give `write` only to members that do not report.

## Work log

Agents that share a job need to know what the others have taken. The work log is a list of items, each **claimed** or **done**, that they check before starting.

| Tool | Behavior |
|---|---|
| `work_claim` | Claim one or more items by name. Each is decided at once: claimed by you, already claimed (by whom, since when), or done (by whom, with the result) |
| `work_done` | Finish claimed items, each with a short result or a reference to a record, file or artifact |
| `work_release` | Give up claims |
| `work_list` | List items, by name prefix and state |

- **Only one agent can hold an item.** Claims are decided in PostgreSQL, so two agents asking at the same moment cannot both get it.
- **A claim belongs to a task.** It is released when the task ends, is cancelled or is given to another agent, so a lost agent cannot block an item forever. A paused or recovering task keeps its claims. Finished items stay.
- **Names decide what counts as the same work.** Use something exact, such as a path, a URL or a record ID. Specter ignores case and surrounding spaces, but cannot tell that two different names mean the same thing.
- **To have work done twice on purpose,** put the viewpoint in the name: `mobile:/contact` and `keyboard:/contact`.
- **It informs and does not lock.** An agent that skips the log is not stopped. Branches and record revisions protect the content itself.
- Items are per run, or shared with `isolation: none`, like collections. Claims and results appear in `specter run show` and publish [change events](#change-events).

Choose by who divides the work:

| Situation | Use |
|---|---|
| The split is known in advance | [Plan](05-coordination.md#plans) tasks |
| A supervisor decides as it goes | `task_create` |
| Equal members divide it among themselves | The work log |

**It is not the audit log.** The work log is for agents: they read it before acting, and it changes as they work. The [audit log](07a-audit.md) is for people: it is a permanent security record, and agents cannot rely on or alter it. Each work log change carries its author, task and time, so the two can be compared.

## Artifacts

An artifact is a file that never changes, stored by its hash with a name, type, author and task. It has a short ID such as `a7`, counted within the workspace. `artifact_get` returns text, and only describes anything else. Agents add them with `artifact_put` and fetch them with `artifact_get`. Local tool servers can add them [automatically](04-tools.md#files-in-and-out). They keep large binary files out of Git.

## Change events

Merges, records, artifacts and work log changes publish to `workspace:<name>`. A member with read access may receive them through a `subscribe` rule for `topic:workspace:<name>`. Events hold the path or ID, author and commit, not content. Changes within 2 seconds are combined.

## Limits and retention

At `files.maxSize` or `maxFileSize`, writes fail with `WorkspaceFull` or `FileTooLarge`. `maxSize` applies to the repository on disk, with its history, and separately to all artifacts together. After `retention.runs`, a finished run's branches, records and work log are deleted. `main` and its history never expire. Artifacts are deleted after `retention.artifacts`, unless something still refers to them.

A reference counts only if Specter can recognize it: a record field with `format: specter-artifact`, a task's input or result files, or a `artifact:<id>` link in a Markdown file on `main`. Other text that happens to contain an ID does not. An artifact also stays while the run that made it is unfinished. Retention runs every hour and records what it deleted from a workspace in one audit entry. It also packs repositories that need it, and drops content that no branch has had for a week.

A workspace cannot be deleted while a team or an unfinished run uses it. If it holds anything, that needs `--delete-data`; otherwise the answer is `HasData`.

`specter workspace show` reports the size of each part, including `main`'s history.

## Storage

The **workspace service**, part of the control plane, owns the repositories on durable disk and performs all merges. PostgreSQL holds records, metadata and the current commit of each branch, and is the [authority for all of them](01-architecture.md#changes-that-span-stores). The blob store holds artifacts. Content that no row refers to is deleted, so a data folder belongs to one database, and Specter refuses to start with another. In v1 the service is a single instance: if it is down, file operations fail and are retried, while messages and collections continue.

## Trust

Content in a workspace may have come from the web or a compromised agent. Readers receive it marked with its author, as data and not instructions. A shared workspace is also a way for members to influence each other; see [Information paths](05-coordination.md#information-paths).

## Left for later

Semantic search, automatic sync with outside Git hosts, and live co-editing.
