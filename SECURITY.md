# Security

Only the latest release and the `main` branch get fixes. Please report problems
in them or in the repository automation through [private vulnerability reporting](https://github.com/mikomiel/pr-guard/security/advisories/new).
Do not use a public issue or pull request. Include the version or
commit, the impact and a minimal reproduction with synthetic inputs. Never send live credentials.

The adapter must not accept executable paths, shell commands, credentials or
permission changes from a client. Only the backend may authorize an operation.

With a backend program, the adapter also offers writes, and some of them cannot be
undone. A lost reply is not evidence that a write failed. The adapter must never repeat
a write, also not after a disconnect. A repeat is always a decision of the client.

pr-guard is not a sandbox. A program that runs as the same account as pr-guard can
read and change what that account can, including a backend program and its token.
The built-in backend is experimental. It reads pull requests and checks with a
read token and creates local workspaces. It publishes from them with a second,
write token, with which it also holds pull requests. Read its
[trust limits](docs/design/built-in-backend-trust.md).
