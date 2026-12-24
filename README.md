# pr-guard

[![CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/mikomiel/pr-guard)](LICENSE)

A Go adapter for connecting MCP clients to pull request workflows without giving them a shell.

An agent can ask about workspaces, pull request state, required checks and CI
results. It sends typed arguments and gets structured results.

## Status

**Preview.**

- **Works today:** six read-only operations, over MCP stdio or the command line.
- **Synthetic by default:** every answer describes one built-in example pull
  request. pr-guard itself does not read your repository, contact a forge or
  decide whether to merge.
- **Your own backend:** pr-guard can get its answers from
  [a program that you write](https://github.com/mikomiel/pr-guard/blob/main/docs/contract.md#backend-programs).
  Only an example is included.
- **Workspaces:** with your own backend, an MCP client can also
  [work with workspaces](https://github.com/mikomiel/pr-guard/blob/main/docs/contract.md#workspace-operations):
  create, claim, preview, publish, refresh and retire them, resolve conflicts,
  and hold their pull requests.
- **Writes:** most of these workspace tools change something, and your backend
  decides whether a request is allowed. pr-guard never repeats a write. If a result is
  uncertain, it says what to do next, and the client decides.

## Install

Download the archive for your system from the
[latest release](https://github.com/mikomiel/pr-guard/releases/latest), check it
and run the program. The names end in `linux_amd64`, `linux_arm64`, `darwin_amd64`
or `darwin_arm64` (macOS). For example, on Linux with an x86-64 processor:

```sh
gh release download --repo mikomiel/pr-guard --pattern '*_linux_amd64.tar.gz'
gh attestation verify pr-guard_*_linux_amd64.tar.gz --repo mikomiel/pr-guard \
  --signer-workflow mikomiel/pr-guard/.github/workflows/release.yml
tar -xzf pr-guard_*_linux_amd64.tar.gz
./pr-guard_*_linux_amd64/pr-guard version
```

The macOS programs are not notarized by Apple, so macOS can block a copy that you
download with a browser. Use `gh` as above.

With Go 1.27.5 or later, one command is enough on every platform:

```sh
go install github.com/mikomiel/pr-guard/cmd/pr-guard@latest
```

## Build

With Git and Go 1.27.5:

```sh
git clone https://github.com/mikomiel/pr-guard.git
cd pr-guard
go build -o pr-guard ./cmd/pr-guard
```

## Make one call

No access token or configuration is needed.

```sh
printf '%s\n' '{"pull_request":1}' | ./pr-guard read status
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":true,"repository":"example","pull_request":1,"head":"0123456789abcdef0123456789abcdef01234567","conclusion":"success"}}
```

## Connect an MCP client

Copy the example for your client. Replace `/usr/local/bin/pr-guard` with the
absolute path of your executable.

| Client | Example | Destination |
| --- | --- | --- |
| Claude Code | [claude-code.mcp.json](https://github.com/mikomiel/pr-guard/blob/main/examples/claude-code.mcp.json) | `.mcp.json` in your project root. Approve the server when asked. |
| Codex | [codex.config.toml](https://github.com/mikomiel/pr-guard/blob/main/examples/codex.config.toml) | `~/.codex/config.toml`, or `.codex/config.toml` in a trusted project |

If the destination file exists, add the `pr-guard` entry and keep the rest.
For another stdio client, launch the executable with the single argument `mcp`.
It waits for protocol messages, not shell input. Start one process per client.

Restart the client and ask it to call the pr-guard `status` tool with
`{"pull_request":1}`. The structured result is the `data` object shown above.

## Try a backend program

On Linux or macOS, build the
[example backend](https://github.com/mikomiel/pr-guard/blob/main/examples/backend/main.go)
in a source checkout, as under [Build](#build):

```sh
go build -o example-backend ./examples/backend
```

Then give the server its absolute path in your client configuration:

```json
"args": ["mcp", "--backend", "/absolute/path/to/example-backend"]
```

In the Codex file, write `args = ["mcp", "--backend", "/absolute/path/to/example-backend"]`.
The client now also gets the workspace tools. The example answers from fixed data
for the repository `sample` and its pull request 7, and it changes nothing.

To see the built programs work together, run this on Linux or macOS:

```sh
go test -count=1 -run TestBuiltWorkflow -v ./cmd/pr-guard
```

It first compares the six reads over MCP with the same reads on the command line.
Only the holder in `lanes` differs, because a command line call has no session. Then
it runs `prepare`, `preview`, a `publish` whose reply is lost and its repeat, `claim`
from a new connection, a `refresh` with a conflict, `resolve`, `hold` and `retire`.
The example keeps no state, so the test shows which requests reach the backend and
what the client gets, not the effect of a write. The conflict and the hold are on
fixed workspaces, not on the published one. The test has no check that gets fixed
and no rerun.

## Compatibility

| What | Supported | Tested by CI |
| --- | --- | --- |
| Go, to build | 1.27.5 or later | 1.27.5 |
| Read contract version | 1 | 1 |
| MCP revisions | `2024-11-05`, `2025-03-26`, `2025-06-18`, `2025-11-25`, `2026-07-28` | Connections with `2025-06-18` and `2026-07-28` only |
| Linux, amd64 | Release archive, backend program | Tests with the race detector; the program from the archive starts |
| Linux, arm64 | Release archive, backend program | Build only |
| macOS, amd64 | Release archive, backend program | Tests with the race detector, except Linux-only ones; the program from the archive starts (release pull requests and build changes) |
| macOS, arm64 | Release archive, backend program | The program from the archive starts (release pull requests and build changes) |
| Windows, amd64 | `go install` or your own build; no backend program | Build only |
| MCP client applications | Examples for Claude Code and Codex | None. Tests use the Go SDK client or send protocol messages |

### Race-test results

CI runs `go test -race ./...` with Go 1.27.5 in two places:

- job `checks` of
  [CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml?query=branch%3Amain),
  on `ubuntu-24.04`, for every pull request, and for a push to `main` that is not
  an automatic merge;
- job `macos` of
  [Extended checks](https://github.com/mikomiel/pr-guard/actions/workflows/extended-checks.yml?query=branch%3Amain),
  on `macos-15-intel`, when Go files, modules, fuzz inputs or that workflow change.

An automatic merge starts no run on `main`. Its results are on its pull request.
The release workflow runs no tests. A release commit changes no Go code, so for
macOS use the last commit before it that changed Go code, or that commit's pull
request if the commit has no run. The race detector does not check the programs
that `TestConformance` and `TestBuiltWorkflow` build.

Recorded for revision `2c0739faf646cf98a671235c7a23df08d1d01a93` (2026-12-24),
which does not have `TestBuiltWorkflow` yet:

| Platform | Result of the step with the race tests |
| --- | --- |
| `ubuntu-24.04` | [success](https://github.com/mikomiel/pr-guard/actions/runs/51678612358/job/159748281505) |
| `macos-15-intel` | [success](https://github.com/mikomiel/pr-guard/actions/runs/51678611885/job/159748280354) |

## Verify a release

The inputs of a release build are the tagged commit, the Go version, the modules in
`go.mod` with their checksums in `go.sum`, and the flags in
[scripts/build_release.sh](https://github.com/mikomiel/pr-guard/blob/main/scripts/build_release.sh).
Replace `X.Y.Z` with the release, and check the checksums and the provenance:

```sh
gh release download vX.Y.Z --repo mikomiel/pr-guard
sha256sum --check --ignore-missing SHA256SUMS    # macOS: shasum -a 256 in place of sha256sum
gh attestation verify pr-guard_X.Y.Z_linux_amd64.tar.gz --repo mikomiel/pr-guard \
  --signer-workflow mikomiel/pr-guard/.github/workflows/release.yml \
  --source-ref refs/tags/vX.Y.Z
tar -xzf pr-guard_X.Y.Z_linux_amd64.tar.gz
go version -m pr-guard_X.Y.Z_linux_amd64/pr-guard
git ls-remote https://github.com/mikomiel/pr-guard refs/tags/vX.Y.Z
```

`go version -m` shows the Go version in its first line, the release in the `mod`
line and each module with its checksum in a `dep` line. In the `build` lines,
`GOOS` and `GOARCH` are the platform, `vcs.revision` must be the commit that
`git ls-remote` prints, and `vcs.modified` must be `false`.

To rebuild, use Linux with GNU tar, the Go version that the program shows and
default Go settings:

```sh
git clone https://github.com/mikomiel/pr-guard.git pr-guard-source
cd pr-guard-source
git checkout vX.Y.Z
go mod download
go mod verify
bash scripts/build_release.sh X.Y.Z ../rebuilt
cd ../rebuilt
sha256sum pr-guard_*.tar.gz
```

Compare the lines with `SHA256SUMS`. The script says that the same clean checkout,
tag and Go version give the same bytes. No CI job compares a rebuild with a
published release. The archive bytes can also depend on your `tar` and `gzip`. If
only the archives differ, compare the programs inside them.

## Learn more

- [Contract](https://github.com/mikomiel/pr-guard/blob/main/docs/contract.md):
  operations, arguments, outcomes, protocol revisions and workspace contracts.
- [Command line](https://github.com/mikomiel/pr-guard/blob/main/docs/cli.md): commands, input and exit codes.
- [Synthetic benchmark](https://github.com/mikomiel/pr-guard/blob/main/docs/benchmarks.md):
  measure startup, memory and warm calls on Linux, with no repository or hosted service.
- [Contributing](https://github.com/mikomiel/pr-guard/blob/main/CONTRIBUTING.md): local checks and review.
- [Security](https://github.com/mikomiel/pr-guard/blob/main/SECURITY.md): private reporting.

[merge-guard](https://github.com/mikomiel/merge-guard) checks reviews
for this repository but is not a runtime dependency.

## License

Copyright 2026 Mikołaj Mielczarek. [Apache-2.0](LICENSE).
