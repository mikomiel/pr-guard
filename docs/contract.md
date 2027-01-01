# Contract

MCP tools and the [command line](cli.md) share one
[read contract](../internal/contract/contract.go).

To write a backend that only reads, use the sections from
[Read operations](#read-operations) to [Contract version](#contract-version) and
[Backend programs](#backend-programs). You can skip
[A program that writes](#a-program-that-writes) and everything from
[Workspace operations](#workspace-operations) on.

## Contents

- [Read operations](#read-operations) ([Repositories](#repositories), [Limits](#limits), [Results](#results), [Text from a backend](#text-from-a-backend), [Next step](#next-step), [Findings and excerpts](#findings-and-excerpts), [Waiting for events](#waiting-for-events), [Waiting until settled](#waiting-until-settled))
- [Outcomes](#outcomes) and [Reasons](#reasons)
- [Contract version](#contract-version), [Protocol revisions](#protocol-revisions), and [Backend compatibility](#backend-compatibility)
- [Backend programs](#backend-programs)
- [Built-in backend capabilities](#built-in-backend-capabilities)
- [Workspace operations](#workspace-operations) ([Holder and lease](#holder-and-lease), [Preparation](#preparation), [Preview](#preview), [Publication](#publication), [Forge writes](#forge-writes), [Holds](#holds), [Refresh and resolve](#refresh-and-resolve), [Retire](#retire))

## Built-in backend capabilities

| Capability | Forgejo 17+ | github.com |
| --- | --- | --- |
| Read operations (`lanes`, `status`, `publish_requirements`, `workflow_status`, `ci_status`, `wait_event` `settled`/`timeout`) | Yes | Yes |
| `wait_event` `ci_completed` | Yes | No (`settled` or `timeout` only) |
| `ci_status` `run`, `attempt`, and `excerpt` | Yes | Yes |
| Workspaces (`prepare`, `claim`, `preview`, `retire`, `cleanup`, `run`) | Yes (requires `state_dir`, `workspace_dir`, `principal`) | Yes (requires `state_dir`, `workspace_dir`, `principal`) |
| Push tools (`publish`, `refresh`, `resolve`) | Yes (requires `secret_scan`, `write_token`) | Yes (requires `secret_scan`, `write_token`) |
| Holds (`hold`, `release_hold`) | Yes (only when `forge.hold_label` is configured) | Yes (only when `forge.hold_label` is configured) |
| Remote branch deletion (`delete_landed_branch`) | Yes (with `write_token`) | Yes (with `write_token`) |

## Read operations

All six operations are read-only. The values below are those of the built-in
example. Its results have `synthetic: true`. Except for `lanes`, results include
`repository`, `pull_request` and the full commit ID in `head`. The operations
report observations, not permission to publish or merge.

| Operation | Arguments | Other result fields |
| --- | --- | --- |
| `lanes` | `{}` (optional `holder`, `compact`) | `repositories`: `["example"]`, and `lanes`: one [workspace](#results) with `handle` `example` |
| `status` | `{"pull_request":1}` | `conclusion`: one result for all checks together (`success`) |
| `publish_requirements` | `{"pull_request":1}` | `required_checks`: `[{"name":"test"}]` |
| `workflow_status` | `{"pull_request":1}` | `state` (`open`) and `draft` (`false`). A backend can add [`next_step`](#next-step), `next_step_reason` (when `next_step` is absent on an open PR), and [`findings`](#findings-and-excerpts). |
| `ci_status` | `{"pull_request":1}` (optional `compact`, `include_excerpts`) | `checks`: one entry with `name` (`test`), `run` and `attempt` (both 1) and `conclusion` (`success`). A backend can add an [`excerpt`](#findings-and-excerpts) to a failed or canceled check. |
| `wait_event` | `{"pull_request":1,"after":0,"timeout_ms":100}` | `cursor` and `event`. For `ci_completed`, also `run` and `attempt`. Accepts an optional [`until`](#waiting-until-settled). |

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

Integers outside these bounds are invalid. A backend can set a lower maximum, but
always accepts the minimum. It rejects a number above its maximum with `invalid_value`
and the name of the argument in `field`, and never changes a value. If a number is
within the bounds, but the target does not exist, the answer is `not_found`, also with
the argument in `field`.

| Argument | Contract | Built-in example |
| --- | --- | --- |
| `pull_request` | 1 to 9007199254740991 | Only 1. Others are `not_found`. |
| `after` | 0 to 9007199254740991 | 0 or 1. Others are `unknown_cursor`. |
| `timeout_ms` | 1 to 7200000 (2 hours) | 1 to 30000 |
| `hold` | 1 to 9007199254740991 | Only a [backend program](#backend-programs) has [holds](#holds). |

9007199254740991 is 2^53 - 1, the largest integer that every JSON client can
represent exactly. Every number in a result has the same limit.

### Results

Clients ignore result fields that they do not know, because a later version can
add fields. Five fields have a set of values that can also grow:

| Field | Values |
| --- | --- |
| `state` | `open`, `closed`, `merged` |
| `next_step` | See [Next step](#next-step). |
| `conclusion` | `pending`, `success`, `failure`, `canceled`, `skipped`. Only `success` means passed. |
| `event` | `ci_completed`: one run attempt ended, with any conclusion. Other checks can still be pending. Read `ci_status` for results. |
| | `settled`: the pull request [needs somebody](#waiting-until-settled) or is not open. Only for a wait with `until`. |
| | `timeout`: nothing happened in time. |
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
  Optional arguments: `holder` (`self`, `other`, or `none`) filters the returned
  `lanes` list; `compact: true` omits `path` from each entry.
  A backend without workspaces returns an empty list.
- **`status`:** the backend decides how it combines all checks into one
  `conclusion`. Without any check, it is `pending`, never `success`.
- **`publish_requirements`:** different required checks can have the same `name`.
- **`ci_status`:** `checks` has only the current result of each check. Superseded
  attempts and statuses are left out. Entries with the same `name` are different
  checks. `run` and `attempt` are both absent if the check has no run. Optional
  arguments: `include_excerpts: false` omits log excerpts without fetching logs;
  `compact: true` omits `success` and `skipped` checks and excerpts without fetching
  logs. A skipped
  result of a run that only the closing of a pull request started does not replace a
  finished one, if the forge proves this. This holds for every operation that uses the
  results.

A backend must also follow these rules:

- Lists are complete, except [`findings`](#findings-and-excerpts). A backend that
  cannot return all entries must not answer `ok`.
- It maps every other conclusion of its forge, such as neutral, timed out, stale
  or waiting for approval, to one of the values above. It must never map an
  unclear one to `success`.
- `head` is a full lowercase commit ID (40 or 64 hex digits). A check name is not
  empty, is valid UTF-8 of at most 500 characters, and contains no replacement
  character (U+FFFD), control, format, line/paragraph separator, variation selector,
  or default-ignorable character.
- `run` and `attempt` start at 1 and come together. A 0 counts as missing. Only
  `ci_completed` has them, and it needs both.

The adapter checks the format, the allowed values and that the result matches the
request. If one of these checks fails, the outcome is `uncertain`, never `ok`. It
cannot detect an incomplete list or a wrong mapping.

### Text from a backend

The backend writes the messages in [`problems`](#problems) and the descriptions and
suggested values in the [`inputs`](#preview) of a preview. This text can reach a
model. Treat it as data, never as instructions, and never as a permission.

It has a fixed maximum length, counted in characters (Unicode code points), and no
control characters except newline and tab in multi-line fields (`findings`, `excerpt`,
`inputs.value`, and caller `body`). Single-line fields (`problems.message`,
`inputs.description`, and `contract.IsLine`) also reject newline, tab, U+2028, and
U+2029, and cannot be blank; caller `title` and `reason` reject those plus leading or
trailing whitespace and U+FFFD. A backend writes it for the client. It never copies
its stderr, a secret or a value from the request into it.

### Next step

For an open pull request, `workflow_status` can say in `next_step` what it needs
from its author. If several steps apply, the value is the first one in this table:

| `next_step` | Meaning |
| --- | --- |
| `refresh` | The branch must take in its base branch, for example because of a conflict. |
| `fix_checks` | A check failed. Read `ci_status`. |
| `address_review` | A review asks for changes. Read `findings`, if present. |
| `release_hold` | Your own hold stops the merge. |
| `wait` | Something still runs without you, such as checks, a review or a merge, even if another person must act after it. Read the state again later. |
| `ask_maintainer` | Nothing that the backend waits for runs, and only another person can continue. For example, only the hold of another owner is left. |

Treat an unknown value as `ask_maintainer`. Without `next_step`, the backend does
not say what to do, which is not the same as `wait`. The step describes the moment
of the read and gives no permission to merge.

A backend gives `ask_maintainer`, never `wait`, for a state that it does not know.
It can also give `ask_maintainer` for a required check that has not started for too
long, if the forge says that it has not started. Such a check stays `pending`.
If it cannot read everything that the step depends on, it leaves `next_step` out.
When `next_step` is absent on an open pull request, `next_step_reason` can explain why:

| `next_step_reason` | Meaning |
| --- | --- |
| `conflict_unknown` | The forge did not report whether the pull request has a merge conflict. |
| `reviews_unavailable` | Reviews could not be read. |
| `checks_unavailable` | Check statuses could not be read. |
| `hold_unavailable` | Hold state could not be read. |
| `required_check_unread` | A required check result or its run lookup could not be read. |

A closed or merged pull request has neither `next_step` nor `next_step_reason`.

### Findings and excerpts

Two optional fields hold free text from a review or a log. The rules for
[text from a backend](#text-from-a-backend) apply, but the author can be anyone who
can change the pull request.

| Field | Content | Limits |
| --- | --- | --- |
| `findings` in `workflow_status` | Results of the reviews of `head`. Each has `blocking` (`true`: resolve it before a merge) and `text`. | 20 entries, 1000 characters in each `text` |
| `excerpt` in an entry of `ci_status` | The part of the log that best shows why the check failed. Only with the `conclusion` `failure` or `canceled`. | 5 entries with an excerpt, 4000 characters in each |

An absent field means "not available", not "nothing found". An empty `findings`
list means that no review of `head` so far has a finding. A review can still be due.

The text is not empty. A backend removes control characters that are not allowed,
such as terminal colors, and shortens text that is too long. It can also split such a
text: the next entries then have the other parts, and each starts with `[continued]`. It
puts blocking findings first. If it leaves some out, the last entry says so and is blocking if one
of those is. It never returns text that the caller may not see, and removes secrets
as far as it can recognize them.

### Waiting for events

`wait_event` returns an event after the cursor in `after`. Start with 0,
then pass the `cursor` of the last result. Reads do not consume events.

- A cursor belongs to one repository, pull request and commit. The head can
  change while you wait, and the backend then refuses the old cursor with
  `unknown_cursor` for `after`, or without a reason. Read the current state, for
  example with `status`, and start again with `after: 0`, which fits every head.
- Cursors are ordered, but can have gaps. Do not calculate the next one.
- `ci_completed` has a higher cursor than `after`, and the `run` and `attempt` that
  it is about. Its `head` is the commit of that run. A forge can count attempts for
  each job. Then there is one event for each job that ends, and several events can have
  the same `run` and `attempt`.
- `timeout` and [`settled`](#waiting-until-settled) have the cursor from `after`, no
  `run` or `attempt`, and the `head` at the end of the wait. A timeout is not a
  failed check.

If your client has a shorter timeout of its own, use a smaller `timeout_ms`.
After a lost reply, repeat the wait with the same cursor.

The built-in example has one event, `ci_completed`, with cursor, run and attempt 1.
A wait with `after: 1` or with `until` always ends in a timeout.

### Waiting until settled

With `"until":"settled"`, `wait_event` skips single runs and waits until the pull
request needs somebody. The event is `settled` as soon as one of these is true, also
if it was already true at the start:

- The pull request is not open.
- Its [`next_step`](#next-step) is known and is not `wait`. An absent `next_step`
  never counts as settled.

Then read `workflow_status`. Use `after: 0`: the wait then continues when the head
changes. `settled` has the same form as a timeout, with the cursor from `after` and no
`run` or `attempt`. If the pull request does not settle within `timeout_ms`, the
event is `timeout`.

A backend that does not support `until` answers `invalid_request` with
`invalid_value` for `until`. If it ignores the argument and returns `ci_completed`,
the outcome is `uncertain`.

## Outcomes

| Outcome | Meaning |
| --- | --- |
| `ok` | The operation succeeded. Only this outcome has a structured result. |
| `invalid_request` | The input was rejected. |
| `refused` | The backend declined the request or was unavailable. |
| `canceled` | The operation stopped before it had a result. |
| `uncertain` | No reliable outcome was established. |

A panic of the adapter in a tool call also gives `uncertain`. The adapter writes a line
that starts with `pr-guard: panic: tool=` and the stack, without the panic value or
arguments, to stderr.

The adapter never retries. Every outcome except `ok` is a tool error
(`isError: true`, no structured result). Transport errors and unknown tools
can produce protocol errors instead of tool results.

MCP tool results carry these keys in `_meta`:

| Key | Value |
| --- | --- |
| `io.github.mikomiel/pr-guard-outcome` | The outcome. Always present. |
| `io.github.mikomiel/pr-guard-reason` | A [reason](#reasons), if one is known |
| `io.github.mikomiel/pr-guard-field` | The argument that the reason is about, if one is known |
| `io.github.mikomiel/pr-guard-problems` | The [`problems`](#problems) of an `invalid_request` or `refused`, if there are any |
| `io.github.mikomiel/pr-guard-data` | Only for `uncertain`: what the backend observed, if it reports that. It does not confirm the operation. |

The text of a failed call repeats these values for people and models. It can
change, so a program must read them from `_meta`. The command line returns
them as `outcome`, `reason`, `field`, `problems` and `data` in its JSON output.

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
| `backend_unavailable` | No compatible backend is available, or it cannot run what the request needs. | | Try again later or report the problem. |
| `not_found` | The target does not exist, or the caller may not know that it does. | yes | Check the argument. Do not conclude that the target does not exist. |
| `stale_revision` | A commit ID or snapshot in the request is no longer current, or the forge does not show it yet. | yes | Read the current state and decide again. Do not only replace the value. |
| `unknown_cursor` | The wait cannot start from this cursor. It can belong to another commit. | yes | Read the current state and start again with `after: 0`. |
| `requirements_not_met` | A rule of the backend is not met, for example by the content or the state of a workspace. | | Correct what [`problems`](#problems) says, then look at the current state. |
| `ambiguous_match` | More than one open pull request matches the workspace. | yes | Ask a maintainer. Do not repeat the request. |
| `pull_request_closed` | The pull request for this commit, or of the workspace, is closed or merged. | yes | Do not repeat the request. Read `lanes` and `workflow_status` to see which. |
| `pull_request_open` | The workspace has an open pull request. | | Wait until the pull request is merged or closed. If nobody needs it, ask a maintainer to close it. |
| `local_changes` | The workspace has work that exists nowhere else. | | Look at it with `preview`. Publish it, or give it up with [`retire`](#retire). For `refresh` and `resolve`, see [their conditions](#refresh-and-resolve). |
| `unknown_workspace` | No workspace has this handle, or the caller may not know that one does. | | Look for the workspace with `lanes`. Do not conclude that it does not exist. |
| `not_holder` | Your connection does not [hold](#holder-and-lease) the workspace. | | Claim it, then look at its current state. |
| `held` | Another connection holds the workspace and its lease has not ended. | | Leave the files alone. Claim again later. |
| `busy` | A write to the workspace is running, or a program still uses its files. | | Try again later. |
| `unresolved` | An earlier write to the workspace has no confirmed end. | | If a `refresh` has left a merge or an unconfirmed push, or holds a conflict, [finish it](#refresh-and-resolve). For a publication, see [how to finish it](#an-unfinished-publication). Do not repeat another write. |

The last ten are only for [workspace operations](#workspace-operations).

Where this contract names the reason or the field for a case, a backend must send it.
In other cases a response can omit them. More reasons can be added, so treat an unknown
or missing reason as the plain outcome. Do not repeat an `invalid_request` unchanged.

### Problems

A backend can explain an `invalid_request` or `refused` in `problems`, a list of
at most 5 entries:

```json
{"version":1,"outcome":"refused","reason":"requirements_not_met","problems":[{"message":"Check test has not passed for this snapshot."}]}
```

- `message` is one line of 1 to 500 characters (no tab, newline, U+2028, U+2029, or
  other control characters, and not blank) for people and models. It is
  [text from the backend](#text-from-a-backend). A program must not depend on it.
- `field` is optional. It names the argument to correct or, for a
  [publication](#publication), an input.

The adapter leaves out an entry whose message breaks these rules, and every entry
after the fifth. If `field` has no such name, it keeps only the message. The other
outcomes have no problems.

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
backend. The executable uses the built-in synthetic example, the one
[program](#backend-programs) that the operator selected or the
[built-in backend](cli.md#built-in-backend). Only
the [upgrade tests](../internal/adapter/resolver_test.go) substitute backends
and simulate a mutation.

## Backend programs

A backend program is one executable, supported on Linux and macOS. The operator
chooses it with [`--backend`](cli.md#backend) when starting the adapter. A client
cannot choose it, or pass it arguments or environment variables. The adapter
starts it once for each valid request and never retries.

With [`--config`](cli.md#built-in-backend) instead, the program is the adapter's own
executable. It gets the arguments `backend --config FILE` from the operator's start
arguments. A `--backend` program gets no arguments. All other rules of this section
apply to both.

The program reads one JSON object from stdin, up to the end of the stream:

```json
{"version":1,"session":"4d7a…","client":"example-agent","operation":"status","arguments":{"repository":"sample","pull_request":7}}
```

- `arguments` has only the validated [arguments](#read-operations) of the
  operation. The [workspace operations](#workspace-operations) have their own.
- `session` labels the connection with 64 hex digits. Only a read from the
  command line has none. It identifies no user and grants nothing: the program authorizes
  every request from its own configuration.
- `client` is the name that the MCP client gives for itself, 1 to 100 printable ASCII
  characters, for example to label a pull request. It is not proof of who calls: a client
  can send any name, so never use it to allow something. It is absent for another name or
  none, on the command line and in [`release`](#holder-and-lease).
- Later versions of the adapter can add fields. Ignore unknown ones.

It writes one JSON object to stdout and exits with status 0, whatever the outcome
(exception: a canceled read handled by `pr-guard backend --config FILE` exits with
status `130` without writing a JSON reply):

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"0123456789abcdef0123456789abcdef01234567","conclusion":"success"}}
```

```json
{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}
```

- `version` repeats the version of the request.
- Names are case-sensitive. A repeated name makes the reply invalid.
- `data` has all [fields](#read-operations) of the result with the allowed
  [values](#results). In a read, real data has `synthetic: false`. The
  workspace operations have no such field. The text in `data` reaches the model, so
  follow the rules for [text from a backend](#text-from-a-backend) and for
  [findings and excerpts](#findings-and-excerpts). Never put errors or logs of the
  program itself there, and treat names that come from a forge as untrusted.
- A program that does not support the version or the operation does nothing and
  answers `refused` with `backend_unavailable`. It may support only some reads
  and no workspace operation.
- Leave out `reason`, `field`, `problems` and `data` if they have no value, and add
  no other names.
- If `after` does not fit the current head, also when the head changes during
  the wait, `wait_event` answers `refused` with `unknown_cursor` for `after` and
  never a timeout. A refusal without a reason stays valid.
  The request does not name the head. Make cursors from which the program can
  tell the head that they belong to, for example from its own records.

| What happens | Outcome |
| --- | --- |
| The program cannot start, or too many are running | `refused` with `backend_unavailable` |
| The request is too large. The program does not start. | `invalid_request` with `arguments_too_large` |
| The client cancels a read or `preview` | `canceled` |
| After the start: a crash, another exit status, the time limit, or a missing, invalid or oversized reply. Also a reply that claims `canceled`. | `uncertain` |

To tell the operator why, the adapter writes one line to its own
[stderr](cli.md#backend) for each request that fails for one of these causes:

```
pr-guard: backend failed: operation=status cause=time_limit duration_ms=60012
```

| `cause` | What happened | Outcome |
| --- | --- | --- |
| `start_failed` | The program cannot start. | `refused` |
| `program_limit` | Too many programs are running. | `refused` |
| `wait_limit` | Too many `wait_event` programs are running. | `refused` |
| `time_limit` | The adapter stopped the program at its time limit, however it then ended. | `uncertain` |
| `exit_status` | It ended with another exit status (`status=3`) or a signal (`signal=SIGKILL`, or a number for a rare one). | `uncertain` |
| `reply_too_large` | It exited with status 0, but the reply is over the limit. | `uncertain` |
| `reply_invalid` | The adapter cannot read the reply, for example because it is missing or not JSON. | `uncertain` |
| `reply_mismatch` | The reply can be read but does not fit the request, for example another pull request or version. | `uncertain` |

The line has only words and numbers that the adapter makes itself. `operation` is
the operation of the request. It can also be [`release`](#holder-and-lease), which
the adapter sends itself. `duration_ms` counts from the start of the program, and is
0 for a limit. There is no line for a successful or canceled read, for a read that
ends because the adapter stops, or for a reply in which the program reports a
failure in a valid way.

| Limit | Value |
| --- | --- |
| Run time of a read or `preview` | 5 minutes |
| Run time of any other workspace operation, except `release` | 10 minutes |
| Run time of `release` | 5 seconds |
| Run time of `wait_event` | `timeout_ms` plus 60 seconds |
| Request and reply | 1 MiB each |
| Programs at the same time | Default 16 for each adapter, at most 8 of them `wait_event`; configurable up to 128 programs and 127 waits (`max_waits < max_programs`) via `--max-programs` / `--max-waits` or built-in configuration |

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
A client that takes the adapter's stderr must also read it. Otherwise enough
failure lines fill the pipe, and then failed requests get no reply.

### A program that writes

Every workspace operation except `preview` is a write. Only its time limit stops it,
not a cancellation, a disconnect or the first signal. The adapter can therefore run
up to 10 minutes longer than its client. A client can also kill it earlier. The write
then continues without a time limit from the adapter, so the program needs its own.

The program must check the conditions of [workspace operations](#workspace-operations)
and keep the records and locks that [Holder and lease](#holder-and-lease)
describes. Several adapters can start it at the same time.

A client that cancels or loses a write must assume that it may have happened. The
text of an `uncertain` result says what to do next. The adapter never repeats a write:
that is always a decision of the client.

### Write and check a program

Start from the [example program](../examples/backend/main.go), which answers from
fixed data. Go closes files in child processes: if a child must keep a lock, pass
the locked file in `cmd.ExtraFiles`.

The example cannot pass the test below with `-base`, because its `prepare` always
returns the same workspace. Without `-base`, it passes with `-repository=sample` and
`-pull-request=7`.

To check your program, run this in a source checkout of the same version as your
adapter. Name a repository and a pull request that the program can read. Choose
one that gets no push during the test, because a push can make a cursor invalid:

```sh
go test ./internal/adapter -run TestConformance -timeout 0 -v -args \
  -backend=/usr/local/bin/my-backend -repository=sample -pull-request=7
```

Keep `-timeout 0`: each request has its own time limit, so the test process needs none.

With these flags, the test creates nothing. To also check `prepare`, add `-base`
with the full commit ID of the repository's current tip. The test then creates
two workspaces. It stops if `prepare` returns the same workspace twice or one that
`lanes` already had.

If the program supports `lanes`, it must show both with the same `repository`, `base`
and `path`, and with the `holder` `self`. No other workspace may have the same
directory. If one of these is wrong, the test stops before it changes anything. Without
`lanes`, nothing shows that the workspaces are new, so the test only previews one and
leaves both. Then check the other operations yourself.

With `lanes`, the test also checks the other operations, but only on its two new
workspaces. Each check needs only the support for the operation that it uses:

- It claims one of them from its own session and from another one, which the program
  must refuse.
- It refreshes one of them. The program must refuse this from another session.
- It asks for `hold` and `release_hold` without a pull request, for the end of a merge that
  does not exist, and for a `publish` and a `retire` with a wrong snapshot. The program
  must refuse all of these.
- If the program returns the `path`, it adds a file, changes it and previews it each
  time. It never overwrites a file. Without `path`, check the preview of a changed
  workspace yourself.
- At the end, it retires both, also with `discard` for the added file. The program must
  refuse the snapshot of an earlier preview. A program that cannot `discard` yet must say
  so for every snapshot. The test then removes its own file and retires without
  `discard`. If the program does not support `retire` or
  the test fails, you must remove them yourself.

The test never publishes, never places or releases a hold and never ends a merge. Try
that yourself in a repository for tests. The test skips operations that the program
does not support.

It checks the format and the refusals, but cannot tell whether an answer is true
or a list is complete. A failure shows what is wrong, often with the program's
reply. It shows stderr only if the program itself fails, for example with another
exit status. Both can contain private data.

## Workspace operations

With a [backend program](#backend-programs), the MCP server also offers the tools
`prepare`, `claim`, `preview`, `publish`, `hold`, `release_hold`, `refresh`, `resolve` and
`retire`. With [`--config`](cli.md#built-in-backend), it offers `prepare`, `claim`,
`preview` and [`retire`](workspaces.md#retire) for Forgejo, GitHub, and GitLab, offers
`publish`, `refresh` and `resolve` only if a repository sets `secret_scan`, and offers
`hold` and `release_hold` only when `forge.hold_label` is configured. They have
no command line form. The [ownership design](design/ownership-recovery.md) explains why
the rules below exist. A backend must check these conditions in this order, before those
of the operation itself:

| Condition | Reason |
| --- | --- |
| All requests, reads included: the backend cannot read its records, or it uses principals and the call has no principal that it knows. A missing connection label is not this case. | `backend_unavailable` |
| `claim` and writes: the call has no connection label. `claim`: the backend has no principals. | `backend_unavailable` |
| The handle is unknown or belongs to another principal. The reply must be the same for both. | `unknown_workspace` |
| `claim` and writes: a write to the workspace is running. | `busy` |
| `claim`: another connection has a current lease. | `held` |
| Writes: the caller is not the holder. | `not_holder` |
| Writes: an earlier write is unresolved. [`publish`](#an-unfinished-publication), [`refresh`, `resolve`](#refresh-and-resolve) and [`retire`](#retire) have exceptions. | `unresolved` |

A call without a label, such as one from the command line, can still read. `lanes`
then never reports `self`, and `preview` works but does not renew a lease.

### One reason for one problem

A user gets the same reason for the same problem in every operation. These are rules
for backends. The adapter cannot check them. A write checks them after the conditions
above. `problems` says what to do.

| Case | Outcome and reason |
| --- | --- |
| `prepare`: the repository has as many workspaces as the backend allows. Parallel requests count too. | `refused`, `requirements_not_met`. A problem with the `field` `repository` names the limit. Retire a workspace or ask the operator. |
| The target branch was rewritten: its new tip does not contain a tip that the backend has seen. Each operation that needs the current target branch refuses, before it compares `base` or another commit ID with the tip. The backend never forces its old ref forward. | `refused`, `requirements_not_met`. A problem names the branch. The operator must deal with it. |
| A check command or a scan could not run: a crash, a time limit or an invalid answer. | `preview`: `ok`, and the requirement is `missing`. A write: `refused`, `backend_unavailable`, and a problem names the check. It never passes. |
| A check command or a scan ran and refused the change. | `preview`: `ok`, and the requirement is `failed`. A write: `refused`, `requirements_not_met`, and a problem has its text. |
| `publish`, `refresh` and `resolve` with `complete`: the backend requires a secret scan choice for each repository, and the operator has made none. | `refused`, `backend_unavailable`. A problem names the repository. |
| `retire` with `discard`, and the backend cannot discard yet. | `invalid_request`, `invalid_value` for `discard`, for every snapshot. |
| A merge, fast-forward, checkout or `abort` would overwrite or remove an ignored or untracked file. | Nothing changes. `refused`, `local_changes`, and a problem names the file. See the one [exception](#files-in-the-way). |

If a write has already changed something when a check cannot run, the outcome is
`uncertain`, as for any write without a known end.

### Holder and lease

A workspace belongs to a *principal*, which the backend takes from its own
configuration. No request, connection label, forge account or file in a workspace
names it. The *holder* is the one connection of that principal that may
write to the workspace now. The backend knows it by the
[connection label](#backend-compatibility). No request has an argument for a
principal or a label, and a handle proves nothing.

`prepare` makes its connection the holder. The holder has a lease of 30
minutes. When the lease has ended, the holder can still write, but another
connection can claim.

Each accepted request of the holder that names the handle renews the lease, also
after it has ended. The new end is the time when the request completes plus the
length of the lease. A request is accepted if it passed all checks, also when its
outcome is `uncertain`. A refused request does not renew. A `preview` can leave
the lease as it is while something else keeps every claim out of the workspace. A
backend cuts a remaining time above the length of the lease to that length, so a clock
change cannot extend a lease.

[Claim](../internal/contract/claim.go) version 1 takes only `{"handle":"work-1"}`
and makes the calling connection the holder. It changes no work tree file, commit or
forge state and does not continue unfinished work. It only settles an
[unfinished publication](#an-unfinished-publication) before it answers, which can update
the record and the index and fetch into the private clone. It returns
`repository`, `base` and `handle` with:

| Field | Meaning |
| --- | --- |
| `lease_seconds` | The rest of the lease, at least 1. |
| `unresolved` | An earlier write has no confirmed end. This does not prevent a claim. |
| `taken_over` | Another connection held the workspace before. The files can contain its unfinished edits. |

After a lost or uncertain reply, the same connection can repeat the claim. It
gets the same `taken_over`.

After a reconnect, find the workspace with `lanes` and claim it. While the lease of
the old connection lasts, the answer is `held`. After a claim with `taken_over`, look
at the files and the preview before you change anything.

When a connection has ended and its writes have finished, the adapter sends
`release` once. It has no arguments and returns no data. The backend removes this
label as the holder of every workspace, except where a write is running. `holder`
is then `none`, and later writes with this label get `not_holder`. A later claim
by another connection still reports `taken_over`. A client cannot send `release`.
If it is lost, the leases end by themselves.

The backend's records of principals, holders, leases and writes outlive its
process. It holds one lock per workspace for a whole write, until the processes
that the write started have also ended. `prepare` and `publish` record the
intended write before its first effect, and its end only when the evidence shows
it. Without that end, and with no write running, the workspace is `unresolved`.

The operator of the built-in backend can hold this lock for another program with
[`run`](workspaces.md#run-a-program-in-a-workspace). `claim` and writes then get `busy`.

Run `go test -race ./internal/backend ./internal/workspace` to exercise two
principals, several connections, leases that are too long after a clock change,
damaged records and requests during a publication. The
[built-in backend](../internal/workspace/holder.go) keeps its records on disk.

### Preparation

The [prepare contract](../internal/contract/prepare.go) version 1 needs a
repository alias, not a path, and accepts a `base`, for example:

```json
{"repository":"sample","base":"0123456789abcdef0123456789abcdef01234567"}
```

Without `base`, the workspace starts from the current authorized tip. No read
returns that tip. `base` is a full lowercase commit ID (40 or 64 hex digits). If the
tip is another commit, the backend refuses the request with `stale_revision` and the
`field` `base`. A [rewritten target branch](#one-reason-for-one-problem) comes first.
If the repository does not exist or the caller may not know that it does, the refusal is
`not_found` with the `field` `repository`.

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

Run `go test -race ./internal/backend ./internal/workspace -run 'TestPrepare|TestCreate'`
to exercise real linked Git worktrees, existing directories and links, and
preparations that fail or are killed. The
[built-in backend](../internal/workspace/create.go) creates them. The tests do not
model a hostile process that races filesystem access.

### Preview

[Preview](../internal/contract/preview.go) version 1 takes only `{"handle":"work-1"}`.
It is separate from the example PR's `publish_requirements` read.

A program answers, for example:

```json
{"version":1,"outcome":"ok","data":{"repository":"sample","base":"0123456789abcdef0123456789abcdef01234567","handle":"work-1","tip":"absent","snapshot":"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff","changes":[{"status":" M","path":"main.go"},{"status":"R ","path":"docs/new.md","from":"docs/old.md"}],"requirements":[{"name":"CI / test","evidence":"missing"}],"inputs":[{"name":"risk","description":"What can go wrong, in one sentence.","required":true}]}}
```

- `tip` is the current commit of the remote branch that a publication would update,
  as a full commit ID, or `absent` if there is no such branch. A program that cannot
  read it leaves `tip` out. That never means `absent`.
- `snapshot` is 64 lowercase hex digits. It must change with everything that a
  publication would send: content, file mode and the target of a symbolic link. It
  must also change with the current commit of the workspace and with `tip`.
- `changes` and `requirements` are always present, also when empty. A clean
  workspace also has a preview.
- `status` is one of Git's pairs for an ordinary change, a conflict or an untracked
  file: a space and one of `MTADRC`; one of `MTARC` and a space, `M`, `T` or `D`;
  or `D `, `DD`, `AU`, `UD`, `UA`, `DU`, `AA`, `UU` or `??`.
- A path is relative and clean: valid UTF-8, no leading or trailing `/`, no `.` or
  `..` element and no empty element. Git lists an untracked nested repository as
  `dir/`. If the program cannot express a change, it answers `refused`.
- `from` is present only for a rename or a copy, and differs from `path`.
- The `name` of a requirement is any text that is not empty, like the name of a
  check. Each name appears only once.
- `inputs` lists at most 32 values that the program wants from the client for a
  publication. Leave it out if there are none. Each entry has:
  - `name`: unique, in the form of a [repository alias](#repositories) and not the
    name of an argument of `publish`.
  - `description`: one line of 1 to 500 characters (no tab, newline, U+2028, U+2029,
    or other control characters, and not blank).
  - `required`: whether a publication needs the value.
  - `value`: optional, a suggestion. It is one text or a list of 1 to 32 texts, each
    with 1 to 4,000 characters and not blank. It has no effect until the client
    sends it.

The current commit of the workspace can be one that the backend did not make, and
`changes` can lack what is in it. If `publish` refuses such a commit, the backend says
so in a requirement that is `failed`: its `name` tells that there is such a commit.
The `snapshot` confirms that commit too, so look at it before you send
[`discard`](#retire).

An input never asks for a permission. Only the operator can give one, outside this
contract. The client sends the values with [`publish`](#publication).

A backend defines its inputs in its own configuration. No request, file in a
workspace or text on the forge adds or changes one. `publish` accepts the names that
`preview` of the same workspace lists.

The backend checks ownership and reports the workspace, a snapshot ID,
changes and requirements. Each change includes Git's two status columns
(index and working tree), a repository-relative path and, for a rename or
copy, the original path in `from`. Untracked files appear individually as
`??`. Each requirement names its evidence state: `passed`, `failed` or `missing`.
A successful preview means the report is available, not that checks passed.

Run `go test -race ./internal/backend ./internal/workspace -run
'TestPreview|TestChanges|TestSnapshot|TestRefused|TestNested'`. The
[built-in backend](../internal/workspace/snapshot.go) reports each configured check
as `missing` and any `inputs` configured for the repository (`publish` validates
supplied names, types, and required values against them). It runs the checks during `publish`. It reports the
tip if it can read the remote branch. It compares against HEAD.
If that is neither the prepared commit nor one that `publish` or `refresh` made, the first
requirement is `failed` and names the commit. It reports a rename only for a staged
removal and addition with the same content. Other moves appear as separate removal
and addition entries. The snapshot covers HEAD, `tip`, index entries, status and
working files. It grants no permission: a publisher must recheck the current state
and evidence independently.

A preview can first settle an [unfinished publication](#an-unfinished-publication),
also for a connection that is not the holder. That changes only the record and the
index of the workspace, and can fetch commits into the clone.

### Publication

[Publish](../internal/contract/publish.go) version 1 commits the change of a
workspace, pushes the commit and opens a pull request if there is none:

```json
{"handle":"work-1","base":"0123456789abcdef0123456789abcdef01234567","expected_tip":"absent","snapshot":"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff","paths":["main.go"],"title":"Fix the parser","body":"It failed on an empty line.","inputs":{"risk":"Only the parser changes."}}
```

| Argument | Value |
| --- | --- |
| `handle`, `base`, `snapshot` | As in the [preview](#preview). |
| `expected_tip` | The `tip` of the preview: a full commit ID or `absent`. |
| `paths` | Exactly the paths to publish, with both names of a rename. An empty list [finishes a publication](#an-unfinished-publication). |
| `title` | Optional. The subject of the new commit and the title of a pull request that this call opens. An open pull request keeps its title. One line of 1 to 256 characters, without white space at the ends. |
| `body` | Optional. The reason for the change, up to 60,000 bytes. It is not blank and has no control characters except line feeds and tabs. |
| `inputs` | Optional. 1 to 32 values for the inputs of the preview, by name. Each has the form of `value` there. |

An open pull request also keeps its description, with the edits made on the forge, also
when a publication moves its head. The exception is a backend whose operator has set it
up to write the description for each head, for example with a command. Such a backend can
also write the commit message and the title of a new pull request from `title`, `body`
and `inputs` (receiving `handle`, `client`, `inputs`, `parent`, candidate `tree`, `paths`
and any open `pull_request` metadata; commit checks receive `handle`, `client` and
`inputs` when present). For later commits, `refresh` and `resolve` on an existing pull
request, the description step keeps the PR-opening `title`, `body` and `inputs` alongside
live `pull_request` metadata; omitting `body` keeps the existing description unchanged. It can then
replace the description after `publish`, `refresh` or `resolve` has moved the head, and
in a repeat that finishes such a write. This replaces edits made on the forge. The title
stays. The backend reads the head again right before it writes, and never writes a text
for an old head. If this write fails or its end is unknown after a confirmed push, the
outcome is `uncertain`. The backend then keeps a note of the missing write, also after a
confirmed push has closed the record of the publication. Any backend can also, in a
repeat, fill in a description that its own interrupted call left empty, if its record
proves the text.

The backend owns the branch, the destination and the check evidence. It never drops
an input that it does not know. It answers `invalid_request` with `invalid_value` for
`inputs` and says so in [`problems`](#problems). If it needs a title or an input that
is missing, it answers `refused` with `requirements_not_met` and names it there.

A program answers, for example:

```json
{"version":1,"outcome":"ok","data":{"handle":"work-1","base":"0123456789abcdef0123456789abcdef01234567","expected_tip":"absent","snapshot":"00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff","commit":"89abcdef0123456789abcdef0123456789abcdef","remote_tip":"89abcdef0123456789abcdef0123456789abcdef","repository":"sample","pull_request":7}}
```

- Only `ok` confirms a publication. `remote_tip` then equals `commit`.
- `repository` and `pull_request` name the pull request. They are present together, or
  both absent if the backend opens none.
- An `uncertain` result can have `commit`, `remote_tip` or both. Its `remote_tip` is
  the commit that the backend saw on the remote branch. That can be another commit, so
  always compare the two. An absent or different tip does not prove that the push
  failed.

#### An unfinished publication

The adapter and the backend never repeat a publication by themselves. The client
decides, after an uncertain or lost reply:

- **Repeat the same request** if nothing in the workspace has changed since.
- **Send empty `paths`** to finish what is committed, also from another connection
  after a [claim](#holder-and-lease). Take the other values from a new preview, and
  leave out `title`, `body` and `inputs`: the backend uses those of its record. No new
  commit is made.

If the remote branch already has the commit, `commit` and `remote_tip` of the result
are its current tip, which can equal `expected_tip`.

The commit itself changes the snapshot. The backend therefore accepts an old
`snapshot` if the workspace has no changes and its current commit is the recorded one.
With paths, the request must also equal the recorded one. In every other case the
snapshot must be current, or the answer is `stale_revision`. The same holds for
`expected_tip`, unless the remote branch already has the commit. A repeat can therefore
never publish a later edit.

The backend records the request and the expected tip before the first effect. It
records the commit before the push, or proves afterwards from the record, including the
content, that the commit in the workspace is the recorded one. If no write is running,
it compares this record with the workspace and the remote before each claim and preview,
and before a write that needs the result. A `hold` or `release_hold` does not compare and
is refused while the record is open:

| Evidence | Meaning |
| --- | --- |
| No commit was made, or the workspace is back at the commit before it and the remote branch does not have it. | The record is closed, and that of an unfinished publication below it applies again. Start again with a preview. |
| The remote branch contains the commit, also below newer ones. | The push is confirmed and the record is closed. Empty `paths` open a missing pull request unless a matching pull request for the branch or recorded commit is already closed or merged (`pull_request_closed`), or the commit is already in the target branch (`requirements_not_met`). |
| The commit is only in the workspace, also below newer ones. | It stays `unresolved`, but `publish` finishes it with a repeat or with empty `paths`. [`retire`](#retire) with `discard` is accepted too, and [`refresh`](#refresh-and-resolve) unless the backend wants the publication finished first. A backend can also accept a new change on top of the commit. If it does not, it refuses that with `requirements_not_met` and says in [`problems`](#problems) what to do first. |
| The remote cannot be read. | It stays `unresolved`, and writes are refused. Try again later. |
| The remote can be read, but the workspace's commit does not contain the recorded one, or the backend cannot prove which commit that is. | It stays `unresolved`, and writes are refused, except [`retire`](#retire) with `discard`. `preview` is accepted and returns the snapshot for it. |

Before `publish` pushes or opens a pull request, the backend reads the matching ones,
closed ones too. If one with the recorded commit as its head is closed or merged, it
closes the record, writes nothing and refuses with `pull_request_closed` for `handle`.

A backend can refuse a new change with `pull_request_closed` for `handle`, before it
writes anything, if no matching pull request is open but one is closed or merged. A new
pull request would have the old commits again.

A backend can answer `refused` with `requirements_not_met` for a push that the forge
refused, also after it has made the commit. It does this only with proof that this push
changed nothing: the forge refused before anything was sent, or it refused the branch and
the branch has not changed. The publication is then unfinished, and `problems` says what
to check. A push without a confirmed end and without this proof stays `uncertain`.

If no time is left for the push after the commit, the answer is `refused` with
`backend_unavailable`: nothing was sent. A problem names the step that used the time. The
publication is unfinished.

Without a record, empty `paths` can only confirm a pull request that already exists. A
backend can also refuse that. In every other case, and for that refusal, the answer is
`requirements_not_met`. The built-in backend always refuses.

Run `go test -race ./internal/backend ./internal/publish`. The
[built-in backend](../internal/backend/publish.go) publishes to a local bare remote and
a fake forge. The tests drop replies after the commit, the push, the pull request and
the description, and end a call during the push. They show that each publication has at
most one effect of each kind.

### Forge writes

The rules in this section do not apply to `publish`, which records its steps and has
[its own](#an-unfinished-publication). They apply to every operation that makes one
write to the forge, such as `hold` and `release_hold`:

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
| `release_hold` | The hold is gone, even if a later `hold` confirmed it. The pull request can then be merged, and that cannot be undone. | Prevent this: repeat `release_hold` before a new [`hold`](#holds). This makes it less likely, but does not exclude it. |

### Holds

A hold keeps a pull request out of the merge queue. [Hold and release](../internal/contract/hold.go)
version 1 place and remove one:

```json
{"handle":"work-1","head":"0123456789abcdef0123456789abcdef01234567","reason":"Wait for the release."}
{"handle":"work-1","head":"0123456789abcdef0123456789abcdef01234567","hold":3}
```

The first line is for `hold`, the second for `release_hold`. The backend checks the
conditions below. Both are requests: they never approve or merge anything and never
change permissions. Both results have `handle`, `head`, `repository`,
`pull_request` and `hold`, the ID of the hold.

`reason` is optional and only for `hold`. It says why the pull request is held, for the
people who read it. It is one line of 1 to 500 characters without control characters and
without white space at the ends, like the `title` of a [publication](#publication). The
backend can publish it on the pull request, so do not put secrets or private names in it.
A backend can require it for a new hold: it then refuses with `requirements_not_met` and
names `reason` in [`problems`](#problems). A backend that does not know `reason` ignores
it, as it ignores every unknown field, and answers as without it. `ok` therefore confirms
the hold, not that somebody can read the reason.

`head` is the full ID of the published commit. The backend owns the repository,
branch and target branch. The client cannot name a pull request. After the
[conditions for every write](#workspace-operations), the backend
checks that `head` is the current tip of the branch, and otherwise refuses with
`stale_revision` for `head`. It then looks for pull requests with the same repository,
branch and target branch:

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
  already has one, the backend places nothing, ignores a new `reason` and answers `ok`
  with its ID, also after new commits. If the caller has several, it returns the lowest
  ID.
- **`release_hold`:** the backend removes only the named hold, and only if the
  caller owns it. It checks the owner itself, because a forge can let anyone
  release a hold. `remaining` tells which holds are left on the pull request:

| `remaining` | Meaning | What the client does next |
| --- | --- | --- |
| `none` | No hold is left. | |
| `self` | The caller has another hold, for example from a late write. Others can have one too. | Call `hold` to get its ID, then release it. |
| `other` | Only other owners have a hold. | Leave it to them or ask a maintainer. |

A later version can add values. Never treat an unknown one as `none`.

After an uncertain `release_hold`, repeat it until the result is `ok`, `not_found` for
`hold`, or `pull_request_closed` before you call `hold` again. Otherwise the late
release can remove the hold that `hold` confirmed, and the pull request can be merged.
If the forge has only one shared hold, a late release can also remove the hold of
another principal, and it can arrive even after a repeat that was `ok`.
After `stale_revision`, read the current head and repeat with that one: the hold
belongs to the pull request, not to the commit.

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
{"handle":"work-1","step":"complete","keep":["logo.png"]}
```

The first line is for `refresh`, the second for `resolve`. `step` is `complete` or
`abort`. [`keep`](#conflicts-without-markers) is optional. Both operations have the same
kind of result, for example:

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
| `resolving` | The files hold an unfinished merge with conflicts in `paths`. `head` has not changed. | Edit these files or decide to [keep](#conflicts-without-markers) them, then call `resolve`. |
| `aborted` | Only after `abort`: the workspace is as it was before the merge. | |

`paths` is present only for `conflicted` and `resolving`, and then always. A backend can
leave out files that are already resolved, so for `resolving` the list can be empty. It
never leaves out one that still needs an edit or `keep`. `truncated` is `true` if the list
is not complete, and left out otherwise. Never treat an unknown `state` as `current`.

- **Push:** if the workspace has a remote branch, `refresh` and `complete` also push
  their result to it, never forced. With `ok`, the push is confirmed. A commit that an
  interrupted publication left only in the workspace is pushed with it. The state is
  then `updated`, also if `base` has not moved. Neither operation creates a remote
  branch or a pull request. If the push has no confirmed end, the workspace is
  `unresolved` until a `refresh` or a `publish` confirms it.
- **Moved remote branch:** if the remote branch only has more commits than the
  workspace, for example because the forge merged the target branch into it,
  `refresh` first takes them over.
- **Base:** after `current` or `updated`, `base` is also the base of the workspace.
  Make a new [preview](#preview) before you publish.
- **During a resolution,** the workspace is `unresolved`, and every write except
  `claim`, `refresh` and `resolve` is refused. `refresh` then returns the held merge.
  If the target branch has moved, it first moves the merge to the new tip, or it refuses
  as described below. It never returns the merge with the old tip, because `complete`
  would refuse that one again.
- **Moved resolution:** a backend that moves the merge keeps the resolution of a file
  only if all three inputs of its merge are unchanged: the common ancestor, the workspace side and the
  target side. If one has changed, the file is in conflict again and in `paths`, also
  if Git could now merge it alone. The client edits it, deletes it or names it in
  [`keep`](#conflicts-without-markers). The backend does not drop the earlier resolution:
  it saves a copy for the operator and never pushes it.
- **`complete`** commits the merge. The client only edits files, or deletes them. It
  does not need to stage or commit anything.
- **`abort`** gives up the edits in the files of the merge.
- **Unfinished publication:** `refresh` can also be accepted while a
  [publication](#publication) is unresolved, if the backend sees that the commit exists
  only in the workspace. The conditions below still apply. A backend that
  opens pull requests can instead refuse `refresh` while the commit of a publication
  exists and its pull request is not confirmed.

After the [conditions for every write](#workspace-operations), the backend checks:

| Condition | Reason |
| --- | --- |
| `resolve`: no merge is held. | `requirements_not_met` |
| `refresh`: the published commit of the workspace is already in the target branch, or its pull request is closed. | `pull_request_closed` for `handle` |
| `refresh`: the workspace has a remote branch and uncommitted changes, and no merge is held. | `local_changes` |
| `refresh`: the workspace and its remote branch both have commits that the other does not have. | `requirements_not_met` |
| `refresh`: the workspace has commits of its own but no remote branch, and the target branch has moved. The backend may refuse this or merge in the workspace. If the target branch has not moved, the state is `current`. | `requirements_not_met`. `problems` says to finish the publication first. |
| `refresh`: the workspace has the commit of a publication, but its pull request is not confirmed. A backend that opens pull requests may refuse this, also if the target branch has not moved. | `requirements_not_met`. `problems` says to finish the publication first. |
| `refresh`: a closed publication record's commit is no longer on the remote branch. | `requirements_not_met` |
| `refresh`: a merge is held, the target branch has moved, and the backend cannot move the merge to the new tip. Abort, then refresh again. | `requirements_not_met` |
| `resolve`, or a `refresh` that moves the held merge: a file outside the merge has changed. | `local_changes` |
| `complete`: a conflict is not resolved, or `keep` names a file that is not in conflict or still has markers. | `requirements_not_met`. `problems` names the file. |
| `complete`: the target branch has moved, and it was not [rewritten](#one-reason-for-one-problem). | `stale_revision`. Call `refresh`. |

A refused request changes nothing. In three cases, a repeat alone does not help:

- **`local_changes` from `refresh`:** if the remote branch has not moved, publish the
  changes first. Otherwise `publish` is refused too. Then save the changes as a patch
  outside the workspace, restore the files, refresh, apply the patch, preview and
  publish. An ignored or untracked file that is [in the way](#files-in-the-way) needs
  another step.
- **Commits that have no remote branch, or a publication whose pull request is not
  confirmed:** finish the publication with [empty `paths`](#an-unfinished-publication),
  then refresh. A backend that refuses the refresh must accept this, although the target
  branch has moved. If the commits are not from a publication, or both sides have commits
  that the other does not have, continue as in the next case.
- **Both sides have commits:** prepare a new workspace, copy the changes into it, and
  [retire](#retire) the old one. If the old one has an open pull request, first ask a
  maintainer to close it.

#### Files in the way

An ignored file can be the only copy of local data, and Git can overwrite it without a
message. So a merge, fast-forward, checkout or `abort` that would overwrite or remove an
ignored or untracked file changes nothing: `refused`, `local_changes`, and a problem
names the file. The same holds for a file where the merge needs a directory, or the
opposite. There is one exception: if `refresh` answers `conflicted` for local changes in
this workspace, it does so for such a file too, with the file in `paths`. Move or delete
the file, then repeat. A held merge stays held after a refusal.

Git does not lock the files. If another program creates or edits a file between the check
and the write, that content can still be lost. A move of files that is interrupted can
leave some of the new files in the workspace. A repeat then refuses them as untracked:
move them away first.

#### Conflicts without markers

A text conflict leaves conflict markers in the file. It is resolved when no marker is
left. Other conflicts leave none, for example if one side has deleted the file, if it is
a binary file or if its type has changed. Then an unchanged file can mean that the client
wants it like this, or that nobody has looked at it. The client must therefore edit or
delete the file, or name it in `keep`:

- `keep` is a list of files in conflict that are right as they are now in the workspace,
  or right to be absent. The [rules for paths](#preview) apply, and no path is there
  twice. An empty list means the same as no list.
- `keep` is only for `complete`. With `abort`, a path in it is `invalid_request` with
  `invalid_value` for `keep`.
- If such a file is unchanged and not in `keep`, the backend refuses `complete`.
  `problems` then names the file and says to edit it or to send it in `keep`.
- A file that the client has edited can also be in `keep`, but it does not have to be.
- A backend can be unable to publish the name of a file in conflict, for example
  `f~HEAD`. Git writes such a file when the type of a file has changed on one side. The
  backend then refuses `complete` with `requirements_not_met`, also if the file is in
  `keep`, and `problems` names it. The client deletes this file. If it needs the content,
  it first copies it into another file in conflict, or saves it outside the workspace and
  publishes it after the merge.
- A refused `complete` does not record `keep`. After a `refresh`, look at the files again
  and send the list again.

#### After a lost reply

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

A squash gives the target branch a new commit, so the commits of the work never become
its ancestors. In this section, work up to a commit is *in the target branch* (it has
landed) if after a fresh fetch one of these is true:

- The commit is an ancestor of the target tip. A later revert does not matter: the
  commit stays in the history.
- The work changed at least one path, and the target tip has the same result as the
  commit for every changed path: content, mode, link target or deletion. A changed path
  differs between the commit and its merge base with the target tip. This covers a
  squash. A change that was reverted, landed only in part or followed by another edit of
  the same path is not proven. Without a changed path there is no proof either: the
  earlier commits can hold work that the last one took back. The built-in backend looks
  for this at each path: if a commit of the work changed one and a later commit put it
  back, there is no proof. An earlier version of a path that landed needs none.

The state of a pull request, a tag, another ref or similar content proves nothing. A
failed fetch, a missing object or an unclear history means that the work has not landed.

The proof matters in two separate places:

- **Removing a workspace:** a commit of the workspace is safe to remove if it has landed
  or exists somewhere else, for example on the remote branch. Otherwise it exists only in
  the workspace.
- **Deleting the remote branch:** the proof must hold for the exact tip that the server
  has, which can be newer than the workspace. That the pull request is merged, or that
  the workspace can be removed, is not enough. A squashed branch can then be deleted,
  although its single commits are not in the target branch.

`kept` names the work of this workspace that still exists and is not in the target
branch, for example its remote branch. It is always present, also when empty. Each
entry appears once:

| `kind` | `name` |
| --- | --- |
| `branch` | A Git branch, or the full name of another ref, that contains the commits or some of them |
| `commit` | The full ID of a commit that can still be fetched, for example from a closed pull request, or that is in an `archive` of the same list |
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

This `busy` is what a check saw at one moment, not a lock. A backend may not see the
programs of other users or containers.

- **Without `discard`,** no work is lost. Without an entry in `kept`, the backend
  deletes only what is in the target branch, and ignored files that can be created
  again according to its own configuration, such as build output.
- **With `discard`,** the backend can delete the work in the snapshot for good.
  Whatever it keeps is in `kept`. If the recorded commit of a
  [publication](#an-unfinished-publication) is neither in the snapshot nor on the remote
  branch, the client has not seen it. If the backend knows that commit and it still
  exists, the backend keeps it and names it in `kept`.
- For this use, the snapshot must also change with the current commit of the
  workspace and the tip of its remote branch, and a preview must also work without
  changes.
- `retire` never closes a pull request, also not by deleting a branch that one uses.
- `retire` never deletes a remote branch whose tip is not in the target branch as
  defined above, also with `discard`. It may delete one whose tip is, and `kept` does not
  name that one. The backend deletes it last and only at the tip that it has checked. An earlier deletion would change the snapshot,
  and a repeat with `discard` would be refused. A repeat proves this again.
  If the branch has moved since, or its tip is no longer proven, it stays and `kept` names it.
- Without `discard`, it is also accepted while a publication or the push of a `refresh`
  is unresolved, if the recorded commit is on the remote branch or has landed in the
  target branch: it is then not only in the workspace.
- A backend that cannot discard yet says so [as above](#one-reason-for-one-problem). It
  checks this before the conditions of this table.
- With `discard`, it is also accepted while a [publication](#an-unfinished-publication)
  or the push of a `refresh` is unresolved, if the backend can read the remote. A held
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
