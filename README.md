# pr-guard

[![CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/mikomiel/pr-guard)](LICENSE)

A Go adapter for connecting MCP clients to pull request workflows without giving them a shell.

**Preview: synthetic data only.** Use the CLI or connect an MCP client over
stdio to ask about one example pull request. Neither interface reads your
repository, contacts a forge, runs commands or decides whether to merge.

## Install

Download the archive for Linux or macOS from the
[latest release](https://github.com/mikomiel/pr-guard/releases/latest), check it
and run the program:

```sh
gh release download --repo mikomiel/pr-guard --pattern '*_linux_amd64.tar.gz'
gh attestation verify pr-guard_*_linux_amd64.tar.gz --repo mikomiel/pr-guard
tar -xzf pr-guard_*_linux_amd64.tar.gz
./pr-guard_*_linux_amd64/pr-guard version
```

With Go 1.27.5 or later, one command is enough on every platform:

```sh
go install github.com/mikomiel/pr-guard/cmd/pr-guard@latest
```

## Try it

With Git and Go 1.27.5:

```sh
git clone https://github.com/mikomiel/pr-guard.git
cd pr-guard
go build -o pr-guard ./cmd/pr-guard
go test -v ./cmd/pr-guard
```

Look for `PASS: TestStdio`. The test starts the server, lists its tools, sends
invalid requests and then reads the example on the same connection.

The session tests exercise two independent clients. One uses `initialize`
with protocol `2025-06-18`. The other sends `server/discover` with protocol
`2026-07-28` and includes the version, client information and capabilities
in `_meta` on each request. It uses no handshake or ping. Both clients keep
using their cached schemas after a compatible catalog change. Run
`go test -race ./...` to also check cancellation, disconnects and a
synthetic backend replacement after a lost reply.

Configure a stdio MCP client to launch the built executable with the single
argument `mcp`. From the project directory the command is `./pr-guard mcp`.
It waits for protocol messages, not shell input. Start one process per client.
Call `status` with `{"pull_request":1}`. The structured result is:

```json
{"synthetic":true,"pull_request":1,"head":"0123456789abcdef0123456789abcdef01234567","check":"success"}
```

## Command line

After building the executable, try the same read without an MCP client.

```sh
./pr-guard version
./pr-guard doctor
printf '%s\n' '{"pull_request":1}' | ./pr-guard read status
```

`version` reports the program and read contract versions. A build without a
recorded version reports `dev`. `doctor` checks
the local synthetic backend by reading PR 1. It starts no listener. Both
`doctor` and the last command return the same JSON object.

```json
{"version":1,"outcome":"ok","data":{"synthetic":true,"pull_request":1,"head":"0123456789abcdef0123456789abcdef01234567","check":"success"}}
```

Use `pr-guard read [--version N] NAME` with a tool name from the table
below. Write one JSON argument object to stdin and close the stream.
The limit is 64 KiB including whitespace. Use `{}` for `lanes`.
Omitting `--version` selects contract version 1. Explicit versions are
checked as supplied. A malformed command has no parsed version to report.
The `data` field matches the MCP structured result.

These commands write JSON to stdout and diagnostics to stderr. A failed
read omits `data`. Check the process exit code before using the output.

| Exit | Meaning |
| --- | --- |
| 0 | Success |
| 2 | Invalid command, arguments or version |
| 3 | Refused by the backend or no backend available |
| 4 | Uncertain outcome or I/O failure |
| 130 | Canceled read, including Ctrl+C during a wait |

## Read-only tools

All six tools use the same fixed example. No access token or configuration
is needed. Every successful result has `synthetic: true`. Except for `lanes`,
results include `pull_request` and the full `head` shown above. The tools report
observations, not permission to publish or merge.

| Tool | Arguments | Other result fields |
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

Use integer arguments. Missing, mistyped or extra fields, a PR other than 1,
a cursor other than 0 or 1, or a timeout outside 1–30000 return a tool error
(`isError: true`, no structured result). Do not send secrets or execution settings.

## Read contract

The [shared contract](internal/contract/contract.go) accepts version 1. This
version is independent of the MCP protocol date. Existing clients can omit
the tool call `_meta` key `io.github.mikomiel/pr-guard-version`. To specify
a version, send the decimal string `"1"`. An unsupported version, unknown
operation or invalid argument never reaches the backend.

MCP tool results include `io.github.mikomiel/pr-guard-outcome` in `_meta`.
Only `ok` has structured data. `invalid_request` means the input was rejected,
`refused` means the backend declined the read or was unavailable, `canceled`
means it stopped, and `uncertain` means no reliable outcome was established.
The adapter never retries. Transport errors and unknown tools can produce
protocol errors instead of tool results.

## Backend compatibility

Each valid MCP call selects a trusted backend once. Calls already in
progress finish on their original backend. Later calls can use a compatible
replacement or a rollback without reconnecting or refreshing the tool list.
A missing or incompatible target is refused before the backend can act.

The resolver receives a hash of a random value generated for each connection.
This label grants no permissions. The client cannot choose it or select the
backend. The executable always uses the built-in synthetic example. Only
the [upgrade tests](internal/adapter/resolver_test.go) substitute backends
and simulate a mutation. No write operation is exposed.

[merge-guard](https://github.com/mikomiel/merge-guard) checks reviews
for this repository but is not a runtime dependency.

## Workspace preparation (contract only)

The [prepare contract](internal/contract/prepare.go) is not a CLI command or
MCP tool. Version 1 accepts exactly two arguments, for example:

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
and real linked Git worktrees. Only the [test backend](internal/adapter/prepare_test.go)
creates them, under an exclusively controlled temporary directory. It models
substitution between calls, not a hostile process racing filesystem access.

## Workspace preview (contract only)

[Preview](internal/contract/preview.go) version 1 takes only `{"handle":"work-1"}`.
It is separate from the example PR's `publish_requirements` read. Neither the
CLI nor the MCP server exposes workspace operations.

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

## Workspace publication (contract only)

[Publish](internal/contract/publish.go) version 1 takes a workspace `handle`,
full commit IDs `base` and `expected_tip`, the preview `snapshot` and an exact
list of intended `paths` (both names for a rename). The backend owns the
branch, destination and check evidence. No CLI command or MCP tool publishes.

Run `go test -race ./internal/... -run TestPublish`. The test backend owns a
temporary worktree and a local bare remote. It accepts one fully staged change
from a detached HEAD onto a branch already at the prepared base. It rechecks
ownership, revisions, scope, snapshot and simulated checks before writing.

Only `ok` confirms a matching local `commit` and `remote_tip`. An `uncertain`
result can include the observed commit and, if verified, the remote tip.
An absent tip does not prove a push failed. Reconcile before taking another
action. The contract never retries automatically.

## Performance

Use the [synthetic benchmark](docs/benchmarks.md) to measure startup, memory
and warm calls on Linux. It runs locally with no repository or hosted service.

## Contributing

See [Contributing](CONTRIBUTING.md) for local checks and [Security](SECURITY.md)
for private reporting.

## License

Copyright 2026 Mikołaj Mielczarek. [Apache-2.0](LICENSE).
