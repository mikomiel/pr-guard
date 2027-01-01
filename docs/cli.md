# Command line

[Install](../README.md#install) or [build](../README.md#build) the executable first.
All commands except `help`, `skill`, `mcp`, `run`, and `check-update --text` (which writes
text on success and `{"outcome":...}` JSON on failure) write JSON to stdout. Diagnostics
go to stderr.

| Command | Result |
| --- | --- |
| `pr-guard help` | Prints usage as text. `--help` and `-h` do the same, also after another command (including `config check` and `config init`). |
| `pr-guard version` | Reports the program and read contract versions. `--version` does the same. |
| `pr-guard skill` | Prints the embedded `pr-guard` skill as Markdown. |
| `pr-guard install-skill --target NAME [--dir DIR] [--force]` | Installs the skill for `claude`, `codex`, `opencode`, `cursor`, or `pi` (JSON). |
| `pr-guard check-update [--text]` | Checks GitHub Releases for a newer version (JSON; `--text` prints text on success and JSON on failure). See [Upgrading](upgrading.md). |
| `pr-guard update [--check] [--version X.Y.Z]` | Updates a standalone install after `SHA256SUMS` and `gh attestation verify` (JSON). Refuses detected package-manager, plugin, and container installs (see [Upgrading](upgrading.md#container-detection-caveat) for `go install` and markerless container caveats). |
| `pr-guard doctor [--probe]` | [Checks the MCP server and the backend](#doctor). `--probe` requires `--config FILE` and sends read-only requests to the configured forge. |
| `pr-guard tools` | Lists the available tools with their schemas, as the MCP server publishes them. |
| `pr-guard read [--version N] NAME` | Runs one [read operation](contract.md#read-operations) with JSON arguments from stdin. |
| `pr-guard mcp` | Serves one [MCP client](clients.md) over stdio. |
| `pr-guard config init --out FILE (--forge forgejo --url URL \| --forge github [--url URL] \| --forge gitlab --url URL) --alias NAME --repo OWNER/NAME [--token-file FILE] [--state-dir DIR] [--workspace-dir DIR] [--principal NAME]` | Writes a starter [configuration file](configuration.md#configuration-file) with mode `0600` without overwriting an existing file (JSON). `--url` is required for `forgejo` and `gitlab`, and defaults to `https://github.com` for `github`. Omitting `--token-file` writes the placeholder `/path/to/forge-token`, which fails `config check` until replaced with a real `0600` token file. |
| `pr-guard config check --config FILE` | [Checks the configuration file](configuration.md#check-the-file) and reads configured tokens (JSON). |
| `pr-guard cleanup --config FILE [--unstarted-max-age-seconds SECONDS]` | [Removes workspaces whose work has landed](workspaces.md#clean-up-landed-workspaces) (JSON). |
| `pr-guard run --config FILE HANDLE PROGRAM [ARG...]` | [Runs a program while it holds the lock of a workspace](workspaces.md#run-a-program-in-a-workspace). Exits with the program's exit code. |
| `pr-guard backend --config FILE` | Answers one request as the [built-in backend](#built-in-backend). pr-guard starts it itself. |

`mcp`, `read`, `doctor`, and `tools` also accept [`--backend PATH`](#backend) or
[`--config FILE`](#built-in-backend), not both.

`version` prints:

```json
{"contract_version":1,"name":"pr-guard","version":"X.Y.Z"}
```

`X.Y.Z` stands for the version of your program, for example of a release. A build
from a checkout reports the version that Go derives from Git, or `dev` without one.

See also: [Configuration](configuration.md), [Workspaces](workspaces.md),
[Clients](clients.md), [Agent setup](agent-setup.md), and [Upgrading](upgrading.md).

## Backend

By default, a synthetic example answers every read. To use your own
[backend program](contract.md#backend-programs), put `--backend` and its path
after the command:

```sh
printf '%s\n' '{}' | ./pr-guard read --backend /usr/local/bin/my-backend lanes
```

This option is supported on Linux and macOS. The path must be absolute and lead
to a regular file. Otherwise the command fails before it reads any input, saying
whether the path is not absolute, cannot be found or read, or is not a regular
file (without repeating the path). No environment variable or request can set the
path. Anyone who can edit the configuration of your MCP client can change it, so
protect that file from the clients that use it.

With `--backend` or `--config`, `mcp`, `read`, `doctor`, and `tools` also accept
`--max-programs N` (2 to 128, default 16) and `--max-waits N` (1 to 127, default 8,
strictly less than `max_programs`) once each, as two arguments. With `--config`,
these flags override `max_programs` and `max_waits` from the configuration file.

If a request to the program fails, the adapter writes
[one line with the cause](contract.md#backend-programs) to stderr. With `mcp`,
look where your MCP client keeps the stderr of its servers.

With a program, `mcp` also offers the [workspace tools](contract.md#workspace-operations)
`prepare`, `claim`, `preview`, `publish`, `hold`, `release_hold`, `refresh`, `resolve`,
and `retire`. All except `preview` change something, so choose the program with care.
`tools --backend` lists them without starting the program. All of them appear, also if
the program supports only reads. Such a program refuses them with `backend_unavailable`.

The program does not get your environment: `HOME` and tokens are missing, so a tool such
as `gh` is not logged in. Set what it needs in a
[wrapper script](contract.md#backend-programs). If a read is `refused` or `uncertain`
and you do not know why, run the program by hand in a similar environment:

```sh
(cd / && printf '%s\n' '{"version":1,"operation":"status","arguments":{"pull_request":7}}' |
  env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/my-backend)
```

## Built-in backend

`--config FILE` selects the built-in backend. **It is experimental.** It reads Forgejo
17 or later, [github.com](configuration.md#github), or [GitLab](configuration.md#gitlab), as its
[configuration file](configuration.md#configuration-file) says. For Forgejo, GitHub, and GitLab repositories
it also creates, lists, claims, previews, refreshes, resolves, holds, and retires
[workspaces](workspaces.md#workspaces) and [publishes](workspaces.md#publish) from them.
GitHub Enterprise Server is not supported. The plan is in
[#106](https://github.com/mikomiel/pr-guard/issues/106). To set it up, follow the
[quick start](quick-start.md) or [agent setup](agent-setup.md).

```sh
printf '%s\n' '{}' | ./pr-guard read --config /etc/pr-guard/config.toml lanes
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["sample"],"lanes":[]}}
```

| Operation | Answer of the built-in backend |
| --- | --- |
| `lanes` | The configured aliases (or only the requested one) and the [workspaces](workspaces.md#workspaces). Supports optional `holder` and `compact`. Contacts no forge. |
| `workflow_status` | `state` (`open`, `closed` or `merged`), `draft`, [`findings`](workspaces.md#review-findings), [`next_step`](workspaces.md#next-step), and `next_step_reason` when `next_step` is absent on an open pull request. |
| `publish_requirements` | The [`required_checks`](configuration.md#configuration-file) of the repository. The list can be empty. |
| `status` | The result of the [required checks](workspaces.md#required-checks). |
| `ci_status` | Current result of each check of the head, and `pending` for a required name without one. Supports optional `compact` and `include_excerpts`. On Forgejo Actions and GitHub Actions, also [`run`, `attempt`, and `excerpt`](workspaces.md#runs-and-log-excerpts); on GitLab, commit statuses only (no CI job `run`, `attempt`, or log `excerpt`). |
| `wait_event` | [`ci_completed`](workspaces.md#waiting) on Forgejo, [`settled`](workspaces.md#waiting) on Forgejo, GitHub, and GitLab, or `timeout`. |

Every other operation, except [`prepare`, `claim`, `preview`](workspaces.md#workspaces),
[`publish`](workspaces.md#publish), [`refresh`](workspaces.md#refresh),
[`resolve`](workspaces.md#resolve), [`hold` and `release_hold`](workspaces.md#holds),
and [`retire`](workspaces.md#retire), is `refused` with `backend_unavailable` and has
no effect.

```sh
printf '%s\n' '{"pull_request":7}' | ./pr-guard read --config /etc/pr-guard/config.toml workflow_status
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"0123456789abcdef0123456789abcdef01234567","state":"open","draft":false}}
```

Each request except [`wait_event`](workspaces.md#waiting) reads the pull request once
and answers about that `head`, which can change right after. A `ci_status` reply over
1 MiB, which takes thousands of checks, ends as `uncertain`. A pull request that the
forge closed after its content landed in another way is `closed`, not `merged`.

The reads of a pull request and `prepare` need [`[forge]`](configuration.md#forge),
and each such request reads the token:

| Refusal | When |
| --- | --- |
| `not_found`, field `repository` | No entry has the alias. |
| `invalid_request` with `missing_field`, field `repository` | The request names no repository, and the file does not have exactly one. `prepare` always needs the name. |
| `not_found`, field `pull_request` | The forge finds no pull request with this number, or the number is an issue. A forge also answers so for a repository that the token cannot see. |
| `backend_unavailable` | No `[forge]`, no token, a rejected token or a missing permission, a rate limit, a renamed repository on GitHub, a forge that cannot be reached, an answer that is not valid, or more than 4 minutes for a read. No request is sent again after a rate limit, also not by a [wait](workspaces.md#waiting). |

This option is supported on Linux and macOS. `FILE` must be the absolute path of a
regular file, otherwise the command fails before it reads any input. Each backend
process reads the file again. If it cannot use the file, every operation is `refused`
with `backend_unavailable`. Only the operator sets the option, in the command or in
the configuration of the MCP client.

For each request, pr-guard starts its own executable as
`pr-guard backend --config FILE`. The new process is a
[backend program](contract.md#backend-programs): the same time limits, size limits,
and process group stop apply. Unlike external `--backend` programs, the built-in
backend forwards validated `GOMEMLIMIT` to `pr-guard backend` and validated
`SSL_CERT_FILE`, `SSL_CERT_DIR`, `GIT_SSL_CAINFO`, and `GIT_SSL_CAPATH` to
`pr-guard backend` and Git network commands, while keeping proxies and all other
ambient environment variables stripped. If you replace the executable file at the
same path, the next request starts the new one. Restart the MCP server after an
upgrade that moves the executable or points a symlink to another file. You do not need
to run `backend` yourself. It is listed here because you can see it among the
processes, and you can try it with one request on stdin.

With `--config`, `mcp` gates workspace tools based on the configuration file when it
starts (restart `mcp` after changing `secret_scan`, `hold_label`, `max_programs`, or
`max_waits`):

- For Forgejo, GitHub, and GitLab, `prepare`, `claim`, `preview`, and `retire` are offered.
- `publish`, `refresh`, and `resolve` appear only if at least one repository sets
  [`secret_scan`](configuration.md#checks) (including `"off"`).
- `hold` and `release_hold` appear only when
  [`forge.hold_label`](configuration.md#forge) is configured.

`doctor` reports `backend` as `program`. Its `ok` shows that the backend process
answers, not that a forge works (use `doctor --probe --config FILE` to probe the
configured forge).

### Known limits

- Linux and macOS only for `--config`; Windows has no backend program (`pr-guard update`
  also refuses Windows and non-`amd64`/`arm64` targets, see [Upgrading](upgrading.md)).
- GitHub Enterprise Server is not supported (tracked in
  [#106](https://github.com/mikomiel/pr-guard/issues/106)).
- On `github.com` and GitLab, `wait_event` supports only `"until":"settled"` ([waiting](workspaces.md#waiting)).
- On GitLab, `ci_status` reads commit statuses only (no CI job log excerpts), and Enterprise/Premium `requested_changes` merge blocking was not measured against a live instance.
- `pr-guard` reports observations only: it never merges, approves, queues, deploys, tags,
  or reruns CI ([trust boundaries](design/built-in-backend-trust.md)).

Detailed guides:

- [Workspaces](workspaces.md): `prepare`, `claim`, `preview`, `publish`, `refresh`,
  `resolve`, `holds`, `retire`, `cleanup`, `run`, waiting, review findings, `next_step`,
  required checks, runs/excerpts, and GitHub results.
- [Configuration](configuration.md): TOML keys, `[forge]`, GitHub and GitLab tokens, `[[checks]]`,
  Gitleaks scanning, text command, `config check`, and `state_dir`.

## Doctor

`doctor` lists the tools of the MCP server over an in-memory connection and reads
`status` for PR 1 from the backend. The output is one line of JSON, wrapped here:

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

If a check fails, `checks` shows its outcome, `data` is omitted and the exit code is
not 0. A refused backend read also has a [`reason`](contract.md#reasons). `backend` is
`none` without a backend and `unknown` if the read does not identify it.

With `--backend` or `--config`, `doctor` reads `lanes` instead, which covers all visible
repositories. `backend` is `program` and there is no `note`. `doctor` copies up to
64 KiB of the program's stderr to its own. The other commands discard it, because it
can contain private data. `doctor` does not check the other reads. If one of them is
`uncertain`, run the [conformance test](contract.md#write-and-check-a-program) to see
why.

Pass `--probe` with `--config FILE` (`pr-guard doctor --probe --config FILE`) to also
send read-only requests to the configured forge and populate `checks.forge_probe` and
`probe`. Without `--probe`, `doctor` sends no forge requests.

## Read input and output

Write one JSON argument object to stdin and close the stream. The limit is 64 KiB
including whitespace. Use `{}` for `lanes`:

```sh
printf '%s\n' '{}' | ./pr-guard read --version 1 lanes
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":true,"repositories":["example"],"lanes":[{"handle":"example","repository":"example","base":"89abcdef0123456789abcdef0123456789abcdef","created_at":"2026-01-01T00:00:00Z","holder":"none","unresolved":false,"pull_request":1,"head":"0123456789abcdef0123456789abcdef01234567"}]}}
```

Omitting `--version` selects contract version 1. Explicit versions are checked as
supplied. A malformed command has no parsed version to report.

`outcome` is one of the [contract outcomes](contract.md#outcomes). The `data` field
matches the MCP structured result. A failed read omits `data`. If it was invalid or
refused, it can have a [`reason`, a `field`](contract.md#reasons) and
[`problems`](contract.md#problems):

```sh
printf '%s\n' '{"pull_request":2}' | ./pr-guard read status
```

```json
{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}
```

The diagnostic on stderr names the outcome or the usage problem (such as a joined
`--flag=value`, a missing option value, a missing operation, an unexpected argument,
an unknown command or operation, or `--version` without an integer value before the
operation is omitted), without repeating user-supplied values. Usage problems point to
`pr-guard help`. Passing a non-integer `--version` together with an operation returns
`{"outcome":"invalid_request","reason":"unsupported_version"}` and prints
`--version must be an integer` on stderr without pointing to `pr-guard help`. A
rejected JSON input likewise omits the `pr-guard help` hint.

## Exit codes

Check the process exit code before using the output.
[`run`](workspaces.md#run-a-program-in-a-workspace) ends with the exit code of its
program instead.

| Exit | Meaning |
| --- | --- |
| 0 | Success |
| 1 | `mcp` only: the session failed |
| 2 | Invalid command, arguments or version |
| 3 | Refused by the backend or no backend available |
| 4 | Uncertain outcome or I/O failure |
| 130 | Canceled command (`read`, `cleanup`, `config check`, `doctor`, `tools`, `check-update`, or `update`), including Ctrl+C, SIGTERM or SIGHUP during a wait |
