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

Other pull requests return a tool error. No access token or configuration is
needed. [merge-guard](https://github.com/mikomiel/merge-guard) checks reviews
for this repository but is not a runtime dependency.

## Contributing

See [Contributing](CONTRIBUTING.md) for local checks and [Security](SECURITY.md)
for private reporting.

## License

Copyright 2026 Mikołaj Mielczarek. [Apache-2.0](LICENSE).
