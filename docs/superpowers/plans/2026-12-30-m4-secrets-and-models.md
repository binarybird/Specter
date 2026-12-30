# M4: Secrets and Real Models - Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Teams run on real models, with keys that are stored encrypted, replaced while runs go on, and never shown in anything Specter keeps, and with conversations that can grow past a model's context window.

**Architecture:** A `Secret` object lists its keys; their values live in their own table, encrypted. The host fetches a key through `Control` when a model call needs it and passes it to the provider's adapter for that one call. All text is scrubbed at one place, where `Control` stores it, and the host always sends what was stored. Two adapters, one for each wire format, sit behind the existing `model.Provider`.

**Tech Stack:** As in [M3](2026-12-25-m3-shared-workspaces.md), plus `github.com/anthropics/anthropic-sdk-go/v2` v2.27.0, which the phase 0 prototype already uses. The OpenAI-compatible adapter uses `net/http` only. `golang.org/x/term` reads a key from a terminal without showing it.

**Spec:** [Secret](../../spec/02-resources.md#secret), [ModelEndpoint](../../spec/02-resources.md#modelendpoint), [Security](../../spec/07-security.md#secrets), [Agents](../../spec/03-agents-and-sandboxes.md#conversations), [Audit](../../spec/07a-audit.md), and acceptance scenario A13 in the [roadmap](../../spec/10-roadmap.md#acceptance-scenarios), except its tool server parts, which are M5.

## Decisions made here

The spec leaves these open, or M4 narrows them. Correct any that are wrong.

1. **The master key is a file, `master-key`, in the data folder.** `specterd` makes it at the first start. If the database holds secrets and the file is missing or is a different key, `specterd` refuses to start and says so. It never makes a second key. Replacing the master key, and key management services, wait for phase 4. Each stored value names its master key, so nothing has to change for that.
2. **`secret set` makes a new secret, but never changes an existing one's list of keys.** If the secret exists without that key, the command is refused and says to add the key to the spec. Otherwise the next `apply` of the file would delete the value.
3. **A run without its key waits.** Its phase is `Pending` with reason `SecretNotSet` and the key's name. It starts by itself when the key is set. Task deadlines count meanwhile.
4. **A key is fetched once for each start of an agent and once after each change,** not for each call. Every fetch is audited, and one entry for each call would bury the rest. A changed key is used from the next call on.
5. **Scrubbing covers what is known when text is stored.** Setting a secret does not rewrite earlier text, and after a rotation the old value is no longer recognized. `apply` refuses an object that contains a known value.
6. **An agent's file or artifact containing a known value is refused** with `SecretDetected`. So is a `workspace push`. Other tool calls run with the scrubbed arguments.
7. **Summaries replace everything after the task.** The model then sees the opening, the task, one summary, and the messages it still has to answer, word for word. Nothing else is kept from before, because recent Claude models reject thinking that is sent back after a changed beginning. The full transcript stays readable.
8. **The agent's own model writes the summary,** with the same opening and tools, so that the cached input is used. The call counts towards token budgets, and not as a turn.
9. **Known Claude models need no `contextWindow`.** For any other name `apply` requires it. There is no lookup over the network. An `openai-compatible` endpoint must give its `url`, so that nobody sends work to a default they did not choose.
10. **A refusal by the model blocks the task** with `ModelRefused`, and is not retried. Anthropic can instead answer with another of its models. That option is off, because the role names the model to use. Switching models is already listed as later work in the roadmap.
11. **Still refused** with `NotYetSupported`: `ModelEndpoint.limits` (the roadmap has shared model limits in phase 4; a provider's own "slow down" replies are honored), `Role.secrets`, and `usableBy` entries for kinds that do not exist yet. Who may change `usableBy` waits for user roles in phase 5.
12. **`--script` stays,** and replaces every provider. Keys are still required if an endpoint names one.

## Global Constraints

Those of [M1](2026-12-24-m1-one-agent.md#global-constraints), [M2](2026-12-24-m2-several-agents.md#global-constraints) and [M3](2026-12-25-m3-shared-workspaces.md#global-constraints) still apply. In addition:

- "Each value is encrypted with its own AES-256-GCM key, which is encrypted by a master key." The master key is "never stored in the database".
- "Hosts keep values in memory only and never pass them through Ergo."
- Values are "write-only: set through a separate API call and never returned". No error, log line, status or audit entry holds one, nor a plain hash of one.
- A derived key's result "is never stored" and is limited to 64 KiB.
- "Known values are replaced with `[secret:name]` in logs, transcripts, messages and collection records." "This covers stored values, derived values, and the URL, base64 and JSON encodings of each."
- "Values under 8 characters would match ordinary text": refused unless `--allow-short`, and then not scrubbed.
- "The task and unread messages are never summarized away."
- Within one view of a conversation, requests only grow at the end. The opening, the tools and every earlier message are sent exactly as before.
- Credentials come only from `Secret` objects. No provider key, address or setting is read from the environment.
- `tokens` is uncached input, cache writes and output. `cachedTokens` is cache reads.
- The Anthropic SDK is imported only by `internal/provider`.
- Tests use local HTTP servers and never a real provider. The one live check needs the user's approval first.
- Lock order is unchanged: run, then workspace, then the rest. No network call while a lock is held.

## Review Focus

1. **The provider redirects a request to another address:** the key must not follow. The call fails and the agent pauses. (Task 6)
2. **The provider answers 429 because the account has no money or quota left:** waiting does not help, so the agent pauses at once and says why, instead of retrying for 10 minutes. (Tasks 6 and 7)
3. **A key file ends in a line break, or a pasted key has a space or line break inside:** `secret set` drops one final line break. A header value with any other control character pauses the agent with `SecretInvalid`, and the value is not shown. (Tasks 2 and 6)
4. **The connection stops halfway through a reply, or goes silent:** nothing of the reply is stored, none of its tool calls run, its tokens are counted as used, and the call is tried again. (Tasks 6 and 7)
5. **A single task or message is larger than the context window:** the task blocks with `ContextFull` after one attempt, instead of summarizing forever. (Task 8)

## Files

| Path | Responsibility |
|---|---|
| `internal/spec/{types,validate}.go`, new `internal/spec/secret.go` | The `Secret` kind, `auth`, `compactAt` |
| `internal/secret/template.go` (new) | Parses and builds derived keys. Pure functions |
| `internal/secret/seal.go` (new) | Master key file, encryption |
| `internal/secret/scrub.go` (new) | Finds known values in text and JSON |
| `internal/db/migrations/0008_secrets.sql` (new) | Schema below |
| `internal/control/secrets.go` (new) | Set, show, check, fetch, waiting runs |
| `internal/control/scrub.go` (new) | The one place that scrubs before storing |
| `internal/control/summary.go` (new) | Storing a summary, open questions |
| `internal/model/known.go` (new), `internal/model/model.go` | Model facts; what a reply can say |
| `internal/provider/{provider,anthropic,openai,sse}.go` (new) | The adapters |
| `internal/host/{host,talk}.go`, new `internal/host/summary.go` | Keys, kinds of failure, when to summarize |
| `internal/cli/secret.go` (new), `internal/server/routes.go` | Commands and routes |
| `examples/first-model/team.yaml` (new) | The README's example with a real model |

---

### Task 1: The Secret kind and its templates

**Files:** Create `internal/spec/secret.go`, `internal/secret/template.go`, `internal/model/known.go`; modify `internal/spec/{types,validate}.go`, `internal/control/snapshot.go`, `internal/cli/apply.go`; test `internal/secret/template_test.go`, `internal/spec/secret_test.go`, `internal/cli/cli_test.go`.

**Interfaces - Produces:**

```go
// package secret; imports nothing from Specter
type Template struct{ /* parsed */ }
func Parse(text string) (*Template, error)
func (t *Template) Names() []string                                  // sorted, once each
func (t *Template) Build(value func(name string) string) (string, error)   // ErrTooLarge over 64 KiB

// package spec
type Secret struct {
	Keys     []string            `json:"keys"`
	Values   map[string]string   `json:"values,omitempty"`
	Derived  map[string]string   `json:"derived,omitempty"`
	UsableBy []User              `json:"usableBy,omitempty"`   // empty: any
}
type User struct{ Kind, Name string }
type SecretRef struct{ Name, Key string }
type Auth struct{ SecretRef *SecretRef `json:"secretRef,omitempty"` }  // ModelEndpoint.Auth is *Auth
func (s *Secret) Needs(key string) []string                          // the stored keys behind a stored or derived key
func (s *Secret) Has(key string) bool                                // stored or derived
func (s *Secret) AllowsUser(k Key) bool

// package model; imports nothing from Specter
type Known struct { ContextWindow, MaxOutput int64; Efforts []string }
func Lookup(provider, name string) (Known, bool)
```

Template grammar: `{{ expr }}`, where `expr` is a name, quoted text (`'...'`, no escapes) or `concat(a, b, ...)`, followed by any number of `| filter`. `concat` takes names and quoted text only. Filters: `urlencode` (every byte except letters, digits, `-._~` as `%XX`), `base64`, `base64url` (both padded), `json`. `}}` outside an expression is ordinary text.

`Object.Refs` includes an endpoint's secret, so that deleting is refused. `takeSnapshot` skips kind `Secret`, because secrets are not pinned.

`Lookup` knows `claude-opus-5-6`, `claude-opus-5-5`, `claude-opus-5`, `claude-opus-4-8`, `claude-sonnet-5-6`, `claude-sonnet-5-5`, `claude-sonnet-5` and `claude-haiku-5-5` for provider `anthropic`: window 1,000,000, output 128,000, efforts `low`, `medium`, `high`, `xhigh`, `max`.

- [ ] **Step 1: Write the failing tests**

```go
func TestTemplate(t *testing.T)           // with user "bob", password `p@s:s/w"rd`, host "db.internal":
// "postgres://{{user | urlencode}}:{{password | urlencode}}@{{host}}/orders"  gives postgres://bob:p%40s%3As%2Fw%22rd@db.internal/orders
// "Basic {{concat(user, ':', password) | base64}}"   decodes to bob:p@s:s/w"rd
// `{"password": {{password | json}}}`                 is JSON holding the password
// "{{'{{'}}x}}"                                       gives {{x}}
// "{{a | base64 | urlencode}}"                        filters apply left to right
func TestTemplateProblems(t *testing.T)   // refused, each naming the position: "{{", "{{a", "{{}}", "{{a |}}", "{{a | upper}}", "{{a b}}",
                                          // "{{concat()}}", "{{concat(concat(a, b), c)}}", "{{'x}}", "{{env.HOME}}"
func TestTemplateSize(t *testing.T)       // 64 KiB passes, one byte more gives ErrTooLarge
func TestSecretProblems(t *testing.T)     // table: change, Code, Field
// no keys                                          Required         spec.keys
// key "1a", "a-b"; key also in values              InvalidName, DuplicateName   the element
// derived does not parse                           InvalidTemplate  spec.derived.url
// derived names an unknown key; another secret's   NotFound         spec.derived.url
// derived uses a derived key                       InvalidValue     spec.derived.url
// usableBy an unknown kind; kind ToolServer        InvalidValue, NotYetSupported   spec.usableBy[0].kind
// endpoint: unknown secret; undeclared key; a key in values   NotFound   spec.auth.secretRef.name or .key
// endpoint not in usableBy, applied from either side          NotAllowed spec.auth.secretRef
// endpoint: http URL with auth, host not loopback  InvalidValue     spec.url
// endpoint: openai-compatible without url          Required         spec.url
// endpoint: unknown model without contextWindow    Required         spec.models[0].contextWindow
// role: effort "extreme" on claude-opus-5-6        InvalidValue     spec.model.effort
// endpoint limits; role secrets                    NotYetSupported  the field
func TestKeyStillUsed(t *testing.T)       // removing a stored key while an endpoint uses it, or uses a derived key made from it: StillReferenced
func TestSecretNotPinned(t *testing.T)    // a run's snapshot does not list the secret
func TestLintCredential(t *testing.T)     // "https://bob:hunter2hunter2@host" in a template: a warning, and exit status 0
```

- [ ] **Step 2:** `go test ./internal/...` fails to compile.
- [ ] **Step 3: Implement.** Applying a changed secret re-checks every stored endpoint that refers to it. The credential warning covers a `user:password@` part without `{{`, and runs of 20 or more letters and digits that hold both.
- [ ] **Step 4:** `go test ./...` passes.
- [ ] **Step 5: Commit** `feat: secret definitions and templates`

### Task 2: Storing secrets

**Files:** Create `internal/secret/seal.go`, `internal/db/migrations/0008_secrets.sql`, `internal/control/secrets.go`, `internal/cli/secret.go`; modify `internal/control/{control,objects}.go`, `internal/server/{dev,routes}.go`, `internal/client/client.go`, `internal/cli/cli.go`, `internal/audit/actions.go`; test `internal/secret/seal_test.go`, `internal/control/secrets_test.go`, `internal/server/server_test.go`, `internal/cli/secret_test.go`.

**Interfaces - Produces:**

```go
// package secret
type Master struct{ /* 32 bytes and an ID */ }                       // prints as [master key]
func OpenMaster(path string, create bool) (*Master, error)           // ErrNoMaster if missing and !create
func (m *Master) ID() string                                         // first 16 hex digits of HMAC-SHA256(key, "id")
func (m *Master) Seal(value []byte, bound string) (Sealed, error)    // bound is authenticated, not stored
func (m *Master) Open(s Sealed, bound string) ([]byte, error)
func (m *Master) Tag(b []byte) string                                // HMAC under a separate derived key
type Sealed struct { Master string; Key, Value []byte }              // each with its nonce in front

// package control
func (c *Control) SetSecret(ctx context.Context, by Caller, k spec.Key, key string, value []byte, allowShort bool) error
func (c *Control) SecretStatus(ctx context.Context, k spec.Key) (SecretStatus, error)
func (c *Control) CheckSecret(ctx context.Context, k spec.Key) ([]KeyCheck, error)
type SecretStatus struct { Keys map[string]bool; UsedBy []string; Conditions []Condition }   // true: set. Condition ValuesSet
type Condition struct { Type string; Status bool; Reason string }
// Control gains the field Master *secret.Master, set by Dev before Open, like Log
type KeyCheck struct { Key, Problem string }                         // Problem is empty, SecretNotSet: user, or SecretTooLarge
```

```sql
CREATE TABLE secret_values (
  uid        uuid NOT NULL REFERENCES objects ON DELETE CASCADE,
  key        text NOT NULL,
  master     text NOT NULL,            -- which master key protects value_key
  value_key  bytea NOT NULL,
  value      bytea NOT NULL,
  short      boolean NOT NULL,         -- under 8 characters, so not scrubbed
  updated_at timestamptz NOT NULL,
  PRIMARY KEY (uid, key)
);
-- Rises with every change to a project's secrets, so that caches notice.
CREATE TABLE secret_versions (project text PRIMARY KEY, version bigint NOT NULL);
ALTER TABLE installation ADD COLUMN master_id text;
ALTER TABLE conversations ADD COLUMN view_from bigint NOT NULL DEFAULT 0,  -- the first turn that the model still sees
  ADD COLUMN context_tokens bigint NOT NULL DEFAULT 0,                     -- size of the last call, as reported
  ADD COLUMN edits bigint NOT NULL DEFAULT 0;                              -- rises when a stored turn differs from what was sent to be stored
ALTER TABLE agents ADD COLUMN message text NOT NULL DEFAULT '';            -- explains the reason, for people
GRANT SELECT, INSERT, UPDATE, DELETE ON secret_values, secret_versions TO specter_app;
GRANT UPDATE (master_id) ON installation TO specter_app;
```

`bound` is the secret's UID, a slash and the key's name, so a value copied to another row does not open.

| Route under `/v1/projects/{p}/secrets/{name}` | Command | Audited as |
|---|---|---|
| `PUT /values/{key}?allowShort=`, raw bytes | `secret set NAME KEY [--allow-short]`, from standard input | `secret.set`, details `key`, `change` (`set` or `rotated`) |
| `GET` (the object, with status) | `secret show NAME` | - |
| `POST /check` | `secret check NAME` | - |

Applying a secret without a key it had deletes that value and is audited as `secret.deleted` with `key`. A value is UTF-8 text without NUL, 1 byte to 64 KiB.

- [ ] **Step 1: Write the failing tests**

```go
func TestSeal(t *testing.T)               // opens again; two seals of one value differ; another bound, another master or one changed byte: an error without the value
func TestMasterFile(t *testing.T)         // made once with mode 0600; a file readable by others, or of the wrong length, is refused
func TestStartWithoutMaster(t *testing.T) // secrets stored, file removed or replaced: Dev refuses, names the file, and makes none
func TestSetSecret(t *testing.T)          // creates the secret; sets, then rotates; an undeclared key gives NotFound and says to add it to keys
func TestSetSecretProblems(t *testing.T)  // empty, NUL, invalid UTF-8, over 64 KiB, under 8 characters; a value that makes a derived key too large
func TestSecretNowhere(t *testing.T)      // after set, rotate, show, check, a failed set and a repeat of the same request, the value, its hex SHA-256
                                          // and its base64 are in no table (every column of every table is searched), log line or response
func TestRemovedKeyLosesValue(t *testing.T) // removed and declared again: unset
func TestSecretAudit(t *testing.T)        // one entry each; none if the change is refused; nothing set if the entry cannot be written
func TestSecretCommands(t *testing.T)     // exact output of set, show and check; "k\n" stores "k", "k\n\n" stores "k\n";
                                          // `secret set` from a terminal asks without echo; the value is never accepted as an argument
```

- [ ] **Step 2:** `go test ./internal/...` fails to compile.
- [ ] **Step 3: Implement.** The `Idempotency-Key` request hash uses `Master.Tag(value)`, never the value or its plain hash. `Stored.Status` becomes `any`, so that a secret can have one. Reading without echo uses `golang.org/x/term`.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: encrypted secrets`

### Task 3: Scrubbing

**Files:** Create `internal/secret/scrub.go`, `internal/control/scrub.go`; modify `internal/control/{control,conversation,messages,records,files,artifacts,push,worklog,tasks,reviews,objects,ledger}.go`, `internal/model/model.go`, `internal/server/dev.go`; test `internal/secret/scrub_test.go`, `internal/control/scrub_test.go`.

**Interfaces:**

- Consumes: `Master.Open`, `Template.Build`, `secret_versions`.
- Produces:

```go
// package secret
type Known struct{ Name, Value string }
type Scrubber struct{ /* immutable */ }                              // a nil Scrubber changes nothing
func NewScrubber(all []Known) *Scrubber
func (s *Scrubber) Text(in string) (out string, changed bool)
func (s *Scrubber) JSON(in json.RawMessage) (out json.RawMessage, changed bool, err error)   // strings, keys and numbers
func (s *Scrubber) Reader(r io.Reader) io.Reader                     // fails with ErrFound; finds values that cross reads

// package control
func (w *write) scrub(ctx context.Context, project string) (*secret.Scrubber, error)   // cached by version
func (c *Control) LogHandler(h slog.Handler) slog.Handler            // scrubs messages and attributes, for all projects

// package model
type ToolCall struct { ID, Name, Args string; Redacted bool `json:"redacted,omitempty"` }   // its arguments held a known value
// Message gains
//   Raw       json.RawMessage `json:"raw,omitempty"`        // the provider's own form, sent back as it is
//   Reasoning string          `json:"reasoning,omitempty"`  // reasoning that the provider wants back as text
```

Known values are the project's stored values of 8 characters or more and every derived key that can be built. For each: as is; percent-encoded with upper and lower case hex, and with `+` for a space; base64 and base64url, with and without padding; and as a JSON string, with and without `<`, `>` and `&` escaped. The longest match at a position wins. In JSON, strings are decoded before the search, and a number that contains a value becomes a string.

What is scrubbed, always before schema checks and size limits: turns; message bodies; task inputs, results and block reasons; review reasons; records; work item names and results; commit messages; artifact names; agent messages; and audit `Details` and `Reason`. If scrubbing changes a turn, or finds a value in its `Raw`, `Raw` is dropped, because a signed form cannot be changed. The conversation's `edits` rises.

`CommitReply` changes to return `Committed{Reminder string; Reply model.Message; Edits int64}`, and the host runs the tool calls of the stored reply. `Reservation` gains `Edits`. If it differs from the host's own count, the host reads `Turns` again before building the request.

- [ ] **Step 1: Write the failing tests**

```go
func TestScrubForms(t *testing.T)         // password `p@s:s/w"rd`, and A13's three derived keys: each form inside a sentence becomes [secret:orders-db]
func TestScrubOverlap(t *testing.T)       // one value inside another; two secrets with one value; a value next to itself
func TestScrubJSON(t *testing.T)          // nested strings, a key, a number; the result is valid JSON; large numbers keep their digits;
                                          // the text `\nabcdefgh` in JSON with value "nabcdefgh" is unchanged
func TestScrubReader(t *testing.T)        // found when split at every position; a 50 MiB file without it passes through unchanged
func TestNoSecretIsStored(t *testing.T)   // a script puts the value in a reply, tool arguments, a message, a record, a claim, a task result, a block reason
                                          // and a commit message; every column of every table is searched, and the log
func TestFileWithSecret(t *testing.T)     // workspace_commit, artifact_put and push: SecretDetected, nothing stored; still so if the agent is killed before the tool ran
func TestScrubbedTurn(t *testing.T)       // Raw is dropped for that turn only; what the host sends next equals what is stored
func TestScrubFollowsRotation(t *testing.T) // the new value is scrubbed in the first write after `set` returns
func TestApplyWithSecret(t *testing.T)    // a role prompt holding the value: ValidationFailed, code SecretDetected, without the value in the message
```

- [ ] **Step 2:** `go test ./internal/...` fails.
- [ ] **Step 3: Implement.** `w.audit` scrubs before the entry is hashed. Files are scanned through `Scrubber.Reader` while their content is written, before any lock.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: scrub known secret values`

### Task 4: Keys for running agents

**Files:** Modify `internal/control/{secrets,runs,reconcile,ledger,tasks}.go`, `internal/controller/controller.go`, `internal/host/{host,talk}.go`, `internal/model/model.go`, `internal/server/dev.go`, `internal/cli/run.go`, `internal/audit/actions.go`; test `internal/control/secrets_test.go`, `internal/host/host_test.go`, `internal/controller/controller_test.go`.

**Interfaces - Produces:**

```go
// package model
type Key struct{ /* unexported value */ }                            // String, GoString, Format, LogValue and MarshalJSON give [secret]
func NewKey(value string) Key
func (k Key) Value() string
// Request gains: Key Key `json:"-"`, MaxOutput int64, Parameters json.RawMessage

// package control
func (c *Control) FetchKey(ctx context.Context, ref AgentRef) (model.Key, int64, error)   // the value and its version; zero Key without auth
// Reservation gains KeyVersion int64

// package host: Options.Provider is replaced by
Providers func(spec.ModelEndpoint) (model.Provider, error)           // kept for each agent start
```

A new run is `Pending` if any member's endpoint needs an unset key. `advance` gets a first step, `start`, which sets it to `Running` once nothing is missing. `ActiveRuns` includes pending runs, and `SetSecret` wakes the controller. Reasons read `SecretNotSet: anthropic-key.apiKey`.

`FetchKey` checks `usableBy` as it is now. Refusals pause the agent: `SecretNotSet`, `SecretNotAllowed`, `SecretInvalid`. Each fetch is audited as `secret.fetched` with details `key`, `purpose` (`model`) and outcome `succeeded` or `denied`, and actor kind `host`.

- [ ] **Step 1: Write the failing tests**

```go
func TestRunWaitsForKey(t *testing.T)     // Pending, no agent started, `run show` names the key; after `secret set` it runs without another command
func TestWaitingRun(t *testing.T)         // it can be cancelled and paused; its deadline fails it; a second missing key keeps it waiting
func TestKeyReachesProvider(t *testing.T) // the provider gets the stored value, and a derived one
func TestRotation(t *testing.T)           // rotated between two calls: the second has the new value; also for a derived key after its template changed
func TestFetchAudited(t *testing.T)       // ten calls: one entry; a rotation: one more; a derived key: its own name
func TestUsableByIsLive(t *testing.T)     // the endpoint removed from usableBy during a run: the next call pauses the agent, and the refusal is audited
func TestStaleHostGetsNoKey(t *testing.T) // an old epoch: StaleEpoch, no value
func TestKeyNeverPrinted(t *testing.T)    // %v, %+v, %#v, %s, %q, slog and json of a Request
func TestDeleteUsedSecret(t *testing.T)   // refused while an unfinished run's pinned endpoint names it, even if the endpoint has since changed
```

- [ ] **Step 2:** `go test ./internal/...` fails to compile.
- [ ] **Step 3: Implement.** The host holds the key in the agent's struct, outside anything the actor package sees. With `--script`, `Providers` returns the scripted provider for every endpoint.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: keys for running agents`

### Task 5: What a real reply can be

**Files:** Modify `internal/model/{model,scripted}.go`, `internal/engine/builtin.go`, `internal/host/{talk,agent}.go`, `internal/control/{ledger,conversation}.go`, `internal/cli/run.go`; test `internal/model/scripted_test.go`, `internal/engine/builtin_test.go`, `internal/host/host_test.go`.

**Interfaces - Produces:**

```go
// package model
// Message gains Cut bool `json:"cut,omitempty"`: the reply hit its size limit. It has no tool calls.
// ToolCall gains WireID string `json:"wireId,omitempty"`: the provider's ID, if it differs from ID.
type Failure struct { Kind FailureKind; After time.Duration; Lost bool; Message string; Err error }   // replaces TemporaryError
type FailureKind int
const (
	Permanent FailureKind = iota  // rejected key, no money left, unknown model, bad request
	Temporary                     // overload, 5xx, timeouts, lost connections
	Refused                       // the model declined
	TooLong                       // the input does not fit
	BadHistory                    // the provider rejects Raw parts that were sent back
)
```

`Lost` means that tokens were probably used, so the reservation stays counted. `Message` is for people, at most 500 characters, and never holds request content.

| Outcome | What happens |
|---|---|
| `Cut` | The engine appends "Your reply reached the size limit and was cut off, so none of its tool calls ran. Continue in smaller steps." After 3 in a row the task blocks with `ReplyTooLong` |
| `Permanent` | The agent pauses with `ModelError` and the message, shown by `run show` |
| `Temporary` | As now: retried for 10 minutes, honoring `After` |
| `Refused` | The task blocks with `ModelRefused`. In a general conversation the agent pauses |
| `TooLong` | One summary, then one more try, then `ContextFull` (Task 8; until then `ContextFull` at once) |
| `BadHistory` | `Control.DropRaw(ctx, ref, conversation)` clears `Raw` from the view, then one more try, then `Permanent` |

Tool call IDs: a reply's ID that is empty or repeated within the reply gets a new one, and `Raw` is dropped. One that an earlier turn used gets a new `ID` and keeps the old one as `WireID`. This happens in the host, before `CommitReply`.

The script format gains `cut: true`, `error: refused | tooLong | badHistory`, `reasoning` and `id` for tool calls.

- [ ] **Step 1: Write the failing tests**

```go
func TestCutReply(t *testing.T)           // no tool ran, the model is told, and it goes on; three in a row: Blocked, ReplyTooLong; the same after a restart between them
func TestRefusedReply(t *testing.T)       // one call only; `task resume` with a text continues; other tasks of the agent go on
func TestPermanentFailureIsExplained(t *testing.T) // `run show` prints the message; `agent resume` clears it
func TestBadHistory(t *testing.T)         // Raw is gone from the stored view, the call succeeds; a second BadHistory in the same call pauses
func TestToolCallIDs(t *testing.T)        // empty, twice in one reply, and reused two turns later: every call gets its own result
func TestLostReplyIsCounted(t *testing.T) // Lost keeps the estimate in the ledger, marked estimated; not Lost releases it
```

- [ ] **Step 2:** `go test ./internal/...` fails to compile.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: handle cut, refused and rejected model calls`

### Task 6: The Anthropic adapter

**Files:** Create `internal/provider/{provider,anthropic}.go`; modify `go.mod`, `internal/model/known.go`, `internal/spec/validate.go`, `internal/host/imports_test.go`; test `internal/provider/anthropic_test.go`, `internal/provider/fake_test.go`.

**Interfaces - Produces:**

```go
// package provider
func New(e spec.ModelEndpoint) (model.Provider, error)

// package model, in known.go, so that apply does not need the SDK
func CheckParameters(provider string, parameters json.RawMessage) error   // for each role, once its endpoint is known
```

| Subject | Rule |
|---|---|
| Client | `option.WithoutEnvironmentDefaults()`, `WithMaxRetries(0)`, own HTTP client that refuses redirects. API key header for the default URL; `Authorization: Bearer` when `url` is set, as Kimi needs. The SDK's default API version |
| Request | Always streaming. `system` is the opening. Top-level `cache_control: ephemeral`. `output_config.effort` if the role sets it. `thinking`, sampling and `tool_choice` are never sent |
| `max_tokens` | `Request.MaxOutput`, which the host sets to the smallest of 32,000, the model's limit, and what `compactAt` leaves free in the window |
| `parameters` | Accepts `max_tokens` only. Anything else is `InvalidValue` on `apply` |
| History | An assistant turn with `Raw` is sent as `Raw`. Without it, text and tool calls are rebuilt. All results of one turn go in one user message, results first, with `is_error` |
| Tool schema | The whole JSON Schema passes through, including keys the SDK has no field for |
| `Raw` | The complete content blocks as received |
| Stop reasons | `tool_use`, `end_turn`, `stop_sequence`: normal. `max_tokens`: `Cut`, unfinished blocks and all tool calls removed; if no text is left the text is "(cut off)" without `Raw`. `refusal`: `Refused` with the category. `model_context_window_exceeded`: `TooLong`. `pause_turn`, `schema_enforcement_failed` and unknown ones: `Temporary`, `Lost` |
| Usage | `input_tokens + cache_creation_input_tokens + output_tokens`; `cache_read_input_tokens` |
| Errors | By status and error code, never by message text. 408, 409, 429, 5xx, 529, connection errors, and the same types inside a stream: `Temporary` with `retry-after`. 429 with a spend limit code: `Permanent`. 413, and 400 when the input is estimated above half of the window: `TooLong`. Any other 400 while `Raw` was sent: `BadHistory`. The rest: `Permanent` |
| Silence | No byte for 5 minutes: `Temporary`, `Lost`. There is no limit on the whole call |

- [ ] **Step 1: Write the failing tests,** against a local server that replays recorded event streams

```go
func TestAnthropicRequest(t *testing.T)   // exact JSON for: a first call; a history with tools; two results in one message; a redacted turn without Raw
func TestAnthropicRoundTrip(t *testing.T) // thinking, text, thinking, two tool calls: the next request holds the same blocks byte for byte
func TestAnthropicPrefix(t *testing.T)    // over 20 scripted turns with warnings and messages, each request's system, tools and messages begin with the previous one's
func TestAnthropicStops(t *testing.T)     // each row of the table, including a cut in the middle of a tool call's arguments
func TestAnthropicErrors(t *testing.T)    // each row; an overload event inside a stream; a connection closed after half a reply: Lost, no tool call
func TestAnthropicSilence(t *testing.T)   // with the limit set to 100 ms
func TestAnthropicKey(t *testing.T)       // the header for each kind of URL; ANTHROPIC_API_KEY, ANTHROPIC_BASE_URL and a profile in the environment are ignored;
                                          // a redirect to another server: that server sees no request; a key with a line break: no request, SecretInvalid, value not in the error
func TestOnlyProviderImportsSDK(t *testing.T)
```

- [ ] **Step 2:** `go test ./internal/provider/` fails to compile.
- [ ] **Step 3: Implement.** Accumulate with the SDK. Take `Raw` from the accumulated message's own parameter form, and check it against the round trip test.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: Anthropic models`

### Task 7: The OpenAI-compatible adapter

**Files:** Create `internal/provider/{openai,sse}.go`; modify `internal/provider/provider.go`, `internal/model/known.go`; test `internal/provider/openai_test.go`.

**Interfaces:** Consumes and produces the same as Task 6.

| Subject | Rule |
|---|---|
| Request | `POST {url}/chat/completions`, streaming, with `stream_options.include_usage`. The opening is a `system` message. Tools are `function` tools. Each result is its own `tool` message; an error's text begins with its code |
| Key | `Authorization: Bearer`; none if the endpoint has no `auth`. Redirects refused |
| Output limit | `max_completion_tokens`, or `max_tokens` if `parameters` sets that one |
| `effort` | Sent as `reasoning_effort`, unchecked, since names differ between providers |
| `parameters` | Any object, merged into the request. `model`, `messages`, `tools`, `tool_choice`, `stream`, `stream_options` and `n` are refused on `apply` |
| Reasoning | `reasoning_content` is stored as `Message.Reasoning` and sent back with its turn, as Kimi requires. `Raw` is not used |
| Tool calls | Pieces are joined by `index`. Arguments that are not valid JSON are stored as written and sent back as `{}` |
| Finish reasons | `stop`, `tool_calls`: normal. `length`: `Cut`. `content_filter`: `Refused`. A stream that ends without one: `Temporary`, `Lost` |
| Usage | `cached` is `prompt_tokens_details.cached_tokens`, else `cached_tokens`, else 0. Tokens are `prompt_tokens - cached + completion_tokens`. No usage: nil, so Specter estimates |
| Errors | As in Task 6. 429 with code `insufficient_quota`: `Permanent`. Code `context_length_exceeded`: `TooLong` |

- [ ] **Step 1: Write the failing tests**

```go
func TestOpenAIRequest(t *testing.T)      // exact JSON, as for Anthropic; with and without parameters, effort and auth
func TestOpenAIStream(t *testing.T)       // text; two tool calls with mixed pieces; reasoning; usage in the last event, on the final choice, and absent
func TestOpenAIBadArguments(t *testing.T) // the model gets ToolInvalidArguments, and the next request is valid JSON throughout
func TestOpenAIStops(t *testing.T)        // each finish reason, and none
func TestOpenAIErrors(t *testing.T)       // each row; an error object sent with status 200 inside the stream; an HTML error page: a short message without the page
func TestOpenAIPrefix(t *testing.T)       // as for Anthropic
func TestSSE(t *testing.T)                // CRLF, comments, several data lines, an event over 1 MiB, no final blank line
```

- [ ] **Step 2:** `go test ./internal/provider/` fails.
- [ ] **Step 3: Implement.**
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: OpenAI-compatible models`

### Task 8: Summaries of long conversations

**Files:** Create `internal/control/summary.go`, `internal/host/summary.go`; modify `internal/control/{conversation,ledger,views}.go`, `internal/host/{host,talk,prompt}.go`, `internal/spec/validate.go`, `internal/cli/run.go`; test `internal/host/summary_test.go`, `internal/control/summary_test.go`.

**Interfaces - Produces:**

```go
// package control
func (c *Control) CommitSummary(ctx context.Context, ref AgentRef, reservation, summary string, u *model.Usage, active time.Duration) (model.Message, error)
// Reservation gains Context int64: the size of the conversation's last call (tokens + cachedTokens), or 0 if unknown
// Turns returns the turns from view_from on. Transcripts still return all of them.
// model.Message gains Summary bool `json:"summary,omitempty"`
```

`compactAt` accepts 0.2 to 0.9. Before a call, the host adds the size of the last call and its estimate of what is new. At `compactAt * contextWindow` or above, it first makes a summary call: the same request so far, plus this user message, which is not stored:

> This conversation is about to be shortened. Write a summary that lets you go on without the earlier messages. Do not call tools. Include: what is done and what is left; decisions, and the reasons for them; facts, names, paths, IDs and revisions you still need, exactly as written; what others are doing for you or waiting for. The task itself and messages you have not answered will be kept, so do not repeat them.

`CommitSummary` settles the reservation, stores one user turn and points `view_from` at it, in one transaction. The turn's text is "Earlier messages were replaced by this summary, which you wrote:", the summary, and then each question that still needs an answer, word for word with its number and sender.

- Tool calls in a summary reply are ignored. If it has no text, it is asked for once more, then the task blocks with `ContextFull`.
- New messages wait until after the summary, and are never part of it.
- If the view is still at the threshold after a summary, the task blocks with `ContextFull`.

- [ ] **Step 1: Write the failing tests**

```go
func TestSummary(t *testing.T)            // usage crosses the threshold: one summary call, then a request of opening, task, summary and the new message only
func TestSummaryKeepsQuestions(t *testing.T) // an unanswered m12 is there word for word and can be answered; an answered one is not
func TestSummaryLeavesNoThinking(t *testing.T) // no Raw or Reasoning from before is ever sent again
func TestSummaryAfterRestart(t *testing.T) // killed before and after CommitSummary: one summary in the view, the ledger holds each call once, and the task ends
func TestSummaryBudget(t *testing.T)      // tokens counted, turns not; with too little budget left: BudgetExceeded, not a call
func TestSummaryTwice(t *testing.T)       // the second covers the first; the transcript shows every turn and both summaries
func TestContextFull(t *testing.T)        // a task larger than the window; an empty summary twice; TooLong after a summary: Blocked, and no more calls
func TestSummaryIsScrubbed(t *testing.T)
func TestWarningsAfterSummary(t *testing.T) // a budget warning and the list of tasks are given again, once
```

- [ ] **Step 2:** `go test ./internal/...` fails to compile.
- [ ] **Step 3: Implement.** A summary turn has role `user`, so the engine continues from it as from any message. `ContextFull` and `TooLong` from Task 5 now go through here.
- [ ] **Step 4:** `go test -race ./...` passes.
- [ ] **Step 5: Commit** `feat: summarize long conversations`

### Task 9: Acceptance, example and documents

**Files:** Create `examples/first-model/team.yaml`, `test/e2e/secret_test.go`, `test/e2e/model_test.go`; modify `cmd/specterd/main.go`, `internal/server/dev.go`, `test/e2e/quickstart_test.go`, `README.md` (quick start only), `docs/spec/{02-resources,03-agents-and-sandboxes,05-coordination,07-security,07a-audit,08-operations,10-roadmap}.md`, `docs/superpowers/plans/2026-12-24-phase-1.md`.

`specterd dev` works without `--script`. The example is one agent that writes a short text and finishes, on `claude-haiku-5-5`, with a `runBudget` of 20,000 tokens. The README gives the commands for it, and the changed lines for an OpenAI-compatible provider.

- [ ] **Step 1: Write the failing tests**

```go
func TestSecretTemplates(t *testing.T)    // A13 without tool servers: three endpoints use the URL, the header and the JSON key; a local provider decodes each to
                                          // the original password and repeats it in its reply; the transcript shows [secret:orders-db]; after rotation all three change;
                                          // a template naming another secret or an unknown key is refused on apply
func TestModelQuickstart(t *testing.T)    // the README's commands as written, with the endpoint's url pointed at a local server
func TestBothFormats(t *testing.T)        // examples/shared-work with script replies served through each adapter: Succeeded
func TestModelKillAnywhere(t *testing.T)  // the same over HTTP, 10 times, with one SIGKILL and one rotation at random moments (seed logged) and a window small enough
                                          // for summaries: always Succeeded; no turn twice; every request extends the one before it or starts with a summary
func TestDataFolderFromM3(t *testing.T)   // a data folder at migration 0007 with a running run: it finishes, and a secret can be set
func TestNothingLeaks(t *testing.T)       // after all of the above: the value is in no file of the data folder and no output, by a byte search
```

- [ ] **Step 2:** `go test ./test/e2e/` fails.
- [ ] **Step 3: Implement**, and bring the spec into line with the decisions above.
- [ ] **Step 4:** `go vet ./... && go test -race ./...` passes, then `go test -race -count=5 ./internal/host/ ./internal/controller/ ./test/e2e/`.
- [ ] **Step 5: Commit** `feat: real models, example and acceptance tests`
- [ ] **Step 6: Live check. Ask the user first,** naming the provider, the model, and the limit. One run for each wire format, of two agents that exchange a question and write one file. `contextWindow` is set low enough for one summary. Each run has a `runBudget` of 50,000 tokens, so 100,000 in all. Record tokens, cache reads and anything that differed from the local servers in the plan's M4 row. Only Kimi's key is on this machine, and Kimi accepts both formats. Claude itself stays untested until the user sets a key for it.
