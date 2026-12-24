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
| `lanes` | `{}` | `repositories`: `["example"]`, and `lanes`: one [workspace](#results) with `handle` `example` |
| `status` | `{"pull_request":1}` | `conclusion`: one result for all checks together (`success`) |
| `publish_requirements` | `{"pull_request":1}` | `required_checks`: `[{"name":"test"}]` |
| `workflow_status` | `{"pull_request":1}` | `state` (`open`) and `draft` (`false`) |
| `ci_status` | `{"pull_request":1}` | `checks`: one entry with `name` (`test`), `run` and `attempt` (both 1) and `conclusion` (`success`) |
| `wait_event` | `{"pull_request":1,"after":0,"timeout_ms":100}` | `cursor` and `event`. Except for a timeout, also `run` and `attempt`. |

Every operation also accepts an optional [`repository`](#repositories). Missing
required fields, mistyped fields and extra fields are invalid. Do not send
secrets or execution settings.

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

Results always name their repository. The built-in example has one, `example`.

### Limits

Integers outside these bounds are invalid. A backend can set a lower maximum. It
rejects a number above it with `invalid_value` and the name of the argument in
`field`, and never changes a value. If a number is within the bounds, but the
target does not exist, the answer is `not_found`, also with the argument in `field`.

| Argument | Contract | Built-in example |
| --- | --- | --- |
| `pull_request` | 1 to 9007199254740991 | Only 1. Others are `not_found`. |
| `after` | 0 to 9007199254740991 | 0 or 1 |
| `timeout_ms` | 1 to 600000 (10 minutes) | 1 to 30000 |

9007199254740991 is 2^53 - 1, the largest integer that every JSON client can
represent exactly. Every number in a result has the same limit.

### Results

Clients ignore result fields that they do not know, because a later version can
add fields. Four fields have a set of values that can also grow:

| Field | Values |
| --- | --- |
| `state` | `open`, `closed`, `merged` |
| `conclusion` | `pending`, `success`, `failure`, `canceled`, `skipped`. Only `success` means passed. |
| `event` | `ci_completed`: one run attempt ended, with any conclusion. Other checks can still be pending. Read `ci_status` for results. |
| | `timeout`: no later event. |
| `holder` | `self`: your connection [holds](#holder-and-lease) the workspace. |
| | `other`: another connection has a current lease. |
| | `none`: neither. |

Never treat an unknown value as a success, or an unknown `holder` as your own
connection.

- **`lanes`:** it lists all workspaces of the caller's
  [principal](#holder-and-lease), including unfinished preparations, and no
  others. A `handle` identifies one workspace and appears only once in a
  result, also across repositories. It has the same form as a
  [repository alias](#repositories). Each entry also has `repository`, `base` (the
  commit that the workspace started from, or that its last [refresh](#refresh-and-resolve)
  brought in), `created_at` (UTC, in the form
  `2026-01-01T00:00:00Z`), `holder` and `unresolved` (an earlier write has no
  confirmed end). An optional [`path`](#preparation) says where its files are.
  `pull_request` and `head` are both absent if the workspace has no pull request.
  A backend without workspaces returns an empty list.
- **`status`:** the backend decides how it combines all checks into one
  `conclusion`. Without any check, it is `pending`, never `success`.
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
- `head` is a full lowercase commit ID (40 or 64 hex digits). A name is not empty,
  is valid text and does not contain the replacement character U+FFFD.
- `run` and `attempt` start at 1 and come together. A 0 counts as missing. An
  event other than `timeout` needs both.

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

The built-in example has one event, `ci_completed`, with cursor, run and attempt 1.
A wait with `after: 1` always ends in a timeout.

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
| `stale_revision` | A commit ID or snapshot in the request is no longer current, or the forge does not show it yet. Reads do not use it. | yes | Read the current state and decide again. Do not only replace the value. |
| `ambiguous_match` | More than one open pull request matches the workspace. Reads do not use it. | yes | Ask a maintainer. Do not repeat the request. |
| `pull_request_closed` | The pull request for this commit is closed or merged. Reads do not use it. | yes | Do not repeat the request. Read `lanes` and `workflow_status` to see which. |
| `pull_request_open` | The workspace has an open pull request. | | Wait until the pull request is merged or closed. If nobody needs it, ask a maintainer to close it. |
| `local_changes` | The workspace has work that exists nowhere else. | | Look at it with `preview`. Publish it, or give it up with [`retire`](#retire). For `refresh` and `resolve`, see [their conditions](#refresh-and-resolve). |
| `unknown_workspace` | No workspace has this handle, or the caller may not know that one does. | | Look for the workspace with `lanes`. Do not conclude that it does not exist. |
| `not_holder` | Your connection does not [hold](#holder-and-lease) the workspace. | | Claim it, then look at its current state. |
| `held` | Another connection holds the workspace and its lease has not ended. | | Leave the files alone. Claim again later. |
| `busy` | A write to the workspace is running, or a program still uses its files. | | Try again later. |
| `unresolved` | An earlier write to the workspace has no confirmed end. | | Find out what that write did. Do not repeat it. |

The last seven are only for [workspace operations](#workspace-operations).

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

A backend program is one executable, supported on Linux and macOS. The operator
chooses it with [`--backend`](cli.md#backend) when starting the adapter. A client
cannot choose it, or pass it arguments or environment variables. The adapter
starts it once for each valid request and never retries.

The program reads one JSON object from stdin, up to the end of the stream:

```json
{"version":1,"session":"4d7a…","operation":"status","arguments":{"repository":"sample","pull_request":7}}
```

- `arguments` has only the validated [arguments](#read-operations) of the
  operation. [`prepare`, `preview` and `release`](#workspace-operations) have their
  own.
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
  [values](#results). In a read, real data has `synthetic: false`. `prepare` and
  `preview` have no such field. The text in `data` reaches the model. Never put
  error or log text there, and treat names that come from a forge as untrusted.
- A program that does not support the version or the operation does nothing and
  answers `refused` with `backend_unavailable`. It may support only some reads
  and no workspace operation.
- Leave out `reason`, `field` and `data` if they have no value, and add no other
  names.
- If `after` does not fit the current head, also when the head changes during
  the wait, `wait_event` answers `refused` without a reason and never a timeout.
  The request does not name the head. Make cursors from which the program can
  tell the head that they belong to, for example from its own records.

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
| Run time of `release` | 5 seconds |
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
can be lost. It then waits for a running [write](#a-program-that-writes), sends
[`release`](#holder-and-lease) and exits. A second signal ends the adapter at
once and can leave programs running.

A client that closes the adapter's stdin must also read or close its stdout.
Otherwise the adapter can wait to write a reply and does not end before a signal.

### A program that writes

`prepare` is a write. Only its time limit stops it, not a cancellation, a
disconnect or the first signal. The adapter can therefore run up to 5 minutes
longer than its client. A client can also kill it earlier. The write then
continues without a time limit from the adapter, so the program needs its own.

The program must check the conditions of [workspace operations](#workspace-operations)
and keep the records and locks that [Holder and lease](#holder-and-lease)
describes. Several adapters can start it at the same time.

A client that cancels or loses a `prepare` must assume that it may have happened.

### Write and check a program

Start from the [example program](../examples/backend/main.go), which answers from
fixed data. Go closes files in child processes: if a child must keep a lock, pass
the locked file in `cmd.ExtraFiles`.

To check your program, run this in a source checkout of the same version as your
adapter. Name a repository and a pull request that the program can read. Choose
one that gets no push during the test, because a push can make a cursor invalid:

```sh
go test ./internal/adapter -run TestConformance -v -args \
  -backend=/usr/local/bin/my-backend -repository=sample -pull-request=7
```

With these flags, the test creates nothing. To also check `prepare`, add `-base`
with the full commit ID of the repository's current tip. The test then creates
two workspaces, which you must remove yourself. If the program returns their
`path`, the test also adds a file to one and previews it. Otherwise, check the
preview of a changed workspace yourself. The test skips operations that the
program does not support.

It checks the format and the refusals, but cannot tell whether an answer is true
or a list is complete. A failure shows what is wrong, often with the program's
reply. It shows stderr only if the program itself fails, for example with another
exit status. Both can contain private data.

## Workspace operations

With a [backend program](#backend-programs), the MCP server also offers the tools
`prepare` and `preview`. They have no command line form. The other operations here
are only contracts so far. Test backends implement `claim`, `publish` and `release`.
Until `claim` is a tool, no other connection can take over a workspace. The
[ownership design](design/ownership-recovery.md) explains why the rules below
exist. A backend must check these conditions in this order, before those of the
operation itself:

| Condition | Reason |
| --- | --- |
| All requests, reads included: the backend cannot read its records, or it uses principals and the call has no principal that it knows. A missing connection label is not this case. | `backend_unavailable` |
| `claim` and writes: the call has no connection label. `claim`: the backend has no principals. | `backend_unavailable` |
| The handle is unknown or belongs to another principal. The reply must be the same for both. | `unknown_workspace` |
| `claim` and writes: a write to the workspace is running. | `busy` |
| `claim`: another connection has a current lease. | `held` |
| Writes: the caller is not the holder. | `not_holder` |
| Writes: an earlier write is unresolved. [`refresh`, `resolve`](#refresh-and-resolve) and [`retire`](#retire) have exceptions. | `unresolved` |

A call without a label, such as one from the command line, can still read. `lanes`
then never reports `self`, and `preview` works but does not renew a lease.

### Holder and lease

A workspace belongs to a *principal*, which the backend takes from its own
configuration. The *holder* is the one connection of that principal that may
write to the workspace now. The backend knows it by the
[connection label](#backend-compatibility). No request has an argument for a
principal or a label, and a handle proves nothing.

`prepare` makes its connection the holder. The holder has a lease, 30 minutes by
default. When the lease has ended, the holder can still write, but another
connection can claim.

Each accepted request of the holder that names the handle renews the lease, also
after it has ended. The new end is the time when the request completes plus the
length of the lease. A request is accepted if it passed all checks, also when its
outcome is `uncertain`. A refused request does not renew. A backend cuts a
remaining time above the length of the lease to that length, so a clock change
cannot extend a lease.

[Claim](../internal/contract/claim.go) version 1 takes only `{"handle":"work-1"}`
and makes the calling connection the holder. It changes no files, commits or
forge state and does not continue unfinished work. It returns `repository`,
`base` and `handle` with:

| Field | Meaning |
| --- | --- |
| `lease_seconds` | The rest of the lease, at least 1. |
| `unresolved` | An earlier write has no confirmed end. This does not prevent a claim. |
| `taken_over` | Another connection held the workspace before. The files can contain its unfinished edits. |

After a lost or uncertain reply, the same connection can repeat the claim. It
gets the same `taken_over`.

When a connection has ended and its writes have finished, the adapter sends
`release` once. It has no arguments and returns no data. The backend removes this
label as the holder of every workspace, except where a write is running. `holder`
is then `none`, and later writes with this label get `not_holder`. A later claim
by another connection still reports `taken_over`. A client cannot send `release`.
If it is lost, the leases end by themselves.

The backend's records of principals, holders, leases and writes outlive its
process. It holds one lock per workspace for a whole write, until the processes
that the write started have also ended. `prepare` and `publish` record the
intended write before its first effect, and its end only when every effect is
confirmed. Without that end, and with no write running, the workspace is
`unresolved`.

Run `go test -race ./internal/sandbox -run TestOwnership` to exercise two
principals, several connections, a changed clock, a restarted backend and
requests during a push. The [test backend](../internal/sandbox/ownership.go)
keeps its records in memory.

### Preparation

The [prepare contract](../internal/contract/prepare.go) version 1 needs a
repository alias, not a path, and accepts a `base`, for example:

```json
{"repository":"sample","base":"0123456789abcdef0123456789abcdef01234567"}
```

Without `base`, the workspace starts from the current authorized tip. No read
returns that tip. With `base`, a full lowercase commit ID (40 or 64 hex digits),
the backend refuses the request if the tip is another commit.

The backend checks the session's access before reserving a new workspace. On
success it returns `repository`, the `base` that it used and a backend-assigned
`handle`. A handle has the same form as a [repository alias](#repositories). It
is not proof of ownership and must not reveal other workspaces.

If the client can reach the files, the backend can also return their absolute
directory in `path`, here and in `lanes`. It is information only: no request
accepts it, and the adapter checks only its form. Without `path`, the operator
must tell the client where the files are, for example in its instructions.

After a lost or uncertain reply, do not repeat the request. Look in `lanes` for a
workspace of this repository with a handle that no earlier reply named. Its
`holder` is `self` if you still have the same connection. If several match, ask
the operator.

Run `go test -race ./internal/... -run TestPrepare` to exercise two sessions
and real linked Git worktrees. Only the [test backend](../internal/sandbox/sandbox.go)
creates them, under an exclusively controlled temporary directory. It models
substitution between calls, not a hostile process racing filesystem access.

### Preview

[Preview](../internal/contract/preview.go) version 1 takes only `{"handle":"work-1"}`.
It is separate from the example PR's `publish_requirements` read.

A program answers, for example:

```json
{"version":1,"outcome":"ok","data":{"repository":"sample","base":"0123456789abcdef0123456789abcdef01234567","handle":"work-1","snapshot":"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff","changes":[{"status":" M","path":"main.go"},{"status":"R ","path":"docs/new.md","from":"docs/old.md"}],"requirements":[{"name":"CI / test","evidence":"missing"}]}}
```

- `snapshot` is 64 lowercase hex digits. It must change with everything that a
  publication would send: content, file mode and the target of a symbolic link.
- `changes` and `requirements` are always present, also when empty.
- `status` is one of Git's pairs for an ordinary change, a conflict or an untracked
  file: a space and one of `MTADRC`; one of `MTARC` and a space, `M`, `T` or `D`;
  or `D `, `DD`, `AU`, `UD`, `UA`, `DU`, `AA`, `UU` or `??`.
- A path is relative and clean: valid UTF-8, no leading or trailing `/`, no `.` or
  `..` element and no empty element. Git lists an untracked nested repository as
  `dir/`. If the program cannot express a change, it answers `refused`.
- `from` is present only for a rename or a copy, and differs from `path`.
- The `name` of a requirement is any text that is not empty, like the name of a
  check. Each name appears only once.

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

Run `go test -race ./internal/... -run TestPublish`. The [test backend](../internal/sandbox/publish.go)
owns a temporary worktree and a local bare remote. It accepts one fully staged
change from a detached HEAD onto a branch already at the prepared base. It
rechecks ownership, revisions, scope, snapshot and simulated checks before writing.

Only `ok` confirms publication: `remote_tip` equals the new local `commit`. An
`uncertain` result can include `commit`, `remote_tip` or both. Its `remote_tip`
is the commit that the backend observed on the remote branch. That can be
another commit, so always compare it with `commit`. An absent or different tip
does not prove that the push failed. Reconcile before taking another action.
The contract never retries automatically.

### Forge writes

These rules apply to every operation that makes one write to the forge:

- The backend sets a time limit for its request to the forge. It answers
  `uncertain` only after that request has ended or the backend has given it up.
- You can then repeat the same request. The backend looks at the forge before it
  writes.
- An uncertain forge write does not make the workspace `unresolved`, so it does not
  prevent a publication.

Known limit: forges have no compare-and-swap for these writes. A write whose reply
was lost can still arrive after its repeat. The effect is visible in the forge:

| Late write | Effect | What the client does next |
| --- | --- | --- |
| `hold` | Another hold of yours, also after you released the first one. | Call `hold` to get its ID, then release it. |
| `release_hold` | The hold is gone, even if a later `hold` confirmed it. The pull request can then be merged, and that cannot be undone. | Prevent this: repeat `release_hold` before a new [`hold`](#holds). |

### Holds

A hold keeps a pull request out of the merge queue. [Hold and release](../internal/contract/hold.go)
version 1 place and remove one:

```json
{"handle":"work-1","head":"0123456789abcdef0123456789abcdef01234567"}
{"handle":"work-1","head":"0123456789abcdef0123456789abcdef01234567","hold":3}
```

The first line is for `hold`, the second for `release_hold`. The backend checks the
conditions below. Both are requests: they never approve or merge anything and never
change permissions. Both results have `handle`, `head`, `repository`,
`pull_request` and `hold`, the ID of the hold.

`head` is the full ID of the published commit. The backend owns the repository,
branch and target branch. The client cannot name a pull request. After the
[conditions for every write](#workspace-operations), the backend
checks that `head` is the current tip of the branch. It then looks for pull
requests with the same repository, branch and target branch:

- **One is open:** it is the match. If the forge still shows another head for it,
  the backend refuses with `stale_revision`.
- **More than one is open:** the backend refuses with `ambiguous_match`.
- **None is open, but one with this exact head is closed or merged:** the backend
  refuses with `pull_request_closed`.
- **None matches:** the backend refuses with `not_found` for `handle`.

The backend reads all matching pull requests, closed ones too, before it decides
that none matches. If it cannot, it writes nothing and refuses with
`backend_unavailable`. The forge can be behind right after a publication. The
result is then `stale_revision`. If the published commit has not changed, repeat
the same request after a short wait.

The owner of a hold is the [principal](#holder-and-lease), not the connection.
A new connection of the same principal can release it after it has claimed the
workspace. The backend stores the owner so that it survives a restart. The client
cannot name an owner.

- **`hold`:** there is one hold for each owner and pull request. If the caller
  already has one, the backend places nothing and answers `ok` with its ID, also
  after new commits. If the caller has several, it returns the lowest ID.
- **`release_hold`:** the backend removes only the named hold, and only if the
  caller owns it. It checks the owner itself, because a forge can let anyone
  release a hold. `remaining` tells which holds are left on the pull request:

| `remaining` | Meaning | What the client does next |
| --- | --- | --- |
| `none` | No hold is left. | |
| `self` | The caller has another hold, for example from a late write. Others can have one too. | Call `hold` to get its ID, then release it. |
| `other` | Only other owners have a hold. | Leave it to them or ask a maintainer. |

A later version can add values. Never treat an unknown one as `none`.

After an uncertain `release_hold`, repeat it until the result is `ok` or `not_found`
for `hold` before you call `hold` again. Otherwise the late release can remove the
hold that `hold` confirmed, and the pull request can be merged.

A backend must never use a hold ID again, so that a late release cannot remove a
newer hold. A backend that cannot promise this must not offer `release_hold`.

If the forge has only one shared hold for a pull request, for example a label, the
backend keeps a record with its own ID for each hold. It removes the shared hold
only when no hold is left. A shared hold that someone placed without the backend
counts as a hold of another owner.

A hold that does not exist and a hold of another owner give the same refusal,
`not_found` for `hold`. There is one exception to the rule not to conclude
anything from `not_found`: an ID that your own `hold` returned can only be missing
because you or a maintainer released it. This is true only if the workspace still
has the same `pull_request` as in that result. Otherwise the hold can still exist
on the earlier, closed pull request. A repeated `release_hold` after a lost reply
can also end with `not_found`.

Only `ok` confirms a change, after the backend has read the holds back. An
`uncertain` result names the pull request. For `hold` it has the ID if the hold was
seen. For `release_hold` it has `remaining` if the holds could be read. The rules
for every [forge write](#forge-writes) apply.

Known limits of version 1:

- An old repeated `hold` can place a hold again after a maintainer released the
  first one.
- The backend keeps no record of an uncertain `release_hold`. It cannot refuse a
  `hold` that comes too early, and another connection of the same principal may
  not know about the release.

### Refresh and resolve

[Refresh](../internal/contract/refresh.go) version 1 brings the current tip of the
target branch into a workspace. It takes only the `handle`. If that ends in a held
conflict, `resolve` completes or aborts the merge:

```json
{"handle":"work-1"}
{"handle":"work-1","step":"complete"}
```

The first line is for `refresh`, the second for `resolve`. `step` is `complete` or
`abort`. Both operations have the same kind of result, for example:

```json
{"version":1,"outcome":"ok","data":{"repository":"sample","handle":"work-1","base":"89abcdef0123456789abcdef0123456789abcdef","head":"0123456789abcdef0123456789abcdef01234567","state":"resolving","paths":["main.go"]}}
```

`head` is the commit of the workspace after the request, and `base` the commit of the
target branch that the request was about.

| `state` | Meaning | What the client does next |
| --- | --- | --- |
| `current` | The workspace already had `base`, and nothing was pushed. | |
| `updated` | The workspace now has `base`, or its commit was pushed. | Look at the result. Checks and reviews of an earlier commit do not count for the new one. |
| `conflicted` | Local changes or commits conflict with `base` in `paths`. Nothing was changed. | Publish or undo the local changes, then refresh again. If there are none, prepare a new workspace. |
| `resolving` | The files hold an unfinished merge with conflicts in `paths`. `head` has not changed. | Edit these files, then call `resolve`. |
| `aborted` | Only after `abort`: the workspace is as it was before the merge. | |

`paths` is present only for `conflicted` and `resolving`, and then always. A backend can
leave out files that are already resolved, so for `resolving` the list can be empty.
`truncated` is `true` if the list is not complete, and left out otherwise. Never treat an
unknown `state` as `current`.

- **Push:** if the workspace has a remote branch, `refresh` and `complete` also push
  their result to it, never forced. With `ok`, the push is confirmed. A commit that an
  interrupted publication left only in the workspace is pushed with it. The state is
  then `updated`, also if `base` has not moved. Neither operation creates a remote
  branch or a pull request.
- **Moved remote branch:** if the remote branch only has more commits than the
  workspace, for example because the forge merged the target branch into it,
  `refresh` first takes them over.
- **Base:** after `current` or `updated`, `base` is also the base of the workspace.
  Make a new [preview](#preview) before you publish.
- **During a resolution,** the workspace is `unresolved`, and every write except
  `claim`, `refresh` and `resolve` is refused. `refresh` then returns the held merge.
  If the target branch has moved, it first moves the merge to the new tip and keeps
  the resolved files.
- **`complete`** commits the merge. The client only edits files, or deletes them. It
  does not need to stage or commit anything.
- **`abort`** gives up the edits in the files of the merge.
- `refresh` is also accepted while a [publication](#publication) is unresolved, if the
  backend sees that the commit exists only in the workspace.

After the [conditions for every write](#workspace-operations), the backend checks:

| Condition | Reason |
| --- | --- |
| `resolve`: no merge is held. | `requirements_not_met` |
| `refresh`: the published commit of the workspace is already in the target branch, or its pull request is closed. | `pull_request_closed` for `handle` |
| `refresh`: the workspace has a remote branch and uncommitted changes, and no merge is held. | `local_changes` |
| `refresh`: the workspace and its remote branch both have commits that the other does not have. | `requirements_not_met` |
| `refresh`: a merge is held, and the backend cannot keep the resolved files on the new tip. Abort, then refresh again. | `requirements_not_met` |
| `resolve`: a file outside the merge has changed. | `local_changes` |
| `complete`: a conflict is not resolved. | `requirements_not_met` |
| `complete`: the target branch has moved. | `stale_revision`. Call `refresh`. |

A refused request changes nothing. In two cases, a repeat alone does not help:

- **`local_changes` from `refresh`:** if the remote branch has not moved, publish the
  changes first. Otherwise `publish` is refused too. Then save the changes as a patch
  outside the workspace, restore the files, refresh, apply the patch, preview and
  publish.
- **Both sides have commits:** prepare a new workspace, copy the changes into it, and
  [retire](#retire) the old one. If the old one has an open pull request, first ask a
  maintainer to close it.

After an uncertain or lost reply to `refresh` or to `complete`, call `refresh`. It is
safe to repeat and returns the current state. After `abort`, repeat `abort`, because
`refresh` would start the merge again. `requirements_not_met` then means that no merge
is held. An `uncertain` result can have the same fields. They describe the workspace as
it was last seen, and its push can be unconfirmed.

### Retire

[Retire](../internal/contract/retire.go) version 1 removes a workspace that is no
longer needed. It takes the `handle` and, to give up unfinished work, `discard`:

```json
{"handle":"work-1"}
{"handle":"work-1","discard":"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"}
```

`discard` is the `snapshot` of a [preview](#preview). It confirms that the client has
seen what it gives up. A program answers, for example:

```json
{"version":1,"outcome":"ok","data":{"repository":"sample","handle":"work-1","kept":[{"kind":"branch","name":"task/fix-parser"},{"kind":"archive","name":"work-1-20260101"}]}}
```

`kept` names the work of this workspace that still exists and is not in the target
branch, for example its remote branch. It is always present, also when empty. Each
entry appears once:

| `kind` | `name` |
| --- | --- |
| `branch` | A Git branch, or the full name of another ref, that contains the commits |
| `commit` | The full ID of a commit that can still be fetched, for example from a closed pull request |
| `archive` | A label under which the operator finds the saved files. It has up to 255 ASCII letters, digits, `.`, `_` and `-` and starts with a letter or digit. |

A name is never a path on the host. Treat an unknown `kind` as work that still exists.

After the [conditions for every write](#workspace-operations), the backend checks
these in this order:

| Condition | Reason |
| --- | --- |
| The workspace has an open pull request, also with `discard`. | `pull_request_open` |
| `discard` is not the current snapshot. | `stale_revision` for `discard` |
| Without `discard`: there are uncommitted changes, or commits that exist only in the workspace. | `local_changes` |
| There is an ignored file that the backend can neither keep nor create again, also with `discard`. `problems` names the file, relative to the workspace. Move or delete it, then retire again. | `local_changes` |
| A program still uses the files. | `busy` |

- **Without `discard`,** no work is lost. Without an entry in `kept`, the backend
  deletes only what is in the target branch, and ignored files that can be created
  again according to its own configuration, such as build output.
- **With `discard`,** the backend can delete the work in the snapshot for good.
  Whatever it keeps is in `kept`.
- For this use, the snapshot must also change with the current commit of the
  workspace and the tip of its remote branch, and a preview must also work without
  changes.
- `retire` never closes a pull request and never deletes a remote branch.
- With `discard`, it is also accepted while a [publication](#publication) is
  unresolved, if the backend sees that the commit exists only in the workspace. A held
  merge must be [completed or aborted](#refresh-and-resolve) first.

After `ok`, `lanes` no longer has the workspace. A backend must never use its handle
again, so that a late repeat cannot remove another workspace.

An interruption must leave the workspace either whole or gone, for example because the
backend moves the directory away before it deletes it. Otherwise the backend records
the accepted request and finishes the removal when the client repeats it.

After an uncertain or lost reply, repeat the same request. `unknown_workspace` then
means that the workspace is gone. An `uncertain` result can have a `kept` list, which
can be incomplete. The repeat may not show the list again, so the backend records it
for the operator before it removes anything.
