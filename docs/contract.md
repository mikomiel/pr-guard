# Contract

MCP tools and the [command line](cli.md) share one
[read contract](../internal/contract/contract.go).

## Read operations

All six operations are read-only and use the same fixed example. Every
successful result has `synthetic: true`. Except for `lanes`, results include
`pull_request` and the full commit ID in `head`. The operations report
observations, not permission to publish or merge.

| Operation | Arguments | Other result fields |
| --- | --- | --- |
| `lanes` | `{}` | `lanes`: one workspace with `lane` (`example`), `pull_request` and `head` |
| `status` | `{"pull_request":1}` | `check`: summary result (`success`) |
| `publish_requirements` | `{"pull_request":1}` | `required_checks`: `["test"]` |
| `workflow_status` | `{"pull_request":1}` | `state` (`open`) and `draft` (`false`) |
| `ci_status` | `{"pull_request":1}` | `run` and `attempt` (both 1), `check` (name: `test`) and `conclusion` (`success`) |
| `wait_event` | `{"pull_request":1,"after":0,"timeout_ms":100}` | `run`, `attempt`, `cursor` (all 1) and `event` |

Start with `after: 0` to read the one available event, `ci_completed`. Pass
its cursor as `after: 1` to wait for another event. There is none, so the
wait returns `timeout` after `timeout_ms` milliseconds without advancing the
cursor. Timeout is not a failed check. Reads do not consume events.

Use integer arguments. Missing, mistyped or extra fields, a PR below 1, a
cursor other than 0 or 1, or a timeout outside 1–30000 are invalid. The
example backend refuses any PR above 1. Do not send secrets or execution settings.

## Outcomes

| Outcome | Meaning |
| --- | --- |
| `ok` | The read succeeded. Only this outcome has structured data. |
| `invalid_request` | The input was rejected. |
| `refused` | The backend declined the read or was unavailable. |
| `canceled` | The read stopped. |
| `uncertain` | No reliable outcome was established. |

The adapter never retries. MCP tool results carry the outcome in `_meta` under
`io.github.mikomiel/pr-guard-outcome`. Every outcome except `ok` is a tool
error (`isError: true`, no structured result). Transport errors and unknown
tools can produce protocol errors instead of tool results.

## Contract version

The read contract accepts version 1. This version is independent of the MCP
protocol date. Existing clients can omit the tool call `_meta` key
`io.github.mikomiel/pr-guard-version`. To specify a version, send the decimal
string `"1"`. An unsupported version, unknown operation or invalid argument
never reaches the backend.

## Protocol revisions

The server supports MCP revisions `2024-11-05`, `2025-03-26`, `2025-06-18`,
`2025-11-25` and `2026-07-28`. The first four start with `initialize`.
Revision `2026-07-28` uses no handshake or ping. Its clients can send
`server/discover` and include the version, client information and capabilities
in `_meta` on each request.

Run `go test -v ./cmd/pr-guard` and look for `PASS: TestStdio`. The test starts
the server, lists its tools, sends invalid requests and then reads the example
on the same connection. The session tests exercise two independent clients, one
on `2025-06-18` and one on `2026-07-28`. Both keep using their cached schemas
after a compatible catalog change. Run `go test -race ./...` to also check
cancellation, disconnects and a synthetic backend replacement after a lost reply.

## Backend compatibility

Each valid MCP call selects a trusted backend once. Calls already in
progress finish on their original backend. Later calls can use a compatible
replacement or a rollback without reconnecting or refreshing the tool list.
A missing or incompatible target is refused before the backend can act.

The resolver receives a hash of a random value generated for each connection.
This label grants no permissions. The client cannot choose it or select the
backend. The executable always uses the built-in synthetic example. Only
the [upgrade tests](../internal/adapter/resolver_test.go) substitute backends
and simulate a mutation. No write operation is exposed.

## Workspace operations (contract only)

Neither the CLI nor the MCP server exposes workspace operations. Only test
backends implement these contracts.

### Preparation

The [prepare contract](../internal/contract/prepare.go) version 1 accepts
exactly two arguments, for example:

```json
{"repository":"sample","base":"0123456789abcdef0123456789abcdef01234567"}
```

Use a repository alias, not a path, and the full lowercase commit ID
(40 or 64 hex digits). The backend checks the session's access and compares
that ID with the current authorized tip before reserving a new workspace.
On success it returns `repository`, `base` and a backend-assigned `handle`.
Aliases and handles start with a lowercase ASCII letter or digit and use
only those characters, underscores and hyphens, up to 64 characters.
A handle is not proof of ownership. After a lost or uncertain reply, reconcile
with the backend rather than repeating the request.

Run `go test -race ./internal/... -run TestPrepare` to exercise two sessions
and real linked Git worktrees. Only the [test backend](../internal/adapter/prepare_test.go)
creates them, under an exclusively controlled temporary directory. It models
substitution between calls, not a hostile process racing filesystem access.

### Preview

[Preview](../internal/contract/preview.go) version 1 takes only `{"handle":"work-1"}`.
It is separate from the example PR's `publish_requirements` read.

The backend checks ownership and reports the workspace, a snapshot ID,
changes and requirements. Each change includes Git's two status columns
(index and working tree), a repository-relative path and, for a rename or
copy, the original path in `from`. Untracked files appear individually as
`??`. Each requirement names its evidence state: `passed`, `failed` or `missing`.
A successful preview means the report is available, not that checks passed.

Run `go test -race ./internal/... -run TestPreview`. The disposable backend
requires tests and adds a documentation check if either path touches `docs/`.
It reports missing evidence rather than running checks. It compares against
the prepared commit, refuses a moved HEAD and uses Git's rename detection.
A move Git does not pair appears as separate removal and addition entries.
The snapshot covers the base, index entries, status and working files in
this fixture. It grants no permission: a publisher must recheck the current
state and evidence independently.

### Publication

[Publish](../internal/contract/publish.go) version 1 takes a workspace `handle`,
full commit IDs `base` and `expected_tip`, the preview `snapshot` and an exact
list of intended `paths` (both names for a rename). The backend owns the
branch, destination and check evidence.

Run `go test -race ./internal/... -run TestPublish`. The [test backend](../internal/adapter/publish_test.go)
owns a temporary worktree and a local bare remote. It accepts one fully staged
change from a detached HEAD onto a branch already at the prepared base. It
rechecks ownership, revisions, scope, snapshot and simulated checks before writing.

Only `ok` confirms publication: `remote_tip` equals the new local `commit`. An
`uncertain` result can include the observed commit and, if verified, the remote
tip. An absent tip does not prove a push failed. Reconcile before taking another
action. The contract never retries automatically.
