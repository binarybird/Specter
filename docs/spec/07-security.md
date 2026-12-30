# Security

## Assumptions

- One organization operates the cluster, and its administrators are trusted.
- Any model can be manipulated by what it reads. Specter assumes an agent **will** sometimes attempt something it should not.
- Code in a sandbox may be hostile.
- Host daemons are trusted for the agents assigned to them. Compromise of one host SHOULD be contained to those agents.

## User access

Users authenticate with tokens, stored only as hashes, that expire. Roles are granted per project:

| Role | Can |
|---|---|
| `viewer` | Read objects, status, logs and workspaces |
| `operator` | Also create runs and tasks, answer approvals, raise run budgets, and pause, resume or stop agents |
| `editor` | Also apply and delete objects, except secret values and access grants |
| `admin` | Also set secret values and grant access |

An `editor` can write a role that uses any secret in the project, and so can indirectly use its value. To prevent that, set [`usableBy`](02-resources.md#secret) on the secret, or keep it in a separate project.

Transcripts and audit details may contain sensitive data. `viewer` can be limited independently with `transcripts: false` and `audit: false`; see [Audit](07a-audit.md#content-and-privacy).

## Agent identity

- The runtime sets `from` on every message. A model cannot choose it.
- Each host has a certificate naming it, issued when it joins with a single-use token.
- An API server accepts an action only if the agent is assigned to the host presenting that certificate, at the current epoch.
- Durable messages carry the API server's signature, which the receiving host verifies. For ephemeral ones, the receiving host checks that the sender is assigned to the host at the other end of the connection.
- Host links use mutual TLS. The Ergo cookie is a second check only. It is shared by all hosts, so it cannot tell them apart.

Ergo sets a sender's node name from its connection. Specter MUST also ensure that the name claimed on that connection matches the certificate. Whether Ergo exposes enough to do this is spike S3. Only ephemeral messages depend on it.

## Secrets

**At rest.** Each value is encrypted with its own AES-256-GCM key, which is encrypted by a master key. The master key comes from a file or a key management service, and is never stored in the database. `specterd dev` makes a file, `master-key`, in its data folder. If the database holds secrets and the file is missing or wrong, it refuses to start instead of making another.

**Derived values.** An API server builds a [derived key](02-resources.md#secret-templates) when a host fetches it. The result is never stored. The host receives the result and, for scrubbing only, the stored values it contains. Anyone who can read a derived value should be assumed to know the values inside it, since encoding is not encryption.

**In transit.** A host may fetch only the secret keys used by agents assigned to it, over mutual TLS.

**In use.**

| Use | Who sees the value |
|---|---|
| `ModelEndpoint.auth` | Host daemon only |
| `ToolServer.remote.auth` | Host daemon only |
| `ToolServer.local.secrets` | That tool server's own sandbox |
| `Workspace.files.import.auth` | Control plane only |
| `PolicyHook.auth`, `EventSink.signingSecretRef` | Control plane and, for hooks on tool calls, the host |
| `Role.secrets` | The agent's sandbox, so also the agent |

- Hosts keep values in memory only and never pass them through Ergo.
- Exposed secrets are mounted as files in memory, not environment variables, unless `exposeAs.env` is set.
- A secret in an agent's sandbox can be read by the model and sent anywhere the network rules allow. Prefer a `ToolServer`, which uses the secret without giving it to the agent.
- Known values are replaced with `[secret:name]` in logs, transcripts, messages and collection records. Commits containing one are [refused](06-workspaces.md#paths-and-safety). This covers stored values, derived values, and the URL, base64 and JSON encodings of each. It catches accidents. It does not stop an agent that disguises a value some other way.
- Values under 8 characters would match ordinary text, so they cannot be scrubbed. `specter secret set` refuses them unless given `--allow-short`. Put a short username in `values` instead.

**Rotation.** Changing a stored value, a plain value or a template changes every derived value that uses it. New values take effect on the next request for host-held secrets. Sandboxes using the secret restart at the next idle moment, or at once with `--now`.

A host fetches a key when an agent starts and after each change, not for every call.

Scrubbing knows only current values. Setting a secret does not change text stored earlier. After a rotation, the old value is no longer recognized, for example in a reply that was under way. Make old credentials invalid where they are used.

**Audit.** Each write and each fetch by a host is recorded, without the value. Fetching a derived key records that key's name. See [Audit](07a-audit.md#what-is-recorded).

## Keys

| Key | Protects | Held by | Rotation |
|---|---|---|---|
| Master key | The key of each secret | API servers, from a file or key service | Yearly, or on demand. Re-encrypts each secret's key, not the values. Old and new both work until it finishes |
| Secret value keys | One stored value each | PostgreSQL, encrypted | Replaced whenever the value is set |
| Receipt key | Accepted messages | API servers | Every 30 days. Hosts keep old public keys for 48 hours, longer than any delivery |
| Cluster certificate authority | Host and API server certificates | Controllers | Every 5 years, with both trusted during the change |
| Host certificate | One host's identity | That host | Every 30 days, automatically |
| Checkpoint key | [Audit checkpoints](07a-audit.md#immutability-and-verification) | Controllers | Yearly. Old public keys are kept |

- All API traffic uses TLS 1.3, for users as well as hosts. There is no plain HTTP option outside `specterd dev`.
- Receipts name their key. A receipt is tied to one message, recipient and body, so replaying it delivers nothing new.
- API servers check certificate revocation in PostgreSQL on each connection and each lease renewal. Other hosts are sent the change and drop their links. A host cut off from that news is already frozen by its expired lease.
- **If a key is compromised:** `specter keys revoke` stops its use at once. Undelivered messages get new receipts from the stored originals. Checkpoints signed after the suspected time are listed, to be compared with independent copies. After a master key compromise, the secret values themselves must be replaced.

## Prompt injection

A web page, tool result, message or file can carry text meant to redirect an agent. No filter reliably stops this, so the design limits what a redirected agent can do:

1. **Enforcement is outside the model.** Message rules, powers, tool lists, budgets and sandboxes hold whatever the model decides.
2. **Provenance is shown.** Content from messages, tools and workspaces is delivered with its source and marked as data.
3. **Structured types narrow the channel.** A schema with numbers and fixed choices carries far less than free text.
4. **Approvals guard serious actions.** Use `action: approve` in [tool rules](04-tools.md#tool-rules) for effects that are hard to undo.
5. **Authority does not travel with content.** A message saying "the lead approved this" grants nothing.

**The remaining risk** is a weak agent persuading a stronger one that it can reach, whether by message, task result or shared workspace. To reduce it, separate agents that read untrusted content from those holding powerful tools, allow only structured types between them, and enforce the split with [`noDirectPath`](05-coordination.md#information-paths). `specter lint` warns when a member that uses remote tools or a networked sandbox has **any** direct path that carries free text to a member with `write` tools, a shell or exposed secrets. It also reports indirect paths through other members. `--strict` turns these warnings into failures, for use in CI. They are not failures by default because a lead that talks to everyone creates such a path in almost every team.

## Tool servers

- **Remote servers** see everything an agent sends them. Allow only those you trust with the data.
- **Local servers** are third-party code. Each runs in its own sandbox, with its own network rules and secrets.
- **Tool descriptions** become part of the model's instructions, so changed ones are [disabled until accepted](04-tools.md#discovery-and-changes).
- **Browsers** combine untrusted input, wide network access and, sometimes, credentials. Give the browser to a role with little else, and pass its findings on as records.

## Agent-written code

Workspace checks and builds run code that agents wrote. They run in sandboxes without secrets. Published files are also agent-written: review them before running them anywhere that matters.

## Sandbox risks

Sandbox requirements are in [Agents and sandboxes](03-agents-and-sandboxes.md#sandboxes). A kernel flaw could allow escape from a container, giving access to that host's agents and secrets. Use `placement.hostLabels` to keep risky roles on hosts that hold no valuable secrets, until stronger isolation is available.

## Audit log

An append-only record of user changes, permission refusals, powers used, approvals, secret access, policy hook decisions, workspace publishing, and `write` or `shell` tool calls. Each entry has the time, actor, action, target, result, task and configuration used. Kept 365 days by default. The application's database account can insert and read, not modify; expiry uses a separate account.

[Audit](07a-audit.md) defines event coverage, atomic writes, identity and revision attribution, redaction, access, retention, and signed checkpoints for detecting modification.
