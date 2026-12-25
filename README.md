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

## Learn more

- [Contract](https://github.com/mikomiel/pr-guard/blob/main/docs/contract.md):
  operations, arguments, outcomes, protocol revisions and workspace contracts.
- [Command line](https://github.com/mikomiel/pr-guard/blob/main/docs/cli.md): commands, input and exit codes.
- [Releases](https://github.com/mikomiel/pr-guard/blob/main/docs/releases.md):
  what is supported, where race-test results come from and how to verify a release.
- [Synthetic benchmark](https://github.com/mikomiel/pr-guard/blob/main/docs/benchmarks.md):
  measure startup, memory and warm calls on Linux, with no repository or hosted service.
- [Contributing](https://github.com/mikomiel/pr-guard/blob/main/CONTRIBUTING.md): local checks and review.
- [Security](https://github.com/mikomiel/pr-guard/blob/main/SECURITY.md): private reporting.

[merge-guard](https://github.com/mikomiel/merge-guard) checks reviews
for this repository but is not a runtime dependency.

## License

Copyright 2026 Mikołaj Mielczarek. [Apache-2.0](LICENSE).
