# pr-guard

[![CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml/badge.svg)](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml)
[![License](https://img.shields.io/github/license/mikomiel/pr-guard)](LICENSE)

A Go adapter for connecting MCP clients to pull request workflows without giving them a shell.

**Status: design and repository setup.** There is no executable or release yet.
The first milestone is a read-only stdio adapter for agent and tooling developers.
For example, a client should be able to ask whether a check passed on a specific
commit, not submit a command to run on the server.

## Design

- Give each connection its own process. A disconnect should affect only that client.
- Expose named operations with typed inputs. A trusted backend selects the repository
  and checks authorization on every call.
- Return the observed commit and check result, not a decision to merge.

[merge-guard](https://github.com/mikomiel/merge-guard) checks reviews for this
repository. It is not a planned runtime requirement for the adapter.

## Get started

With Git, Bash, Python 3.11+ and Gitleaks 8.30.1, check the repository locally:

```sh
git clone https://github.com/mikomiel/pr-guard.git
cd pr-guard
bash scripts/scan.sh
```

A clean scan exits with status zero. See [Contributing](CONTRIBUTING.md) for
the policy checks and [Security](SECURITY.md) for private reporting.

## License

Copyright 2026 Mikołaj Mielczarek. [Apache-2.0](LICENSE).
