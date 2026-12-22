# Command line

[Build the executable](../README.md#build) first. `version`, `doctor` and `read`
write JSON to stdout and diagnostics to stderr.

| Command | Result |
| --- | --- |
| `pr-guard version` | Reports the program and read contract versions. |
| `pr-guard doctor` | Checks the local synthetic backend by reading `status` for PR 1. Starts no listener. |
| `pr-guard read [--version N] NAME` | Runs one [read operation](contract.md#read-operations). |
| `pr-guard mcp` | Serves one [MCP client](../README.md#connect-an-mcp-client) over stdio. |

`version` prints:

```json
{"contract_version":1,"name":"pr-guard","version":"dev"}
```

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
invalid or refused, it can have a [`reason` and a `field`](contract.md#reasons):

```sh
printf '%s\n' '{"pull_request":2}' | ./pr-guard read status
```

```json
{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}
```

The diagnostic on stderr names only the outcome.

## Exit codes

Check the process exit code before using the output.

| Exit | Meaning |
| --- | --- |
| 0 | Success |
| 1 | `mcp` only: the session failed |
| 2 | Invalid command, arguments or version |
| 3 | Refused by the backend or no backend available |
| 4 | Uncertain outcome or I/O failure |
| 130 | Canceled read, including Ctrl+C during a wait |
