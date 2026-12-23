# Security

Only the latest release and the `main` branch get fixes. Please report problems
in them or in the repository automation through [private vulnerability reporting](https://github.com/mikomiel/pr-guard/security/advisories/new).
Do not use a public issue or pull request. Include the version or
commit, the impact and a minimal reproduction with synthetic inputs. Never send live credentials.

The adapter must not accept executable paths, shell commands, credentials or
permission changes from a client. Only the backend may authorize an operation.
A lost reply is not evidence that an operation failed. Never replay a write
automatically after a disconnect.
