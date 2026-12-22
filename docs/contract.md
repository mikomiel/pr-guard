# Contract

MCP tools and the [command line](cli.md) share one
[read contract](../internal/contract/contract.go).

## Read operations

All six operations are read-only. The values below are those of the built-in
example. Its results have `synthetic: true`. Except for `lanes`, results include
`repository`, `pull_request` and the full commit ID in `head`. The operations
report observations, not permission to publish or merge.

| Operation | Arguments | Other result fields |
| --- | --- | --- |
| `lanes` | `{}` | `repositories`: `["example"]`, and `lanes`: one workspace with `handle` (`example`), `repository`, `pull_request` and `head` |
| `status` | `{"pull_request":1}` | `conclusion`: one result for all checks together (`success`) |
| `publish_requirements` | `{"pull_request":1}` | `required_checks`: `[{"name":"test"}]` |
| `workflow_status` | `{"pull_request":1}` | `state` (`open`) and `draft` (`false`) |
| `ci_status` | `{"pull_request":1}` | `checks`: one entry with `name` (`test`), `run` and `attempt` (both 1) and `conclusion` (`success`) |
| `wait_event` | `{"pull_request":1,"after":0,"timeout_ms":100}` | `cursor` and `event`. Except for a timeout, also `run` and `attempt`. |

Every operation also accepts an optional [`repository`](#repositories). Missing,
mistyped or extra fields are invalid. Do not send secrets or execution settings.

### Repositories

`repository` is an alias, not a path or URL. It starts with a lowercase ASCII
letter or digit and has only those characters, underscores and hyphens, up to
64 characters. To omit it, leave the field out: an empty string or `null` is
invalid.

- `lanes` without `repository` covers every repository that the caller can see.
  With it, the result covers only that repository. `repositories` lists the
  covered repositories, including those that have no workspace.
- The other operations can omit `repository` only if exactly one is visible.
  Otherwise the result is `invalid_request` with `missing_field`. The backend
  never chooses one.

Results always name their repository. The example has one, `example`.

### Limits

Integers outside these bounds are invalid. A backend can allow less. It then
rejects the value with `invalid_value` and never changes it.

| Argument | Contract | Example backend |
| --- | --- | --- |
| `pull_request` | 1 to 9007199254740991 | Only 1. Others are `not_found`. |
| `after` | 0 to 9007199254740991 | 0 or 1 |
| `timeout_ms` | 1 to 600000 (10 minutes) | 1 to 30000 |

9007199254740991 is 2^53 - 1, the largest integer that every JSON client can
represent exactly. Every number in a result has the same limit.

### Results

Clients ignore result fields that they do not know, because a later version can
add fields. Three fields have a set of values that can also grow:

| Field | Values |
| --- | --- |
| `state` | `open`, `closed`, `merged` |
| `conclusion` | `pending`, `success`, `failure`, `canceled`, `skipped`. Only `success` means passed. |
| `event` | `ci_completed`: one run attempt ended, with any conclusion. Other checks can still be pending. Read `ci_status` for results. |
| | `timeout`: no later event. |

Never treat an unknown value as a success.

- **`lanes`:** a `handle` identifies one workspace and appears only once in a
  result, also across repositories. It has the same form as a
  [repository alias](#repositories). `pull_request` and `head` are both absent
  if the workspace has no pull request.
- **`status`:** the backend decides how it combines all checks into one
  `conclusion`.
- **`publish_requirements`:** different required checks can have the same `name`.
- **`ci_status`:** `checks` has only the current result of each check. Superseded
  attempts and statuses are left out. Entries with the same `name` are different
  checks. `run` and `attempt` are both absent if the check has no run.

A backend must also follow these rules:

- Lists are complete. A backend that cannot return all entries must not answer
  `ok`.
- It maps every other conclusion of its forge, such as neutral, timed out, stale
  or waiting for approval, to one of the values above. It must never map an
  unclear one to `success`.
- `head` is a full lowercase commit ID (40 or 64 hex digits). A name is not empty
  and is valid text.

The adapter checks the format, the allowed values and that the result matches the
request. If one of these checks fails, the outcome is `uncertain`, never `ok`. It
cannot detect an incomplete list or a wrong mapping.

### Waiting for events

`wait_event` returns an event after the cursor in `after`. Start with 0,
then pass the `cursor` of the last result. Reads do not consume events.

- A cursor belongs to one repository, pull request and commit. The head can
  change while you wait, and the backend then refuses the old cursor. Read the
  current state, for example with `status`, and start again with `after: 0`.
- Cursors are ordered, but can have gaps. Do not calculate the next one.
- An event has a higher cursor than `after`, and the `run` and `attempt` that
  it is about. Its `head` is the commit of that run.
- If no event arrives within `timeout_ms`, `event` is `timeout`. The result then
  has the cursor from `after`, no `run` or `attempt`, and the `head` at the end
  of the wait. A timeout is not a failed check.

If your client has a shorter timeout of its own, use a smaller `timeout_ms`.
After a lost reply, repeat the wait with the same cursor.

The example has one event, `ci_completed`, with cursor, run and attempt 1. A wait
with `after: 1` always ends in a timeout.

## Outcomes

| Outcome | Meaning |
| --- | --- |
| `ok` | The read succeeded. Only this outcome has structured data. |
| `invalid_request` | The input was rejected. |
| `refused` | The backend declined the read or was unavailable. |
| `canceled` | The read stopped. |
| `uncertain` | No reliable outcome was established. |

The adapter never retries. Every outcome except `ok` is a tool error
(`isError: true`, no structured result). Transport errors and unknown tools
can produce protocol errors instead of tool results.

MCP tool results carry these keys in `_meta`:

| Key | Value |
| --- | --- |
| `io.github.mikomiel/pr-guard-outcome` | The outcome. Always present. |
| `io.github.mikomiel/pr-guard-reason` | A [reason](#reasons), if one is known |
| `io.github.mikomiel/pr-guard-field` | The argument that the reason is about, if one is known |

The text of a failed call repeats these values for people and models. It can
change, so a program must read them from `_meta`. The command line returns
them as `outcome`, `reason` and `field` in its JSON output.

## Reasons

A reason explains why a request was `invalid_request` or `refused`. The other
outcomes have none. "Field" marks the reasons that can name an argument.

For `invalid_request`:

| Reason | Meaning | Field | What the client does next |
| --- | --- | --- | --- |
| `unsupported_version` | The contract version is not supported. | | Send version 1 or omit the version. |
| `unknown_operation` | No read operation has this name. | | Use a name from [Read operations](#read-operations). |
| `malformed_arguments` | The arguments are not exactly one valid JSON object. | | Correct the JSON. |
| `arguments_too_large` | The input is larger than 64 KiB on the command line, or the request is larger than 1 MiB for a [backend program](#backend-programs). | | Send a smaller input. |
| `unknown_field` | An argument is not defined for this operation. | | Remove it. The response does not repeat its name, which could be a misplaced secret. |
| `duplicate_field` | An argument appears more than once. | yes | Send it once. |
| `missing_field` | A required argument is absent. | yes | Add it. |
| `invalid_value` | An argument has the wrong type or a value that is not allowed. | yes | Correct the value. |

For `refused`:

| Reason | Meaning | Field | What the client does next |
| --- | --- | --- | --- |
| `backend_unavailable` | No compatible backend is available. | | Try again later or report the problem. |
| `not_found` | The target does not exist, or the caller may not know that it does. | yes | Check the argument. Do not conclude that the target does not exist. |
| `stale_revision` | A commit ID or snapshot in the request is no longer current. Reads do not use it. | yes | Read the current state and decide again. Do not only replace the value. |

A response can omit the reason or the field. More reasons can be added, so
treat an unknown or missing reason as the plain outcome. Do not repeat an
`invalid_request` unchanged.

## Contract version

The read contract accepts version 1. This version is independent of the MCP
protocol date. Existing clients can omit the tool call `_meta` key
`io.github.mikomiel/pr-guard-version`. To specify a version, send the decimal
string `"1"`. An unsupported version, an unknown operation or an argument that
the contract does not allow never reaches the backend.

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
backend. The executable uses the built-in synthetic example or the one
[program](#backend-programs) that the operator selected. Only
the [upgrade tests](../internal/adapter/resolver_test.go) substitute backends
and simulate a mutation.

## Backend programs

A backend program is one executable on Linux or macOS. The operator chooses it
with [`--backend`](cli.md#backend) when starting the adapter. A client cannot
choose it, or pass it arguments or environment variables. The adapter starts it
once for each valid request and never retries.

The program reads one JSON object from stdin, up to the end of the stream:

```json
{"version":1,"session":"4d7a…","operation":"status","arguments":{"repository":"sample","pull_request":7}}
```

- `arguments` has only the validated [arguments](#read-operations) of the
  operation. [`prepare` and `preview`](#workspace-operations) have their own.
- `session` labels the connection with 64 hex digits. Only a read from the
  command line has none. It identifies no user and grants nothing: the program authorizes
  every request from its own configuration.
- Later versions of the adapter can add fields. Ignore unknown ones.

It writes one JSON object to stdout and exits with status 0, whatever the outcome:

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"0123456789abcdef0123456789abcdef01234567","conclusion":"success"}}
```

```json
{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}
```

- `version` repeats the version of the request.
- Names are case-sensitive. A repeated name makes the reply invalid.
- `data` has all [fields](#read-operations) of the result with the allowed
  [values](#results), and `synthetic: false` for real data. Its text reaches the
  model. Never put error or log text there, and treat names that come from a
  forge as untrusted.
- A program that does not support the version or the operation does nothing and
  answers `refused` with `backend_unavailable`. It may support only some reads
  and no workspace operation.
- If `after` does not fit the current head, also when the head changes during
  the wait, `wait_event` answers `refused` and never a timeout.

| What happens | Outcome |
| --- | --- |
| The program cannot start, or too many are running | `refused` with `backend_unavailable` |
| The request is too large. The program does not start. | `invalid_request` with `arguments_too_large` |
| The client cancels a read or `preview` | `canceled` |
| After the start: a crash, another exit status, the time limit, or a missing, invalid or oversized reply. Also a reply that claims `canceled`. | `uncertain` |

| Limit | Value |
| --- | --- |
| Run time of a read or `preview` | 60 seconds |
| Run time of `prepare` | 5 minutes |
| Run time of `wait_event` | `timeout_ms` plus 10 seconds |
| Request and reply | 1 MiB each |
| Programs at the same time | 16 for each adapter, at most 8 of them `wait_event` |

The program starts in `/` with only `PATH=/usr/local/bin:/usr/bin:/bin` in its
environment and without a terminal. To set anything else, use a wrapper script
that ends with `exec`. Stderr never enters a result.

The program runs in its own process group. To stop it, the adapter sends SIGTERM
to the group and, 2 seconds later, SIGKILL to what is left. When the main process
ends by itself, the adapter kills the rest of the group at once. It cannot stop a
process that left the group or runs as another user, and it stops nothing if the
adapter itself is killed. Choose shorter time limits of your own. A helper that
must outlive the program must leave the group and not keep its stdout.

If the client disconnects, or the adapter gets SIGINT, SIGTERM or SIGHUP, the
adapter refuses new requests and stops running reads in this way. Their results
can be lost. It then waits for a running [write](#a-program-that-writes) and
exits. A second signal ends the adapter at once and can leave programs running.

### A program that writes

`prepare` is a write. Only its time limit stops it, not a cancellation, a
disconnect or the first signal. The adapter can therefore run up to 5 minutes
longer than its client. A client can also kill it earlier. The write then
continues without a time limit from the adapter, so the program needs its own.

The program must:

- take the principal, on whose behalf it acts, from its own configuration and
  refuse a write if that or `session` is missing
- record what it is about to do before the first effect, and the result before
  it replies
- handle requests at the same time, also from several adapters

A client that cancels or loses a `prepare` must assume that it may have happened.

### Write and check a program

Start from the [example program](../examples/backend/main.go), which answers from
fixed data. Go closes files in child processes: if a child must keep a lock, pass
the locked file in `cmd.ExtraFiles`.

To check your program, run this in a source checkout of the same version as your
adapter. Name a repository and a pull request that the program can read:

```sh
go test ./internal/adapter -run TestConformance -v -args \
  -backend=/usr/local/bin/my-backend -repository=sample -pull-request=7
```

The test sends only reads. It skips those that the program does not support.
It checks the format and the refusals, but cannot tell whether an answer is true
or a list is complete. On a failure it prints the program's reply and stderr,
which can contain private data.

## Workspace operations

With a [backend program](#backend-programs), the MCP server also offers the tools
`prepare` and `preview`. They have no command line form. Nothing exposes
`publish`: only a test backend implements that contract.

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
A handle has the same form as a [repository alias](#repositories). It is not
proof of ownership. After a lost or uncertain reply, do not repeat the request.
Look for the workspace with `lanes` or ask the operator.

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
`uncertain` result can include `commit`, `remote_tip` or both. Its `remote_tip`
is the commit that the backend observed on the remote branch. That can be
another commit, so always compare it with `commit`. An absent or different tip
does not prove that the push failed. Reconcile before taking another action.
The contract never retries automatically.
