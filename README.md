# pr-guard

[![CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/mikomiel/pr-guard)](LICENSE)

pr-guard is an MCP server and command line tool that stands between a coding agent
and your pull requests. The agent gets a fixed set of typed tools. A program that
you write, the backend, does the work and decides what is allowed.

**[Quick start](https://github.com/mikomiel/pr-guard/blob/main/docs/quick-start.md):** read your own Forgejo or GitHub pull requests in a few minutes.

**Preview.** Two included backends read a real forge: an experimental
[built-in one](https://github.com/mikomiel/pr-guard/blob/main/docs/cli.md#built-in-backend)
for Forgejo (version 17 or later) and GitHub, and an
[example for GitHub](https://github.com/mikomiel/pr-guard/blob/main/examples/gh-backend/README.md).
They only read, except that the built-in one can work in its own workspaces, publish from
them to Forgejo, bring in the target branch and put its pull requests on hold. Nothing that is included merges a pull
request. Without a backend, every answer is example data.

## Do you need it?

It can help if your agents have no shell or forge token, a token cannot express your
publishing rules, and you can write a backend program for Linux or macOS.
If you only want to read pull requests or CI, use `gh` or the MCP server of your forge.

pr-guard does not remove a shell or token that your client already has. Do that in
the client, or the agent can go around pr-guard.

## Status

- **Works today:** six read-only operations, over MCP stdio or the command line.
- **Synthetic by default:** without an option, pr-guard reads no repository and
  contacts no forge. It never decides whether to merge.
- **Your own backend:** pr-guard can get its answers from
  [a program that you write](https://github.com/mikomiel/pr-guard/blob/main/docs/contract.md#backend-programs).
  An MCP client then also gets nine
  [workspace tools](https://github.com/mikomiel/pr-guard/blob/main/docs/contract.md#workspace-operations),
  for example to publish a change. Most of them change something. pr-guard never
  repeats a write. If a result is uncertain, the client decides what to do.
- **Experimental:** a
  [built-in backend](https://github.com/mikomiel/pr-guard/blob/main/docs/cli.md#built-in-backend)
  reads pull requests and checks from Forgejo or GitHub. For Forgejo repositories it
  also creates, lists, claims, previews, retires and cleans up landed workspaces,
  publishes from them, refreshes them and holds their pull requests. It keeps a merge
  conflict in the workspace until you complete or abort the merge. See the
  [known limits](https://github.com/mikomiel/pr-guard/blob/main/docs/cli.md#built-in-backend)
  and [what it protects and what it does not](https://github.com/mikomiel/pr-guard/blob/main/docs/design/built-in-backend-trust.md)
  before you ever give it a token.

The project is written with AI coding agents. Before the merge, every pull request
gets an independent AI review and the required checks.

## Install

With `uv`, without a separate Go toolchain, on Linux or macOS:

```sh
uv tool install pr-guard
```

Run it without installing with `uvx pr-guard mcp`. The wheels on
[PyPI](https://pypi.org/project/pr-guard/) cover Linux and macOS on amd64 and arm64,
and Windows on amd64.

With Go 1.27.5 or later, on every platform:

```sh
go install github.com/mikomiel/pr-guard/cmd/pr-guard@latest
```

The program is then in `$(go env GOPATH)/bin`, or in `GOBIN` if you set it.

Without Go or `uv`, download the archive for your system from the
[latest release](https://github.com/mikomiel/pr-guard/releases/latest). The names end
in `linux_amd64`, `linux_arm64`, `darwin_amd64`, `darwin_arm64` (macOS) or
`windows_amd64`. The Windows archive holds `pr-guard.exe`.
[Verify a release](https://github.com/mikomiel/pr-guard/blob/main/docs/releases.md#verify-a-release)
shows how to download, check and unpack it, and what to know on macOS.

## Build

With Git and Go 1.27.5 or later:

```sh
git clone https://github.com/mikomiel/pr-guard.git
cd pr-guard
go build -o pr-guard ./cmd/pr-guard
```

## Make one call

`./pr-guard` is the program from [Build](#build). If you installed it in another way,
use its path instead. This call needs no access token or configuration:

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
If the client does not show the server, run the same executable with the argument
`doctor`, for example `/absolute/path/to/pr-guard doctor`.

## Try a backend program

On Linux or macOS, build the
[example backend](https://github.com/mikomiel/pr-guard/blob/main/examples/backend/main.go)
in the same source checkout and ask it about pull request 7:

```sh
go build -o example-backend ./examples/backend
printf '%s\n' '{"pull_request":7}' | ./pr-guard read --backend "$PWD/example-backend" status
```

The answer has `"repository":"sample"` and `"conclusion":"failure"`. The example
answers from fixed data and changes nothing.

To use it in a client, give the server its absolute path:

```json
"args": ["mcp", "--backend", "/absolute/path/to/example-backend"]
```

In the Codex file, write `args = ["mcp", "--backend", "/absolute/path/to/example-backend"]`.

For a backend program that reads real pull requests, see the
[GitHub example](https://github.com/mikomiel/pr-guard/blob/main/examples/gh-backend/README.md).

## Learn more

- [From task to deployment](https://github.com/mikomiel/pr-guard/blob/main/docs/change-path.md): the steps that pr-guard covers, in one picture.
- [Contract](https://github.com/mikomiel/pr-guard/blob/main/docs/contract.md): operations, outcomes and how to write a backend.
- [Command line](https://github.com/mikomiel/pr-guard/blob/main/docs/cli.md): commands, input and exit codes.
- [Releases](https://github.com/mikomiel/pr-guard/blob/main/docs/releases.md): what is supported and how to verify a release.
- [Contributing](https://github.com/mikomiel/pr-guard/blob/main/CONTRIBUTING.md): local checks and review.
- [Security](https://github.com/mikomiel/pr-guard/blob/main/SECURITY.md): private reporting.

[merge-guard](https://github.com/mikomiel/merge-guard) checks reviews
for this repository but is not a runtime dependency.

## License

Copyright 2026 Mikołaj Mielczarek. [Apache-2.0](LICENSE).

<!-- mcp-name: io.github.mikomiel/pr-guard -->
