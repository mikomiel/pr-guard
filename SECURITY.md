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
read token, and creates and removes local workspaces. It publishes from them and pushes
the target branch merged into them with a second, write token, with which it also holds
pull requests. Read its
[trust limits](docs/design/built-in-backend-trust.md).

`retire` with `discard` copies the discarded work into an archive below `state_dir`,
private to the account of pr-guard, for `archive_days`. It refuses files with the usual
names of credential files and what the `secret_scan` refuses. Neither is a proof that
an archive holds no secret. What a person restores from it was written by the agent.

`retire` deletes the ignored files that the setting `recreatable` lists, without an
archive. It decides by name and does not read them, except that it opens regular `.pem`
files of at most 2 MiB (without following links) to verify that they hold only public
X.509 certificates or public keys (names matching `.env.*` stay refused without reading).
An agent can put its only copy of something there.

Before the built-in backend retires a workspace, it looks for programs that use the
files, before it moves the directory and again right after the move, before it writes an
archive or deletes anything. A repeat that only deletes looks once more. It answers
`busy` if one does or if it cannot tell. That check is not a lock. A program can start after
it, or hold nothing in the workspace at that moment. Processes of other users and of
other containers can be invisible.

- Linux reads `/proc`. A process that is closed to the account, such as `(sd-pam)`,
  `ssh-agent` or another one that is not dumpable, is not seen, also if it is of the
  same user. Another process of the same user that cannot be read makes every
  workspace `busy`. A thread with its own working directory or open files, and a
  program that hands over to a new process during the check, can be missed.
- macOS runs `/usr/sbin/lsof`, which leaves out what it cannot read without saying so,
  and does not find a deleted file.
- Windows has no check, so no workspace is free.
