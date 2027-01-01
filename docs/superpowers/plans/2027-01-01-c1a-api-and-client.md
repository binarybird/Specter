# C1a: The Public API and Go Client - Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Anyone can build a console for Specter, in any language, from a file that describes the API exactly, or in Go with two small packages that contain no server code.

**Architecture:** The types that cross the API move from `internal/` to a public package `api`; the server uses the same types, so there is one definition. Every route in the server's table also says what it takes and returns. From the table and the types a test generates `api/openapi.json`, and fails if the committed file differs. A public package `client` has one method for each operation. The commands of `specter` use only these, and so lose the server they contain today.

**Tech Stack:** As before. `google/jsonschema-go`, which is a dependency already, infers and checks schemas. `api` and `client` use the standard library only.

**Spec:** [Console, The interface](../../spec/11-console.md#the-interface), [Operations, API](../../spec/08-operations.md#api)

## What others can write afterwards

```go
c, err := client.FromEnv()                                 // or client.New(server, token)
run, err := c.Project("default").GetRun(ctx, "fix-login")  // *api.Run
fmt.Println(run.Status.Phase, run.Status.Agents[0].State)
```

```sh
curl --unix-socket .specter/specter.sock -H "Authorization: Bearer $(cat .specter/token)" http://specter/v1/openapi.json   # for other languages
```

## Decisions made here

1. **One definition of each type.** `internal/control`, `spec`, `audit` and `policy` use the types of `api`, by alias (`type Change = api.Change`). Three of them, `Task`, `WorkItem` and `DeadLetter`, have hidden fields and embed the public type instead. Copies with conversions would drift apart.
2. **Definitions (`spec` of a Role, Team and so on) are raw JSON in Go for now:** `api.Object.Spec` is a `json.RawMessage`. The OpenAPI file describes all nine kinds in full. Public Go types for them can follow when somebody needs them.
3. **Transcripts get their own public type `api.Turn`.** Today they also send out `raw` and `reasoning`, the provider's private format of a reply. No command shows them, and as part of v1 we could never drop them. They stay stored.
4. **Object keys become lower case.** `apply` answers and errors say `{"Project": ..., "Kind": ..., "Name": ...}`, unlike every other field. They become `project`, `kind` and `name`, before v1 is fixed. Go reads the stored old form as well.
5. **v1 is fixed from here on.** The pipeline compares the file with the one on `main` for each pull request: fields, routes and parameters may be added, not removed or given another type.
6. **Values that may grow,** such as phases, states, reasons and error codes, are named in descriptions and not as `enum`, because generated clients refuse unknown values of an `enum`. Schemas of answers allow unknown fields, for the same reason.
7. **The version route** is `GET /v1/version`: `{"version": "...", "api": "v1", "features": []}`. `version` comes from Go's build information. `features` is empty until C1b adds `watch`.
8. **Both new routes need the token,** like all others. Somebody without one learns nothing. The file is also in the repository.
9. **A console that runs in a browser still needs a small server of its own,** because a web page cannot open a socket file, and Specter refuses requests that come from one (`Origin`).
10. **`specter` keeps checking files without a server** (`lint`), so it still contains `internal/spec`. It loses the control plane, database, host and sandbox code.

11. **The API is served on a socket file only,** `specter.sock` in the data folder, with mode 0600. The network port `127.0.0.1:7070` and the flag `--listen` go away. There is one way in, as with Docker's default; a network API with TLS can come later, with the same routes and types. The token stays necessary, so that reaching the socket alone is not enough.
12. **`SPECTER_SERVER` takes `unix:///path/to/specter.sock`.** The client also still accepts `http://` and `https://` addresses, which tests use and a later network API needs; `specterd` itself offers none.

**Not in C1a:** a network API, live updates, lists across projects, messages from the operator (C1b); the console and its module (C1c); tokens with fewer rights.

## Global Constraints

Those of [M1](2026-12-24-m1-one-agent.md#global-constraints) to [M7](2026-12-31-m7-failures.md#global-constraints) still apply. In addition:

- "**`api`** holds the data types and error codes, and nothing else." "Neither imports the server's code."
- "Clients MUST ignore fields and values that they do not know."
- Apart from decisions 3 and 4, no answer changes: the same fields, names and status codes as on `main`.
- Applying an unchanged object stored before this change still reports `unchanged`, and the hashes of old audit entries still match.
- What the commands print does not change.
- Work goes to branch `console-design` and reaches `main` by pull request, with at least 80% coverage of `internal`, `cmd`, `api` and `client`. No paid model calls.

## Review Focus

1. **The file says something else than the server does:** a field that is sometimes missing or `null`, a list that is `null`, a duration that is text and not a number. (Task 4)
2. **A change is sent, and the answer is lost or the server is restarting:** the client repeats it with the same key, and never repeats an upload or a stream. (Task 5)
3. **An older client meets a newer server, or the reverse:** unknown fields are ignored; a route that does not exist gives an error that says so, not a decoding error. (Task 5)
4. **The token reaches another server:** through a redirect, or because `SPECTER_SERVER` is set while the token comes from the local folder. (Task 5)
5. **Something private becomes public:** hidden fields of `Task`, secret values, the providers' raw replies, internal error causes. (Tasks 2, 4)
6. **The socket cannot be opened:** a file left by a crash, a second `specterd` on the same folder, a path longer than the system allows, another user account. (Task 1)

## Files

| File | Responsibility |
|---|---|
| `internal/server/socket.go` (new) | Opens the socket file |
| `api/values.go` (new) | `Duration`, `Size`, `Key`, `Budget` with their text forms |
| `api/errors.go` (new) | `Error`, `Problem`, `Code(err)`, a constant for each code |
| `api/objects.go`, `runs.go`, `messages.go`, `workspaces.go`, `tools.go`, `secrets.go`, `audit.go` (new) | The types of each area |
| `api/openapi.json`, `api/openapi.go` (new) | The generated file, embedded as `api.OpenAPI` |
| `internal/server/routes.go` | Each route says its ID, summary, parameters, body, answer and errors |
| `internal/server/openapi.go` (new) | Builds the file from routes and types |
| `client/client.go` (moved from `internal/client`), `client/operations.go` (new) | Calls and retries; one method per operation |
| `internal/cli/*.go` | Use `client` methods and `api` types |
| `test/consumer/` (new) | A program in a module of its own that uses `client` |
| `.github/workflows/build.yml` | Coverage and race job include `api` and `client` |

### Task 1: A socket instead of a port

**Files:** Create `internal/server/socket.go`, `socket_test.go`; modify `internal/server/dev.go`, `cmd/specterd/main.go`, `internal/client/client.go`, `test/e2e`.

**Interfaces - Produces:** `listen(folder string) (net.Listener, error)`; `client.Client.Server` may start with `unix://`; `specterd` prints `listening on unix:///...`.

- [ ] **Step 1: Write failing tests.** `TestSocket`: mode 0600, and it is gone after closing. `TestSocketLeftOver`: one left by a crash is replaced; one that answers is not, and the error says that `specterd` runs already; a file that is no socket is not deleted. `TestSocketLongPath`: in a folder with a path of 150 characters it works by a shorter relative path, or the error says to use a folder with a shorter path. `TestClientSocket`: calls, uploads and streams work over a socket. `TestNoPort` (`test/e2e`, Linux): the `specterd` process listens on no TCP port.
- [ ] **Step 2:** `go test ./internal/server ./internal/client ./test/e2e -run 'Socket|NoPort'` - Expected: FAIL.
- [ ] **Step 3: Implement.** The file `address` is no longer written; the client looks for the socket.
- [ ] **Step 4:** The three packages in full - Expected: PASS. **Commit** `feat: the API is served on a socket file`.

### Task 2: The package `api`

**Files:** Create `api/*.go` except the OpenAPI ones; modify `internal/spec`, `internal/control`, `internal/audit/entry.go`, `internal/policy/policy.go`, `internal/server`.

**Interfaces - Produces:** `api.Object{APIVersion, Kind, Metadata, Spec json.RawMessage, Status json.RawMessage}`, `api.Metadata`, `api.Run{Metadata, Spec json.RawMessage, Status RunStatus}`, `RunStatus`, `AgentStatus`, `Task`, `Input`, `Outcome`, `Result`, `Review`, `Limit`, `Activity`, `Escalation`, `Transcript`, `Turn`, `ToolCall`, `ToolResult`, `Image`, `ContactList`, `Contact`, `ContactAgent`, `Allowed`, `Decision`, `DeadLetter`, `Resent`, `File`, `Commit`, `Diff`, `Record`, `Artifact`, `WorkItem`, `Usage`, `Pushed`, `ToolState`, `FoundTool`, `Progress`, `SecretStatus`, `Condition`, `KeyCheck`, `AuditEntry`, `Change`, `Version`, `Error`, `Problem`, `Key`, `Budget`, `Duration`, `Size`; `List[T]{Items []T}`, `Page[T]{Items []T, More bool}`.

- [ ] **Step 1: Write failing tests.**
  - `TestAPIStandsAlone` (`api`): `go list -deps specter/api` names nothing but `specter/api` and the standard library.
  - `TestKeyNames` (`server`): an `apply` answer and a `ValidationFailed` error contain `"project":"default"` and no `"Project"`.
  - `TestTranscriptHidesRaw` (`server`): after a stored reply with `Raw` and `Reasoning`, the transcript has its text and tool calls, and neither field nor their values.
  - `TestOldKeyForm` (`api`): `{"Project":"p","Kind":"Role","Name":"n"}` still decodes.
- [ ] **Step 2:** Before any move, record today's answers: `internal/server/testdata/answers.json`, written by `TestAnswersStay -update` on a fixed team, run, workspace, message, dead letter and audit query, with UIDs, times and hashes replaced by placeholders. Without `-update` the test compares. Run it once - Expected: PASS.
- [ ] **Step 3:** `go test ./api ./internal/server` - Expected: the four tests FAIL.
- [ ] **Step 4: Move the types.** Comments move too. Methods that only a server needs stay behind as functions. `Error` loses its unexported field `blameless`, which becomes a wrapper type in `control` that `errors.As` still sees through.
- [ ] **Step 5:** `go test -race ./api ./internal/...` and `go test ./test/e2e` - Expected: PASS. `TestAnswersStay` differs only in the keys and in `raw` and `reasoning`; check that by reading the difference, then update it. **Commit** `refactor: the types of the API are public`.

### Task 3: The OpenAPI file

**Files:** Create `internal/server/openapi.go`, `openapi_test.go`, `api/openapi.go`, `api/openapi.json`, `internal/server/testdata/openapi-3.1-schema.json`; modify `routes.go`.

**Interfaces - Produces:**

```go
type route struct {
	pattern string
	id      string   // the operation's name, and the client method's, such as GetRun
	summary string
	query   []param  // {name, kind, about}
	in, out reflect.Type
	form    string   // of the answer: json, bytes or lines
	errors  []string // codes besides those that every route can give
	audit   []string
	run     func(context.Context, *call) (any, error)
}
func openAPI() ([]byte, error)   // sorted and indented, so that differences are readable
```

- [ ] **Step 1: Write failing tests.**
  - `TestOpenAPIFile`: `openAPI()` equals `api.OpenAPI`; `-update` writes it. The message names the command to run.
  - `TestOpenAPIIsValid`: the file matches the official OpenAPI 3.1 schema, kept in `testdata` with its licence; every `$ref` leads somewhere; IDs are unique; each `{name}` in a path is a declared parameter.
  - `TestRoutesAreDescribed`: every route has an ID, a summary, an answer and, unless it is a `GET`, the header `Idempotency-Key` as required.
  - `TestErrorCodes`: every code in `statuses` has an `api` constant, and every code that a route names has a status.
  - `TestVersionRoute`: `/v1/version` and `/v1/openapi.json` answer with the token, and with 401 without.
- [ ] **Step 2:** `go test ./internal/server -run 'OpenAPI|RoutesAre|ErrorCodes|VersionRoute'` - Expected: FAIL.
- [ ] **Step 3: Implement.** Named types become `components/schemas`. Two inferences of the library are wrong for us and need `TypeSchemas`: `json.RawMessage` is any JSON, not a list of numbers; `Duration`, `Size`, `CPU` and `Count` are text or text and number. Objects in answers do not forbid unknown fields. The nine kinds come from `internal/spec`, without `Later` fields, and with nothing `required`, because Specter fills in defaults; their description says that `specter lint` is what decides. `{kind}` routes list the nine kinds.
- [ ] **Step 4:** Same command - Expected: PASS. **Commit** `feat: the API describes itself`.

### Task 4: The server keeps to the file

**Files:** Create `internal/server/conform_test.go`; modify the `do` helper in `server_test.go`, and the tests in `internal/cli`.

- [ ] **Step 1: Write the check.** `conform(t, server)` wraps the handler in tests. For each request it finds the operation in `api.OpenAPI`, and fails the test if the status, content type or body do not match, or a query parameter is not declared. For this check, objects are made strict: an unknown field fails. Use it in every test of `internal/server`, `internal/cli` and `test/e2e` that starts a server.
- [ ] **Step 2:** `TestEveryOperationIsTried` (`server`, run last in `TestMain`'s package run): each operation was called at least once with success and once with an error. Trying a tool server is exempt from success without a container runtime.
- [ ] **Step 3:** `go test ./internal/server ./internal/cli ./test/e2e` - Expected: FAIL where the file or the server is wrong. Correct the description, not the answer, except where an answer is `null` instead of an empty list; those become `[]`, each noted in the ledger.
- [ ] **Step 4:** Same command - Expected: PASS. Then add a field to an answer without describing it: Expected: FAIL. Undo that. **Commit** `test: every answer matches the description`.

### Task 5: The package `client`

**Files:** Move `internal/client` to `client`; create `client/operations.go`, `operations_test.go`.

**Interfaces - Produces:** `New(server, token string) *Client`, `FromEnv() (*Client, error)`, `(*Client) Version(ctx)`, `(*Client) Apply(ctx, objects []json.RawMessage, ApplyOptions) ([]api.Change, error)`, `(*Client) Project(name string) *Project`. Every other operation is a method of `*Project` named after its ID, with required values as arguments and optional ones in an options struct. Uploads take an `io.Reader`, downloads an `io.Writer`, and `TestToolServer` a function for each `api.Progress`.

- [ ] **Step 1: Write failing tests.**
  - `TestClientStandsAlone`: as for `api`; only `specter/api` is added.
  - `TestEveryOperationHasAMethod`: each ID in `api.OpenAPI` is a method of `*Client` or `*Project`.
  - `TestRetries`: a `POST` whose answer is lost is sent again with the same key, and `503` with `sameKey` too; `409` is not; an upload, a stream and a cancelled context are not.
  - `TestNewerServer`: unknown fields and values are ignored. `TestOlderServer`: a missing route gives `NotFound` and says that the server may be older than the client.
  - `TestTokenStays`: a redirect is not followed; the folder's token is not sent to the server named by `SPECTER_SERVER`.
  - `TestNamesAreEscaped`: a name such as `a/b` or `..` cannot reach another route.
- [ ] **Step 2:** `go test ./client` - Expected: FAIL.
- [ ] **Step 3: Implement.** Random keys from `crypto/rand` replace `google/uuid`. The general `Do` stays public, for routes that a client does not know yet.
- [ ] **Step 4:** `go test -race ./client` - Expected: PASS. **Commit** `feat: a Go client for the API`.

### Task 6: `specter` uses them

**Files:** Modify `internal/cli/*.go`, `cmd/specter`; create `test/consumer/go.mod`, `main.go`, `test/consumer_test.go`.

- [ ] **Step 1: Write failing tests.**
  - `TestSpecterHasNoServer`: `go list -deps specter/cmd/specter` does not contain `internal/control`, `server`, `host`, `db` or `sandbox`, nor `pgx` or `ergo`.
  - `TestConsumer`: a program in its own module, with a `replace` line and no other dependency, builds with `GOPROXY=off`, and lists the runs of a server started by the test.
- [ ] **Step 2:** `go test ./internal/cli ./test -run 'HasNoServer|Consumer'` - Expected: FAIL.
- [ ] **Step 3: Implement.** Replace each `c.call` by a method. No command builds a path any more.
- [ ] **Step 4:** `go test ./internal/cli ./test/...` - Expected: PASS, with the tests of the commands' output unchanged. Note the size of `specter` before (25.99 MB) and after. **Commit** `refactor: specter is an ordinary client`.

### Task 7: Documents and pipeline

- [ ] **Step 1:** Write into `08-operations.md` the version route, the file, the rules for v1 and the error table as generated; mark C1a as built in `11-console.md` and `10-roadmap.md`; add `docs/api-clients.md`, one page on writing a client in Go and in another language, including decision 9 and the `replace` line. `README.md` stays as it is.
- [ ] **Step 2:** In `build.yml`, add `./api/...` and `./client/...` to `-coverpkg` and to the race job. Add a step for pull requests: a small Go program in `.github/` compares `api/openapi.json` with the one on `main`, and fails if something was removed or has another type. Test it on two small files, one good and one bad.
- [ ] **Step 3:** `go vet ./...`, `gofmt -l .`, `go mod tidy -diff`, the race run, the whole suite, and `.github/coverage.sh` at 80 - Expected: PASS. **Commit** `docs: how to write a client`.

Then: one review of the whole branch by a fresh reviewer, fixes with tests, and the user's decision about the pull request.
