# pr-guard

[![CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/mikomiel/pr-guard)](LICENSE)

A Go adapter for connecting MCP clients to pull request workflows without giving them a shell.

**Preview: synthetic data only.** Connect an MCP client over stdio to ask
about a single example pull request. The server does not read your repository,
contact a forge, run commands or decide whether to merge. No release is available.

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

Configure a stdio MCP client to launch the built executable with the single
argument `mcp`. From the project directory the command is `./pr-guard mcp`.
It waits for protocol messages, not shell input. Start one process per client.
Call `status` with `{"pull_request":1}`. The structured result is:

```json
{"synthetic":true,"pull_request":1,"head":"0123456789abcdef0123456789abcdef01234567","check":"success"}
```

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

## Contributing

See [Contributing](CONTRIBUTING.md) for local checks and [Security](SECURITY.md)
for private reporting.

## License

Copyright 2026 Mikołaj Mielczarek. [Apache-2.0](LICENSE).
