# Command line

[Install](../README.md#install) or [build](../README.md#build) the executable first.
`version`, `doctor`, `tools` and `read` write JSON to stdout and diagnostics to stderr.

| Command | Result |
| --- | --- |
| `pr-guard help` | Prints usage as text. `--help` and `-h` do the same, also after another command. |
| `pr-guard version` | Reports the program and read contract versions. |
| `pr-guard doctor` | [Checks the MCP server and the backend](#doctor). Starts no listener. |
| `pr-guard tools` | Lists the available tools with their schemas, as the MCP server publishes them. |
| `pr-guard read [--version N] NAME` | Runs one [read operation](contract.md#read-operations). |
| `pr-guard mcp` | Serves one [MCP client](../README.md#connect-an-mcp-client) over stdio. |
| `pr-guard backend --config FILE` | Answers one request as the [built-in backend](#built-in-backend). pr-guard starts it itself. |

`mcp`, `read`, `doctor` and `tools` also accept [`--backend PATH`](#backend) or
[`--config FILE`](#built-in-backend), not both.

`version` prints:

```json
{"contract_version":1,"name":"pr-guard","version":"X.Y.Z"}
```

`X.Y.Z` stands for the version of your program, for example of a release. A build
from a checkout reports the version that Go derives from Git, or `dev` without one.

## Backend

By default, a synthetic example answers every read. To use your own
[backend program](contract.md#backend-programs), put `--backend` and its path
after the command:

```sh
printf '%s\n' '{}' | ./pr-guard read --backend /usr/local/bin/my-backend lanes
```

This option is supported on Linux and macOS. The path must be absolute and lead
to a regular file. Otherwise the command fails before it reads any input. No
environment variable or request can set the path. Anyone who can edit the
configuration of your MCP client can change it, so protect that file from the
clients that use it.

If a request to the program fails, the adapter writes
[one line with the cause](contract.md#backend-programs) to stderr. With `mcp`,
look where your MCP client keeps the stderr of its servers.

With a program, `mcp` also offers the [workspace tools](contract.md#workspace-operations)
`prepare`, `claim`, `preview`, `publish`, `hold`, `release_hold`, `refresh`, `resolve`
and `retire`. All except `preview` change something, so choose the program with care.
`tools --backend` lists them without starting the program. All of them appear, also if
the program supports only reads. Such a program refuses them with `backend_unavailable`.

The program does not get your environment: `HOME` and tokens are missing, so a tool such
as `gh` is not logged in. Set what it needs in a
[wrapper script](contract.md#backend-programs). If a read is `refused` or `uncertain`
and you do not know why, run the program by hand in a similar environment. You then
see its stderr:

```sh
(cd / && printf '%s\n' '{"version":1,"operation":"status","arguments":{"pull_request":7}}' |
  env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/my-backend)
```

## Built-in backend

`--config FILE` selects the built-in backend. **It is only a skeleton.** It does not
work with Forgejo or any other forge: it has no repository and makes no network
request. A Forgejo backend is planned in
[#106](https://github.com/mikomiel/pr-guard/issues/106).

```sh
printf '%s\n' '{}' | ./pr-guard read --config /etc/pr-guard/config.toml lanes
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":[],"lanes":[]}}
```

A `lanes` request that names a repository is `refused` with `not_found`. Every other
operation is `refused` with `backend_unavailable` and has no effect.

This option is supported on Linux and macOS. `FILE` must be the absolute path of a
regular file, otherwise the command fails before it reads any input. Nothing reads
the content yet. Only the operator sets the option, in the command or in the
configuration of the MCP client.

For each request, pr-guard starts its own executable as
`pr-guard backend --config FILE`. The new process is a
[backend program](contract.md#backend-programs): the same time limits, size limits,
environment and process group stop apply. If you replace the executable file at the
same path, the next request starts the new one. Restart the MCP server after an
upgrade that moves the executable or points a symlink to another file. You do not need
to run `backend` yourself. It is listed here because you can see it among the
processes, and you can try it with one request on stdin.

With `--config`, `mcp` offers only the [workspace tools](contract.md#workspace-operations)
that the built-in backend implements. It implements none yet, so only the read tools
are listed. `doctor` reports `backend` as `program`. Its `ok` shows that the backend
process answers, not that a forge works.

## Doctor

`doctor` lists the tools of the MCP server over an in-memory connection and
reads `status` for PR 1 from the backend. The output is one line of JSON,
wrapped here:

```json
{
  "version": 1,
  "outcome": "ok",
  "data": {"synthetic": true, "repository": "example", "pull_request": 1, "head": "0123456789abcdef0123456789abcdef01234567", "conclusion": "success"},
  "build_version": "X.Y.Z",
  "go_version": "go1.27.5",
  "contract_version": 1,
  "mcp_protocol_versions": ["2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"],
  "backend": "synthetic",
  "note": "The backend is synthetic. Results are example data, not a real repository or forge.",
  "checks": {"backend_read": "ok", "mcp_server": "ok"}
}
```

If a check fails, `checks` shows its outcome, `data` is omitted and the exit
code is not 0. A refused backend read also has a
[`reason`](contract.md#reasons). `backend` is `none` without a backend and
`unknown` if the read does not identify it.

With `--backend`, `doctor` reads `lanes` instead, which covers all visible
repositories. `backend` is `program` and there is no `note`. `doctor` copies up to
64 KiB of the program's stderr to its own. The other commands discard it, because
it can contain private data. `doctor` does not check the other reads. If one of
them is `uncertain`, run the [conformance test](contract.md#write-and-check-a-program)
to see why.

## Read input and output

Write one JSON argument object to stdin and close the stream. The limit is
64 KiB including whitespace. Use `{}` for `lanes`:

```sh
printf '%s\n' '{}' | ./pr-guard read --version 1 lanes
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":true,"repositories":["example"],"lanes":[{"handle":"example","repository":"example","base":"89abcdef0123456789abcdef0123456789abcdef","created_at":"2026-01-01T00:00:00Z","holder":"none","unresolved":false,"pull_request":1,"head":"0123456789abcdef0123456789abcdef01234567"}]}}
```

Omitting `--version` selects contract version 1. Explicit versions are
checked as supplied. A malformed command has no parsed version to report.

`outcome` is one of the [contract outcomes](contract.md#outcomes). The `data`
field matches the MCP structured result. A failed read omits `data`. If it was
invalid or refused, it can have a [`reason`, a `field`](contract.md#reasons) and
[`problems`](contract.md#problems):

```sh
printf '%s\n' '{"pull_request":2}' | ./pr-guard read status
```

```json
{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}
```

The diagnostic on stderr names the outcome. For an unknown command or operation
and for missing or extra arguments, it points to `pr-guard help`. For a rejected
version or JSON input, it does not.

## Exit codes

Check the process exit code before using the output.

| Exit | Meaning |
| --- | --- |
| 0 | Success |
| 1 | `mcp` only: the session failed |
| 2 | Invalid command, arguments or version |
| 3 | Refused by the backend or no backend available |
| 4 | Uncertain outcome or I/O failure |
| 130 | Canceled read, including Ctrl+C, SIGTERM or SIGHUP during a wait |
