# M3: Shared Workspaces - Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Agents of a team share files, records, artifacts and a work log under the team's access rules, using scripted replies, and `kill -9` at any point neither loses nor repeats a change.

**Architecture:** Two small stores hold content outside PostgreSQL: Git repositories and a folder of files named by hash. Content is written first and exists only once a PostgreSQL transaction refers to it. That transaction also stores the tool's result, as for every tool so far. One set of access functions in `internal/policy` decides every operation. A slow controller loop applies retention.

**Tech Stack:** As in [M2](2026-12-24-m2-several-agents.md), plus the `git` program, version 2.32 or later, which `specterd` runs. No new Go dependencies.

**Spec:** [Workspaces](../../spec/06-workspaces.md), [Workspace fields](../../spec/02-resources.md#workspace), [Changes that span stores](../../spec/01-architecture.md#changes-that-span-stores), [Audit](../../spec/07a-audit.md), and acceptance scenarios A19 and A20 in the [roadmap](../../spec/10-roadmap.md#acceptance-scenarios).

## Decisions made here

The spec leaves these open, or M3 narrows them. Correct any that are wrong.

1. **One branch for each run, and no task branches yet.** Task branches, merging, checks and publishing are phase 3. Until then every commit goes straight to the run's branch (or `main` with `isolation: none`), which is what `mergeOn: commit`, the default, amounts to.
2. **Two agents cannot overwrite each other's file.** Reading a file gives its `revision`. Changing an existing file needs that revision. If the file has changed since, the write is refused with `MergeConflict` and the current text. Changes to different files never conflict.
3. **Specter runs the `git` program** instead of using a Go library. Phase 3 needs Git's own merging, and Go libraries do not have it. Hooks and the machine's Git settings are switched off. `specterd` says so at start if `git` is missing or too old.
4. **People can put files in and take them out.** `specter workspace push WORKSPACE DIR` commits a folder to `main`, and new runs start from it. Without this, agents could not be given anything to work on. It is the one addition to what the roadmap lists for phase 1. `clone` waits for phase 3.
5. **Records and artifacts have short names** for models, `r12` and `a7`, counted within the workspace.
6. **Only a task's conversation can change a workspace.** General and review conversations can read. A claim and a commit belong to a task, and a review is not one.
7. **Schemas and limits are live, and instructions are not.** A changed schema applies to the next write, as the spec asks. The agent's opening keeps the schema that its run started with, and an `InvalidRecord` error includes the current one.
8. **A guarded field cannot also be required,** since nobody with `append` could then add a record. `apply` refuses it.
9. **`format: specter-artifact` is checked, not only recognized.** The value must be an artifact that the agent's run can see. It may appear under `properties` and `items`; anywhere else in a schema `apply` refuses it, because Specter would miss it when deciding what to keep.
10. **Retention is a controller.** Finished runs' data is deleted hourly. The `retention` field must work, because a field that does nothing is refused, and M5's example sets it.
11. **Artifacts hold text for now.** Agents have no way to make images until M5. The store takes any bytes, and `artifact_get` describes a binary artifact instead of returning it.
12. **Still refused** with `NotYetSupported`: `files.import`, `files.checks`, `mergeOn` other than `commit`, `mount`, `files: merge` and `files: publish`, `onSuccess: publish`, `TeamRun.workspaces`, `input.files`, `prompt.fromWorkspace`, and change events. `workspace_update` and `workspace_merge` are not offered.

## Global Constraints

Those of [M1](2026-12-24-m1-one-agent.md#global-constraints) and [M2](2026-12-24-m2-several-agents.md#global-constraints) still apply. In addition:

- "A file exists only once PostgreSQL refers to it." Content first, then one transaction, then the Git branch. "All reads resolve a branch through PostgreSQL."
- "The API server checks every operation." "If several entries match, the most permissive applies." Everything defaults to `none`.
- "History is never rewritten."
- "Paths are relative, in UTF-8, and use `/`. Absolute paths, `..`, `.git`, and names that differ only by case are refused." A single leading `/` is accepted and removed, because the spec's own examples write `/report.md`.
- "Only one agent can hold an item." "A claim belongs to a task." "Finished items stay."
- An append that includes a guarded field "is refused with `FieldGuarded`".
- "Readers receive it marked with its author, as data and not instructions."
- "`main` and its history never expire."
- Limits: `maxSize` 5Gi and `maxFileSize` 50Mi by default; a record 256 KiB; one tool result 256 KiB; 100 items in a claim; item names 200 characters; paths 1,024 bytes; 200 files in one commit.
- Lock order: the run's row, then the workspace's row, then anything in it. No Git or file work happens while a lock is held.
- Text from agents or users reaches `git` only through standard input, or after `-e` or `--`, never as an option. `GIT_LITERAL_PATHSPECS=1` is always set.

## Review Focus

1. **A file is written where a folder of that name exists, or below a file:** Git silently drops the old content. Specter must refuse with `InvalidPath`. (Task 2)
2. **`specterd` is killed between the transaction and moving the Git branch:** the next read shows the new content, and the branch is put right at start. (Task 3)
3. **An agent with `paths: [/docs]` searches, lists or asks for the history:** nothing outside `/docs` appears, not even a name. (Task 3)
4. **A run is cancelled or its task fails while others wait for its items:** the claims are free at once, and results already recorded stay. (Task 6)
5. **A workspace with `isolation: none` is used by two runs at the same time:** both see one set of items and records, and neither waits forever for the other. (Task 6)

## Files

| Path | Responsibility |
|---|---|
| `internal/spec/{types,validate,validate_team}.go`, new `internal/spec/{workspace,size}.go` | The `Workspace` kind, `Team.workspaces`, sizes such as `5Gi` |
| `internal/policy/workspace.go` (new) | Who may do what in a workspace. Pure functions |
| `internal/gitrepo/gitrepo.go` (new) | One bare repository: commit, read, list, search, history, diff. Knows nothing of runs |
| `internal/blob/blob.go` (new) | Files named by their SHA-256 |
| `internal/db/migrations/0005_workspaces.sql` (new) | Schema below |
| `internal/control/{workspace,files,artifacts,records,worklog,retention}.go` (new) | One subject each |
| `internal/host/workspace_tools.go` (new), `internal/host/prompt.go` | Tools; workspaces in the opening |
| `internal/controller/controller.go` | The hourly retention loop |
| `internal/server/routes.go`, new `internal/cli/workspace.go` | Routes and commands |
| `examples/shared-work/{team,script}.yaml` (new) | Runnable example |

---

### Task 1: The Workspace kind and its access rules

**Files:** Create `internal/spec/{workspace,size}.go`, `internal/policy/workspace.go`, `internal/spec/testdata/shared-work.yaml`; modify `internal/spec/{types,validate,validate_team}.go`; test `internal/spec/workspace_test.go`, `internal/policy/workspace_test.go`.

**Interfaces - Produces:**

```go
// package spec
type Size int64                                                        // "50Mi", "5Gi", or bytes; Ki, Mi, Gi, Ti
type Workspace struct { Files Files; Collections []Collection; Retention Retention }
type Files struct { MaxSize, MaxFileSize Size; MergeOn string; Import, Checks Later }
type Collection struct { Name string; Schema json.RawMessage; Guarded []string }
type Retention struct { Runs, Artifacts Duration }                     // 30d, 90d
type WorkspaceUse struct { WorkspaceRef, Isolation string; Access []Access }   // Isolation: run (default) or none
type Access struct { Members []string; Files, Collections, Artifacts, WorkLog string; Paths []string; Mount Later }
// Team.Workspaces is []WorkspaceUse. Object.Refs includes them, so a run's snapshot pins them.
func CleanPath(p string) (string, error)                               // without the leading "/"
func ArtifactRefs(schema json.RawMessage, record map[string]any) []string      // values of fields with format specter-artifact

// package policy
type Part string                                                       // Files, Collections, Artifacts, WorkLog
func Workspace(t *spec.Team, member, workspace string, part Part, level string) bool   // paths are ignored: "anywhere at all"
func Path(t *spec.Team, member, workspace, level, path string) bool
func Prefixes(t *spec.Team, member, workspace, level string) (all bool, prefixes []string)
```

A prefix matches whole path parts: `/docs` covers `docs` and `docs/a.md`, not `docs2/a.md`.

`testdata/shared-work.yaml`, used by later tasks: workspace `notes` with collection `findings` (`claim`, `source` required; `confirmed` boolean and guarded; `evidence` with `format: specter-artifact`). Members `reader` (`count: 3`; `collections: append`, `artifacts: write`, `workLog: claim`, `files: read`), `checker` (`collections: write`, `artifacts: read`), `lead` (entrypoint; `files: write` limited to `/reports`, `files: read`, `collections: read`, `artifacts: read`, `workLog: read`) and `outsider` (no access).

- [ ] **Step 1: Write the failing tests**

```go
func TestSize(t *testing.T)               // 5Gi == 5<<30; "5GB", "-1", "1.5Mi", "" and overflow refused; prints as written
func TestDecodeSharedWork(t *testing.T)   // no problems; defaults 5Gi, 50Mi, commit, 30d, 90d, isolation run
func TestWorkspaceProblems(t *testing.T)  // table: change, Code, Field
// two collections with one name                    DuplicateName    spec.collections[1].name
// schema that is not a JSON Schema, or not an object   InvalidSchema spec.collections[0].schema
// guarded field not in properties                  NotFound         spec.collections[0].guarded[0]
// guarded field that is required                   InvalidValue     spec.collections[0].guarded[0]
// format specter-artifact under anyOf              NotYetSupported  spec.collections[0].schema
// maxFileSize above maxSize                        InvalidValue     spec.files.maxFileSize
// import; checks; mergeOn taskSuccess              NotYetSupported  the field
// team: unknown workspaceRef; unknown member       NotFound         the exact element
// team: the same workspace twice                   DuplicateName    spec.workspaces[1].workspaceRef
// team: files merge; mount                         NotYetSupported  the field
// team: files "all"                                InvalidValue     spec.workspaces[0].access[0].files
// team: path "../x"                                InvalidPath      spec.workspaces[0].access[0].paths[0]
// team: paths without files                        InvalidValue     spec.workspaces[0].access[0].paths
func TestCleanPath(t *testing.T)          // "/a/b.md" gives "a/b.md"; refused: "", "/", "//a", "a//b", "a/", ".", "a/../b", ".git/x",
                                          // "a/.GIT/x", "git~1/x", "a\\b", a control character, invalid UTF-8, 1,025 bytes
func TestWorkspaceAccess(t *testing.T)    // groups expand; the most permissive entry wins; each level includes those before it; no entry: nothing
func TestPathAccess(t *testing.T)         // lead writes reports/a.md, reads x.md, does not write x.md or reports2/a.md
func TestArtifactRefs(t *testing.T)       // direct, in an array, and in a nested object
```

- [ ] **Step 2:** `go test ./internal/spec/ ./internal/policy/` fails to compile.
- [ ] **Step 3: Implement.** Until Task 3, `control.createRun` refuses a team with workspaces with `NotYetSupported`. Update the two cases in `spec_test.go` that expect `Workspace` to be refused.
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `feat: workspace definitions and access rules`

### Task 2: The two stores

**Files:** Create `internal/gitrepo/gitrepo.go`, `internal/blob/blob.go`; test beside each.

**Interfaces - Produces:**

```go
// package gitrepo
func Check(ctx) error                                                  // git exists and is 2.32 or later
func Open(ctx, dir string) (*Repo, error)                              // creates a bare repository if there is none
type Change struct { Path string; Content io.Reader; Delete bool }
type Author struct { Name, Task string }                               // Task becomes a "Specter-Task:" trailer
func (r *Repo) Commit(ctx, parent string, changes []Change, by Author, message string) (commit string, err error)
                                                                       // parent "" starts a history; moves no branch
type File struct { Path, Revision string; Size int64 }                 // Revision: 12 or more digits of the content's hash
func (r *Repo) List(ctx, commit string, prefixes []string) ([]File, error)
func (r *Repo) Stat(ctx, commit, path string) (File, error)            // ErrNotFound
func (r *Repo) Read(ctx, commit, path string) (io.ReadCloser, error)
func (r *Repo) Search(ctx, commit, pattern string, regex bool, prefixes []string, max int) ([]Match, bool, error)  // Match{Path; Line int; Text}
func (r *Repo) History(ctx, commit string, prefixes []string, max int) ([]Entry, error)   // Entry{Commit, Author, Task, Message string; Time}
func (r *Repo) Diff(ctx, from, to string, prefixes []string, maxBytes int) (string, bool, error)
func (r *Repo) SetBranch(ctx, name, commit string) error               // "" deletes it
func (r *Repo) Branches(ctx) (map[string]string, error)
func (r *Repo) Size(ctx) (int64, error)                                // on disk
func (r *Repo) Collect(ctx) error                                      // git gc --prune=7.days.ago
var ErrInvalidPath, ErrNotFound error

// package blob
func Open(dir string) (*Store, error)
func (s *Store) Put(r io.Reader, max int64) (hash string, size int64, err error)   // synced to disk, then renamed; ErrTooLarge
func (s *Store) Get(hash string) (io.ReadCloser, error)
func (s *Store) Sweep(keep func(hash string) (bool, error), olderThan time.Time) (int, error)
```

`Commit` writes contents to temporary files and runs `hash-object -w --no-filters --stdin-paths`, `read-tree`, `update-index -z --index-info`, `write-tree` and `commit-tree`, with an index file of its own. Every file has mode 100644. The environment of each command is built from nothing: `PATH`, `GIT_DIR`, `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, `GIT_LITERAL_PATHSPECS=1`, names and dates. New repositories set `gc.auto=0`, `core.hooksPath=/dev/null` and `core.logAllRefUpdates=false`. Each command ends after 30 seconds, or 10 for a search.

- [ ] **Step 1: Write the failing tests**

```go
func TestCommitAndRead(t *testing.T)      // two commits; the first still reads as before; an unchanged file keeps its revision
func TestOddNames(t *testing.T)           // "a [1].md", "-n.md", ":(top)x", "é.md", a name with a quote: written, listed, read, found
func TestFileAndFolder(t *testing.T)      // "docs" when docs/a exists; "docs/a/b" when docs/a is a file: ErrInvalidPath, nothing lost
func TestCaseClash(t *testing.T)          // README.md exists: "readme.md" and "Readme.MD/x" are refused; so are two such names in one commit
func TestDelete(t *testing.T)             // gone from the new commit; deleting a missing file is ErrNotFound
func TestSearch(t *testing.T)             // "[x]" is literal; with regex it is a class; binary files are skipped; prefixes hold; "-e" as the pattern
func TestHistoryAndDiff(t *testing.T)     // newest first, with author and task; a prefix leaves out other files' commits
func TestMachineSettingsIgnored(t *testing.T) // HOME with core.autocrlf, commit.gpgSign and hooks set: content and commits are unaffected
func TestParallelCommits(t *testing.T)    // 20 at once from one parent all succeed; fsck --strict is clean
func TestPut(t *testing.T)                // the same content twice is one file; over max leaves nothing; a killed write leaves no named file
func TestSweep(t *testing.T)              // deletes old and unwanted only; Put of content that exists renews its age
```

- [ ] **Step 2:** `go test ./internal/gitrepo/ ./internal/blob/` fails to compile.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test -race ./internal/gitrepo/ ./internal/blob/` passes.
- [ ] **Step 5: Commit** `feat: stores for files and artifacts`

### Task 3: Files

**Files:** Create `0005_workspaces.sql`, `internal/control/{workspace,files}.go`, `internal/host/workspace_tools.go`; modify `internal/control/{control,runs}.go`, `internal/host/{host,tools,prompt}.go`, `internal/server/dev.go`; test `internal/control/files_test.go`, `internal/host/workspace_test.go`.

Schema in `0005_workspaces.sql`. `scope` is the run's UID, or the workspace's own UID with `isolation: none`, so that uniqueness needs no null handling. `run_uid` is null with `isolation: none` and otherwise deletes the row with its run.

| Table | Columns |
|---|---|
| `workspaces` (new) | `uid` pk → `objects` cascade; `next_record`, `next_artifact` bigint |
| `branches` (new) | `workspace_uid`, `name` pk; `run_uid`; `commit` text, empty before the first |
| `commits` (new) | `workspace_uid`, `hash` pk; `run_uid`; `author`; `task_uid`; `created_at` |
| `artifacts` (new) | `workspace_uid`, `number` pk; `scope`; `run_uid`; `hash`; `name`; `type`; `size`; `author`; `task_uid`; `created_at` |
| `records` (new) | `workspace_uid`, `number` pk; `scope`; `run_uid`; `collection`; `revision`; `data jsonb`; `author`; `editor`; `task_uid`; `created_at`; `updated_at`; index on (`scope`, `collection`, `number`) and a GIN index on `data` |
| `work_items` (new) | `scope`, `key` pk; `workspace_uid`; `run_uid`; `name`; `state` (`claimed`, `done`); `holder`; `task_uid`; `result`; `claimed_at`; `done_at`; index on `task_uid` |
| `runs` | `ended_at timestamptz`; set to `now()` for runs already ended |

A run's branch row, `run/<name>`, is created with the run, at `main`'s commit of that moment. If a deleted run's name is used again, its old branch has gone with it.

**Interfaces**
- Consumes: everything from Tasks 1 and 2.
- Produces:

```go
// package control
func New(db *pgxpool.Pool, data string) *Control                       // data: folder for repositories/<uid>.git and blobs
func (c *Control) RestoreBranches(ctx) error                           // sets Git's branches from PostgreSQL; called at start
type FileChange struct { Path, Text, Revision string; Delete bool }
type FileText struct { Path, Revision, Author, Commit, Text string; Line, Lines int; More bool }
func (c *Control) CommitFiles(ctx, ref AgentRef, conversation, workspace string, changes []FileChange, message string, record func(commit string, files []gitrepo.File) model.Message) error
func (c *Control) ReadFile(ctx, ref AgentRef, conversation, workspace, path, commit string, line, lines int) (FileText, error)
// ListFiles, SearchFiles, FileHistory and FileDiff follow the same pattern.
func (c *Control) usable(ctx, q queryer, run Run, member, name string, part policy.Part, level string) (space, error)
// space{uid, scope, branch; use spec.WorkspaceUse; live spec.Workspace}. An empty name means the only workspace
// in which the member has that part. Error Denied if the level is not granted; NotFound if the team names no such workspace.
```

`usable` is the only way into a workspace for an agent, and later tasks use it too. An agent may name only commits that are part of its branch's history or `main`'s; any other gives `NotFound`.

`CommitFiles`: check access and paths; resolve the branch; compare each `Revision`; write the commit; then in one transaction lock the run and the workspace, check that the branch has not moved, move it, add the `commits` row and the record; then `SetBranch`. If the branch moved, start again from its new commit, up to 20 times. A mutex for each branch makes that rare. A failure in `SetBranch` is logged, not returned, because the change has happened.

| Tool | Arguments | Needs |
|---|---|---|
| `workspace_list` | `workspace?`, `path?` | `read` |
| `workspace_read` | `workspace?`, `path`, `line?`, `lines?`, `commit?` | `read` |
| `workspace_search` | `workspace?`, `text`, `regex?`, `path?` | `read` |
| `workspace_history` | `workspace?`, `path?` | `read` |
| `workspace_diff` | `workspace?`, `from`, `to?`, `path?` | `read` |
| `workspace_write` | `workspace?`, `path`, `text`, `revision?`, `message?` | `write` |
| `workspace_commit` | `workspace?`, `message`, `changes: [{path, text?, delete?, revision?}]` | `write` |

Results are JSON. Error codes: `Denied` (audited and counted as a refusal), `NotFound`, `InvalidPath`, `NotText`, `MergeConflict`, `FileTooLarge`, `WorkspaceFull`. A `MergeConflict` names each file with its current revision, author and text, up to the result limit.

The opening of every conversation gains, after the contacts: each workspace the agent can use, what it may do there in words, and any path limits.

- [ ] **Step 1: Write the failing tests**

```go
func TestWriteAndRead(t *testing.T)       // written by one agent, read by another with its author; a new file needs no revision
func TestStaleRevision(t *testing.T)      // A and B read, A writes, B writes: MergeConflict with A's text; B writes again with the new revision
func TestCreateOverExisting(t *testing.T) // no revision, but the file exists: MergeConflict
func TestDifferentFilesAtOnce(t *testing.T) // 20 agents each write their own file at the same time: all are there, in 20 commits
func TestCommitIsAllOrNothing(t *testing.T) // one stale file of three: none changed
func TestRunsAreApart(t *testing.T)       // two runs: neither sees the other's files, by path or by commit; both start from main
func TestSharedMain(t *testing.T)         // isolation none: a second run sees the first one's file
func TestPathsHold(t *testing.T)          // limited to docs: list, search, history and diff show nothing else; reading elsewhere is Denied
func TestWriteRefused(t *testing.T)       // member with read: Denied, one tool.denied entry, nothing stored
func TestLimits(t *testing.T)             // FileTooLarge, WorkspaceFull; the workspace stays readable
func TestBinaryFile(t *testing.T)         // NotText, with its size
func TestBranchRestored(t *testing.T)     // stop between the transaction and SetBranch: ReadFile has the new text; after RestoreBranches Git agrees
func TestCrashBeforeCommit(t *testing.T)  // stop after the Git objects are written: nothing changed; the repeated call succeeds once
func TestEndedConversation(t *testing.T)  // a write after the task ended is refused
func TestWorkspaceTools(t *testing.T)     // host: offered by access and conversation kind; none for outsider; general and review have only reading ones
func TestOnlyWorkspaceIsDefault(t *testing.T) // host: with two workspaces an omitted name is an error that lists both
func TestOpeningWorkspaces(t *testing.T)  // host: exact text for lead, including /reports; unchanged after the Workspace is edited
```

- [ ] **Step 2:** `go test ./internal/control/ ./internal/host/` fails to compile.
- [ ] **Step 3: Implement.** Remove the refusal from Task 1. `dev.go` calls `gitrepo.Check` before starting PostgreSQL, and `RestoreBranches` before serving.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: shared files`

### Task 4: Artifacts

**Files:** Create `internal/control/artifacts.go`; modify `internal/host/workspace_tools.go`; test `internal/control/artifacts_test.go`.

**Interfaces - Produces:**

```go
type Artifact struct { ID, Workspace, Name, Type, Hash, Author, Task string; Size int64; CreatedAt time.Time }   // ID: "a7"
func (c *Control) PutArtifact(ctx, ref AgentRef, conversation, workspace, name, typ string, content io.Reader, record func(Artifact) model.Message) error
func (c *Control) GetArtifact(ctx, ref AgentRef, conversation, workspace, id string) (Artifact, io.ReadCloser, error)
func (w *write) artifactExists(ctx, s space, id string) (bool, error)
```

Tools: `artifact_put {workspace?, name, text, type?}` (type defaults to `text/plain`) and `artifact_get {workspace?, id, line?, lines?}`. Artifacts use `maxFileSize`.

- [ ] **Step 1: Write the failing tests**

```go
func TestPutAndGet(t *testing.T)          // a1, a2; another agent of the run gets the same text, with its author
func TestSameContentTwice(t *testing.T)   // two artifacts, one blob
func TestArtifactScope(t *testing.T)      // another run's a1 is NotFound, exactly as an artifact that never was
func TestArtifactAccess(t *testing.T)     // read may not put; none may not get: Denied
func TestArtifactCrash(t *testing.T)      // stop after the blob: no artifact; the repeated call gives exactly one
func TestBinaryArtifact(t *testing.T)     // artifact_get gives name, type and size, not the bytes
```

- [ ] **Step 2:** `go test ./internal/control/` fails to compile.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: artifacts`

### Task 5: Collections

**Files:** Create `internal/control/records.go`; modify `internal/control/objects.go`, `internal/host/{workspace_tools,prompt}.go`; test `internal/control/records_test.go`.

**Interfaces**
- Consumes: `usable`, `artifactExists`, `spec.ArtifactRefs`.
- Produces:

```go
type StoredRecord struct { ID string; Revision int; Author, Editor, Task string; CreatedAt, UpdatedAt time.Time; Data json.RawMessage }
type Query struct { Collection string; Where map[string]any; Sort string; Descending bool; Limit, Offset int }   // Limit: 50, at most 100
func (c *Control) AppendRecord(ctx, ref AgentRef, conversation, workspace, collection string, data json.RawMessage, record func(StoredRecord) model.Message) error
func (c *Control) QueryRecords(ctx, ref AgentRef, conversation, workspace string, q Query) (all []StoredRecord, more bool, err error)
func (c *Control) UpdateRecord(ctx, ref AgentRef, conversation, workspace, id string, revision int, set map[string]any, record func(StoredRecord) model.Message) error
func (c *Control) DeleteRecord(ctx, ref AgentRef, conversation, workspace, id string, revision int, record ...model.Message) error
```

| Tool | Arguments | Needs |
|---|---|---|
| `workspace_append` | `workspace?`, `collection`, `record` | `append` |
| `workspace_query` | `workspace?`, `collection`, `where?`, `sort?`, `descending?`, `limit?`, `offset?` | `read` |
| `workspace_record_update` | `workspace?`, `id`, `revision`, `set` | `write` |
| `workspace_record_delete` | `workspace?`, `id`, `revision` | `write` |

`set` replaces the fields it names; null removes one. `where` compares for equality. Without `sort`, records come in order of number, and equal values always do. A page stops early at the result limit and says that there is more. Errors: `InvalidRecord` with the problem and the current schema, `FieldGuarded` (audited, counted as a refusal, and naming the field), `RecordConflict` with the current record.

`Apply` of a changed `Workspace` checks every stored record against its new schema, and refuses with `ValidationFailed` naming the first that does not fit. It also refuses to remove a collection that has records. It locks the workspace's row, so that no record is added during the check.

- [ ] **Step 1: Write the failing tests**

```go
func TestAppendAndQuery(t *testing.T)     // where, sort by a number and by text, descending, limit, offset, more; records carry author, task, time, revision 1
func TestGuarded(t *testing.T)            // A20: append with confirmed, even null or false: FieldGuarded, nothing stored, one audit entry;
                                          // a member with write sets it, in an append and in an update
func TestInvalidRecord(t *testing.T)      // missing field; wrong type; over 256 KiB; a NUL; unknown collection is NotFound
func TestArtifactField(t *testing.T)      // evidence "a1" that exists; "a9" and another run's artifact: InvalidRecord naming the field
func TestRecordConflict(t *testing.T)     // two updates from revision 1: the second gets the current record; delete checks it too
func TestUpdateIsChecked(t *testing.T)    // an update that breaks the schema changes nothing
func TestRecordScope(t *testing.T)        // isolation run: starts empty, r1 of another run is NotFound; none: shared
func TestSchemaChange(t *testing.T)       // a new optional field works at once in a running run; a new required one is refused while records lack it
func TestAppendsAtOnce(t *testing.T)      // 50 at the same time: 50 records, no number twice
func TestOpeningCollections(t *testing.T) // host: schema and guarded fields, only for members with collection access
```

- [ ] **Step 2:** `go test ./internal/control/ ./internal/host/` fails to compile.
- [ ] **Step 3: Implement.** Decode and encode each record once before storing it, so that `jsonb` does not refuse broken characters.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: collections with guarded fields`

### Task 6: The work log

**Files:** Create `internal/control/worklog.go`; modify `internal/control/tasks.go` (`endTask`), `internal/host/workspace_tools.go`; test `internal/control/worklog_test.go`.

**Interfaces - Produces:**

```go
type WorkItem struct { Name, State, Holder, Task, Result string; ClaimedAt time.Time; DoneAt *time.Time; Yours bool }  // State: claimed or done
func (c *Control) ClaimWork(ctx, ref AgentRef, conversation, workspace string, names []string, record func([]WorkItem) model.Message) error
func (c *Control) FinishWork(ctx, ref AgentRef, conversation, workspace string, done []Finished, record ...model.Message) error   // Finished{Name, Result string}
func (c *Control) ReleaseWork(ctx, ref AgentRef, conversation, workspace string, names []string, record ...model.Message) error
func (c *Control) ListWork(ctx, ref AgentRef, conversation, workspace, prefix, state string) ([]WorkItem, bool, error)
```

Tools: `work_claim {workspace?, names}`, `work_done {workspace?, items: [{name, result}]}`, `work_release {workspace?, names}`, `work_list {workspace?, prefix?, state?}`. An item's key is its name in lower case without surrounding spaces. A claim answers for every name and is never an error because someone else has one. `work_done` and `work_release` of an item that the task does not hold change nothing and return `NotHeld`, naming the holder. A result is at most 4 KiB.

- [ ] **Step 1: Write the failing tests**

```go
func TestClaimAtOnce(t *testing.T)        // A19.1: three agents claim the same ten items at the same moment, 20 rounds: one holder each,
                                          // and the others are told who and since when
func TestClaimAgain(t *testing.T)         // your own item: Yours, unchanged; " /Contact " and "/contact" are one item
func TestDone(t *testing.T)               // later claims get done, by whom and the result; a done item cannot be claimed or released
func TestNotHeld(t *testing.T)            // finishing or releasing someone else's item; one bad name of three changes none
func TestTaskEndReleases(t *testing.T)    // success, failure, cancelling and a missed deadline each free the claims and keep what is done; subtasks' too
func TestPausedKeeps(t *testing.T)        // a paused agent, a blocked task and a restarted agent keep their claims
func TestFailedAgentsClaim(t *testing.T)  // A19.2: held while the task is Blocked with AgentFailed; free once it is cancelled; another finishes it
func TestSharedLogAcrossRuns(t *testing.T) // isolation none: two runs claim overlapping lists in opposite order at once, 50 rounds, while tasks end: no deadlock
func TestWorkLogAccess(t *testing.T)      // read may list, not claim; a review or general conversation may not claim
```

- [ ] **Step 2:** `go test ./internal/control/` fails to compile.
- [ ] **Step 3: Implement.** Claims lock the workspace's row, then insert in order of key.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: work log`

### Task 7: Retention and deletion

**Files:** Create `internal/control/retention.go`; modify `internal/control/objects.go`, `internal/controller/controller.go`, `internal/audit/actions.go`; test `internal/control/retention_test.go`, `internal/controller/controller_test.go`.

**Interfaces - Produces:**

```go
func (c *Control) Retain(ctx, now time.Time) error                     // every workspace; safe to repeat
func (c *Control) Delete(ctx, by Caller, k spec.Key, data bool) error  // data: also delete what a workspace holds
```

For each workspace, `Retain`:

1. For runs that ended more than `retention.runs` ago: delete branch, commits, records and work items.
2. Delete artifacts older than `retention.artifacts`, unless the run is unfinished, a remaining record refers to one, or a Markdown file on `main` has `artifact:<id>`.
3. Write one `workspace.expired` entry with the counts, if there were any.
4. Outside the transaction: set the branches, run `Collect` if one went, and `Sweep` blobs unused for 7 days.

Deleting a workspace that holds anything needs `data`, otherwise `HasData` with the counts. Its repository folder is removed after the transaction, and folders with no workspace are removed at start.

- [ ] **Step 1: Write the failing tests**

```go
func TestRunDataExpires(t *testing.T)     // one second before: all there; after: gone; an unfinished run, main and isolation none are untouched
func TestArtifactsExpire(t *testing.T)    // kept by a record, by /report.md on main and by an active run; one mentioned in plain text is deleted
func TestRetainTwice(t *testing.T)        // the second call changes nothing and adds no entry
func TestSharedBlobStays(t *testing.T)    // two artifacts with one blob, one expires: the other still reads
func TestDeleteWorkspace(t *testing.T)    // StillReferenced by a team; HasData; with data: rows, folder and unused blobs go, audit entries stay
func TestDeleteRun(t *testing.T)          // its records, items, commits and branch go
func TestRetentionLoop(t *testing.T)      // controller: called at start and hourly; an error is logged and does not stop the other loop
```

- [ ] **Step 2:** `go test ./internal/control/ ./internal/controller/` fails to compile.
- [ ] **Step 3: Implement.** Retention runs beside the main loop, not in it, so that a slow `git gc` delays no run.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: workspace retention`

### Task 8: API and CLI

**Files:** Create `internal/cli/workspace.go`; modify `internal/control/{runs,files,artifacts,records,worklog}.go`, `internal/server/routes.go`, `internal/cli/{cli,run,apply}.go`, `internal/client/client.go`, `internal/audit/actions.go`; test `internal/server/server_test.go`, `internal/cli/workspace_test.go`.

| Route under `/v1/projects/{p}/workspaces/{name}` | Command `specter workspace ...` |
|---|---|
| `GET /files?run=&path=&commit=` | `ls WS [PATH] [--run RUN]` |
| `GET /file?run=&path=&commit=`, raw bytes | `cat WS PATH [--run RUN]` |
| `GET /history?run=&path=` | `log WS [PATH] [--run RUN]` |
| `GET /diff?run=&from=&to=&path=` | `diff WS [--run RUN] [FROM [TO]]`; without FROM, what the run changed |
| `POST /files`, a tar stream | `push WS DIR [--message TEXT] [--delete]` |
| `GET /records?run=&collection=` | `records WS COLLECTION [--run RUN]` |
| `GET /artifacts?run=`, `GET /artifacts/{id}` | `artifacts WS [--run RUN]`, `artifact WS ID [-o FILE]` |
| `GET /work?run=` | `work WS [--run RUN]` |
| `GET /usage` | `show WS`: size of each part |

`push` sends regular files only. It names and skips links, `.git` and anything that is not a file, keeps files that are not in the folder unless `--delete` is given, and does nothing if nothing changed. The server checks each path again and stops reading at `maxSize`.

Reads by people are audited once per request, as `workspace.read` or `artifact.read`; `ls` and `show` are not, since they return no content. `push` is audited as `workspace.pushed` with both commits.

`RunStatus` gains `Activity []Activity{Agent, Workspace string; Commits, Records, Confirmations, Artifacts, Claimed, Done int}`, where `Confirmations` counts records whose last editor is that agent and not their author. `run show` prints it as a table, and `--follow` prints a line for each increase: `first-time-0  added 6 records to notes`.

- [ ] **Step 1: Write the failing tests**

```go
func TestWorkspaceCommands(t *testing.T)  // each command's exact output after a scripted run
func TestPush(t *testing.T)               // folder in, `cat` gives the same bytes; the next run's agent reads it; a run already started does not
func TestPushSkips(t *testing.T)          // a link to /etc/passwd, .git and a socket are named and not sent; again: "nothing changed"
func TestPushHostile(t *testing.T)        // a tar with "../x", a link, a case clash, or over the limit: refused, main unchanged, no temporary files left
func TestPushDuringRun(t *testing.T)      // two pushes at once both land, or the second says MergeConflict; none is lost
func TestCatIsRaw(t *testing.T)           // binary bytes unchanged when redirected; to a terminal, control characters are removed
func TestWorkspaceReadsAudited(t *testing.T) // one entry each, with workspace, run and path; none if the entry cannot be written
func TestFollowActivity(t *testing.T)     // one line for each increase, none for no change
func TestDeleteData(t *testing.T)         // `delete workspace notes` is refused and names --delete-data; with it, done
```

- [ ] **Step 2:** `go test ./internal/server/ ./internal/cli/` fails to compile.
- [ ] **Step 3: Implement.** Names and text from agents are printed through the CLI's existing `clean`.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: workspace commands`

### Task 9: Acceptance, example and documents

**Files:** Create `examples/shared-work/{team,script}.yaml` and `examples/shared-work/files/`, `test/e2e/workspace_test.go`; modify `test/e2e/quickstart_test.go`, `README`, `docs/spec/{02-resources,03-agents-and-sandboxes,06-workspaces,07a-audit,08-operations,10-roadmap}.md`, `docs/superpowers/plans/2026-12-24-phase-1.md`.

The example is not tied to any one field of work. A folder of short documents is pushed. Three equal readers divide it through the work log, save a quotation as an artifact and record findings. A checker confirms them. A lead writes `/reports/summary.md` with links to the artifacts.

- [ ] **Step 1: Write the failing tests**

```go
func TestSharedWorkQuickstart(t *testing.T) // the README's commands, as written, ending with `workspace cat notes /reports/summary.md --run ...`
func TestNoDoubleWork(t *testing.T)       // A19 over the API, including the failed agent
func TestGuardedFields(t *testing.T)      // A20 over the API
func TestWorkspaceKillAnywhere(t *testing.T) // the example 10 times, each with one SIGKILL at a random moment (seed logged): always Succeeded;
                                          // no record, artifact, commit or item twice; Git's branches equal PostgreSQL's; fsck is clean
func TestOldDataFolder(t *testing.T)      // a data folder at migration 0004 with a running run: it finishes, and a workspace can be added
```

- [ ] **Step 2:** `go test ./test/e2e/` fails.
- [ ] **Step 3: Implement**, and bring the spec into line with the decisions above.
- [ ] **Step 4:** `go vet ./... && go test -race ./...` passes, and `go test -race -count=5 ./internal/host/ ./internal/controller/ ./test/e2e/` too.
- [ ] **Step 5: Commit** `feat: shared work example and acceptance tests`

## Done when

1. `go vet ./...` and `go test -race ./...` pass from a clean checkout with `git` installed, and with no Docker, keys or model calls.
2. A19 and A20 pass.
3. `kill -9` at any moment of the example loses nothing and records nothing twice, and Git agrees with PostgreSQL afterwards.
4. The README's commands for all three examples work as written, and a data folder from M2 still opens.
