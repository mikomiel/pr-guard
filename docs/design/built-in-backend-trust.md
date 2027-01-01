# What the built-in backend protects

Status: experimental. The backend reads pull requests and checks with a read token,
and creates, lists, claims, previews, retires and cleans up
([`cleanup`](../workspaces.md#clean-up-landed-workspaces)) workspaces of a Forgejo, GitHub, or GitLab repository. A
preview reads one branch with that token. It publishes from a workspace, refreshes and
resolves it, and places and releases [holds](../workspaces.md#holds) with the write token;
[`run`](../workspaces.md#run-a-program-in-a-workspace) runs an operator program under a workspace
lock without reading or passing a token. The rest is planned in
[#106](https://github.com/mikomiel/pr-guard/issues/106). This page states its limits
([#107](https://github.com/mikomiel/pr-guard/issues/107)), so that you can decide
before you give it a token. The issues of the epic have the details.

With `pr-guard mcp --config FILE`, pr-guard starts its own executable
for each request. There is no daemon and no network listener. One TOML file holds
the setup. pr-guard keeps its own clone of each repository, and each workspace is a
Git worktree of that clone. [`--backend`](../cli.md#backend) stays for your own
program.

## Accounts and files

pr-guard runs as the operating system account that starts it. It does not change
accounts. An MCP client that starts `pr-guard` directly gives it the account of
that client, and each backend process gets the same one.

Only the operator should be able to write these. The state directory is the
exception: the account of pr-guard writes it, and no other account should.

| File | Why it matters |
| --- | --- |
| The configuration file | It names the forge, the repositories, the token references and the check commands. |
| The MCP client configuration | It chooses the executable and the configuration file. pr-guard cannot check it. |
| The `pr-guard` executable and the programs that the configuration names | They run with the account's rights. |
| A token file, or the program of a token command | It supplies the token. |
| The state directory | It holds records, locks and the private clones. |

The same applies to the directories that contain them. Who can write a directory
can replace a file in it.

pr-guard refuses a configuration file that other users can write and a token file
that other users can read or write. It also refuses state that others can
write or that is a link. These checks are about *other* accounts. They cannot stop a program
that runs as the same account.

## The same account

**If the agent runs as the same account as pr-guard, it can read the token and
change pr-guard's files.** It can read the token file or run the token command. It
can edit the configuration file, the MCP client configuration and the records. It
can remove a check command, or talk to the forge without pr-guard.

**If the agent has its own forge token, it can go around pr-guard.** The same is
true for any other way to push, for example an SSH key or a saved Git credential.

In these setups pr-guard helps a cooperating agent avoid mistakes. It does not stop
an agent that works against it. Separation needs a second account or a container.

## What a second account or a container adds

It adds something only if the agent's side cannot read the token and cannot write
the files in the table. Then the agent can use the token only through the
operations of pr-guard and, as described [below](#check-commands), through checks
that execute its content.

It does not add:

- isolation of a check command from the token, because the command runs on the
  pr-guard side;
- a limit on what a token may do on the server;
- protection if the agent chooses the arguments of pr-guard when it starts as the
  other account, because `--config` and `--backend` select what runs there;
- protection if the agent can become the other account, for example with `sudo`,
  or can control the container, for example through the Docker socket;
- protection if the token is also mounted or set on the agent's side.

The agent must also edit files in its workspaces. No issue of the epic defines yet
how it does that across two accounts or containers, and Git and pr-guard's file
checks may refuse shared directories. There is no tested setup for separation.

## Tokens

The configuration file never holds a token. It refers to one, with exactly one of a
`file` or a `command`. A command is a list of arguments, run without a shell, with a
limited environment. The tokens do not appear in process arguments, URLs, the files
of the clone, results or errors. pr-guard also removes its read token and other known
secrets from [log excerpts](../workspaces.md#runs-and-log-excerpts).

The read and write tokens are separate, each with its own reference.

| Token | pr-guard uses it for |
| --- | --- |
| Read | Fetching and reading pull requests, reviews and checks. |
| Write | Pushing, and writing pull requests, their labels and comments. Only if you allow it for a repository, deleting the remote branch of landed work. Without this token, no write starts. |

This says how pr-guard uses them. What a stolen token can do is decided by the
forge. Give the read token read permissions only, and give the write token no more
than publishing needs. Protect the target branch on the server: pr-guard's own
refusal to force or merge does not bind another program that holds the token.

## Check commands

The operator names the check commands. A client cannot choose one or add arguments.
pr-guard runs one without a shell, outside the workspace, with a small
environment and no forge token, and gives it the exact bytes of the Git objects.
Before a push, the checks run on every new commit.
A [text command](../configuration.md#text-command) runs in the same way and with the same rights.
It gets texts that the agent wrote, and the secret scan judges what it writes before
pr-guard uses it.

**This is not a sandbox.** A check runs operator code on content that an agent
wrote. Running tests executes that content. It then can read every file that the
account can read, the token file included, and write every file that the account
can write. If the account has network access, it can send what it reads.

A check that only reads content, such as a scanner, carries less risk than one that
builds or runs it. Leave tests to CI, or let your command isolate them itself.

For each repository with publishing, the operator names a secret scan command or
writes `secret_scan = "off"`. A scan does not find every secret.

## What a check name proves

A required check is found by its configured name. A missing one is pending, never
green. The newest entry with that name on the exact head counts.

`success` proves that the forge reports success under that name for that commit. It
does not prove:

- which workflow, program or account wrote the entry;
- what ran, or that anything ran. A change can edit the workflow that reports it;
- the pull request or the base branch: a commit status names neither.

Anyone who may write statuses can set a required name. If the agent can read a
token with that right, it can set the name itself. Control on the server who may
write statuses and change workflows.

## Limits

pr-guard shows evidence. Nothing that it returns is permission to merge. It does
not merge, approve, queue, deploy, tag or rerun CI. A person or a separate tool,
such as [ExactMerge](https://github.com/mikomiel/exactmerge), decides about the
merge.

## Merging the code of this backend

No new package of this backend merges automatically in this repository:
`internal/config`, `secret`, `forge`, `gitcmd`, `store`, `workspace`, `publish`,
`hold`, `hook`, `nextstep`, `procgroup`, `backend`, `checks` and `redact`. `checks` decides whether a result is
green, and `redact` removes secrets from text that reaches a model. A person also
merges `cmd/pr-guard`.

Some existing code of the same executable stays on the list: `internal/contract`,
which checks requests and replies, and `internal/adapter/backend.go`, the synthetic
example. A change there can still merge automatically after the App approval and
the required checks. The [merge policy](../../.github/exactmerge.toml) lists what
may merge automatically, and `scripts/check_policy.py` asserts this.
