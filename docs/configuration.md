# Configuration

Reference for the built-in backend TOML configuration file, forge settings,
checks, secret scanning, text command, validation, and state directory.
See [Command line](cli.md#built-in-backend) for CLI commands and
[Workspaces](workspaces.md#workspaces) for workspace operations.

## Configuration file

The file is [TOML](https://toml.io/):

```toml
version = 1
state_dir = "/var/lib/pr-guard"
principal = "agent"

[[repositories]]
alias = "sample"
```

| Key | Meaning |
| --- | --- |
| `version` | Required. The number 1. |
| `state_dir` | The [state directory](#state-directory), as an absolute path without `.` or `..` parts and without a trailing `/`. It can be absent. With it, `lanes`, `claim` and `doctor` need `principal`. |
| `forge` | The table [`[forge]`](#forge). It can be absent. |
| `workspace_dir` | Default directory for [workspaces](workspaces.md#workspaces), in the form of `state_dir` and not equal to, inside or around it. pr-guard compares the text of the two paths and does not follow links. Its parent directory must exist. If it exists itself, the rules of the [state directory](#state-directory) hold: no link, and only your account or root may write it. It can be absent, including when repositories set `repositories.workspace_dir`. |
| `archive_limit_mb` | The largest size of one [archive](workspaces.md#discard-the-work), from 1 to 1024 MiB. The default is 64. |
| `archive_days` | How long an archive stays, from 1 to 3650 days. The default is 30. |
| `max_programs` | How many backend processes one adapter runs at the same time, from 2 to 128. The default is 16. `mcp` reads this once at startup, so restart the MCP server after changing it. |
| `max_waits` | How many of those processes may be `wait_event`, from 1 to 127 and strictly less than `max_programs`. The default is 8. `mcp` reads this once at startup, so restart the MCP server after changing it. |
| `principal` | Who owns the workspaces, in the form of an [alias](contract.md#repositories). See [Holder and lease](contract.md#holder-and-lease). It can be absent. |
| `repositories` | A list of tables, one for each repository. It can be absent. |
| `repositories.alias` | Required. An [alias](contract.md#repositories) that no other entry has. |
| `repositories.workspace_dir` | Optional per-repository workspace directory, with the same path and trust rules as `workspace_dir`. It must not be equal to, inside or around `state_dir`, and must not be strictly inside or around `workspace_dir` or another repository's `workspace_dir` (exact equality is allowed to share a directory). |
| `repositories.repository` | Required with `[forge]`, otherwise an error. `owner/name` on the forge (or a nested group path such as `group/subgroup/project` on GitLab, with two or more slash-separated parts): each part has letters, digits, `.`, `_` or `-` and is not `.` or `..`. A GitHub owner has no `.` and starts with a letter or digit. No two entries can have the same one, also in another case. |
| `repositories.required_checks` | Only with `[forge]`. It can be absent. 1 to 50 different check names, not empty, without space at the start or end. |
| `repositories.waiting_checks` | Only with `[forge]`. 1 to 50 names as in `required_checks`, whose `pending` means that somebody else is at work, for example a merge queue. Used by [`next_step`](workspaces.md#next-step). It can be absent. |
| `repositories.start_limit_seconds` | Only with `[forge]`. From 1 to 604800. After this time without a change of the pull request, a required check without an entry, or one that has not started, no longer counts as running. Used by [`next_step`](workspaces.md#next-step). It can be absent. |
| `checks` | A list of [`[[checks]]`](#checks) tables, one for each command. It can be absent. |
| `repositories.checks` | Only with `[forge]`. Names from `[[checks]]`, each once, in the order in which they run. It can be absent. |
| `repositories.secret_scan` | Only with `[forge]`. The [choice about the secret scan](#checks): one of the names in this entry's `checks`, or `"off"`. It can be absent. |
| `repositories.recreatable` | Only with `[forge]`. 1 to 50 different names or relative paths of [ignored files that can be created again](workspaces.md#files-that-can-be-created-again), so `retire` may delete them. Each has at most 255 bytes, no `*`, `?`, `[`, `\` or control character, no `/` at the start or end, and no `.`, `..` or `.git` part. It can be absent. |
| `repositories.delete_landed_branch` | Only with `[forge]`. `true` lets `retire` and `cleanup` [delete the remote branch](workspaces.md#delete-the-remote-branch) of landed work on Forgejo, GitHub, or GitLab. It needs `forge.write_token`. The default is `false`. |
| `repositories.text` | Only with `[forge]`. The name of the [text command](#text-command) in `[[checks]]`. It can be absent. |
| `repositories.target_branch` | Only with `[forge]`. The branch that changes are for, as a Git branch name without `refs/heads/`. The default is `main`. |
| `repositories.max_workspaces` | Only with `[forge]`. How many workspaces the repository may have, from 1 to 1000. The default is 20. |
| `repositories.inputs` | Only with `[forge]`. 1 to 32 `[[repositories.inputs]]` tables declaring repository-specific values requested on `preview` and passed to `publish` (`name`, `description`, optional `required`, `many`, and suggested `value`). `name` follows repository alias rules and cannot be one of the reserved `publish` arguments (`handle`, `base`, `expected_tip`, `snapshot`, `paths`, `title`, `body`, `inputs`); `description` is one non-blank line (1–500 chars); `value` is a non-blank text (1–4000 chars) or, with `many = true`, a list of 1–32 non-blank texts. |

Any other key, a wrong type and a key or table that is defined twice are errors. Keys
are case-sensitive. pr-guard uses all of the file or nothing of it.

Example `[[repositories.inputs]]` declaration (requires `[forge]`):

```toml
[[repositories.inputs]]
name = "risk"
description = "What can go wrong."
required = true
value = "low"

[[repositories.inputs]]
name = "areas"
description = "Affected areas."
many = true
value = ["core", "docs"]
```

The file must be a regular file of at most 64 KiB. On Linux and macOS, your account or
root must own it, and neither its group nor others may write it (`chmod go-w FILE`).
pr-guard does not check the directories that contain the file, symlinks in the path or
access control lists. Make sure that only you can change them. On Windows, the owner
and the permissions are not checked at all.

### Forge

The built-in backend reads the forge of this table. The token must be able to
read the configured repositories and their pull/merge requests. On Forgejo, the tested scope
is `read:repository`, and [holds](workspaces.md#holds) need more. For GitHub, see [below](#github). For GitLab, see [below](#gitlab).
Only [`publish`](workspaces.md#publish), [`refresh`](workspaces.md#refresh), [`hold` and `release_hold`](workspaces.md#holds) and,
if you allow it, [`retire`](workspaces.md#delete-the-remote-branch) write, with `write_token`. On
Forgejo, all but the holds need the scope `write:repository` for it.
pr-guard uses no proxy from the environment.

```toml
version = 1

[forge]
kind = "forgejo"
url = "https://forge.example"
token = { file = "/etc/pr-guard/token" }

[[repositories]]
alias = "sample"
repository = "owner/name"
required_checks = ["CI / test (pull_request)"]
```

With `[forge]`, `kind`, `url` and `token` are required.

| Key | Meaning |
| --- | --- |
| `forge.kind` | `"forgejo"`, `"github"`, or `"gitlab"`. One file has one forge. |
| `forge.url` | The web address: an `https` URL without user, query or fragment. `http` is accepted only for `localhost` or a loopback address. For `"github"` it must be `https://github.com`. |
| `forge.token` | Where the token is, with exactly one of `file` and `command`. The configuration file never holds the token. |
| `forge.token.file` | The absolute path of a file with the token. Your account or root must own it, and its group and others must have no access (`chmod go= FILE`). |
| `forge.token.command` | A list of arguments that prints the token. The first one is the absolute path of the program. No shell runs it. |
| `forge.token.timeout_seconds` | Only with `command`. The time limit, from 1 to 30. The default is 10. |
| `forge.write_token` | It can be absent. A second token, for changes on the forge, with the same keys as `forge.token`. It must not be the same file or the same command, and it must not give the same token. |
| `forge.hold_label` | It can be absent. The name of the label of a [hold](workspaces.md#holds), without space at the start or end, and without `%` or a `.` or `..` path segment. On GitHub, it must also not contain `/` because removal uses the label as a URL path segment. On GitLab, names containing `,` or `::` are refused fail-closed at runtime because GitLab toggles labels via comma-delimited parameters and treats `::` as scoped labels. Without it, `mcp --config` hides `hold` and `release_hold` and direct backend calls refuse them. |

To use a command instead of a file:

```toml
token = { command = ["/usr/local/bin/print-token", "read"], timeout_seconds = 10 }
```

The token is one line of printable ASCII without spaces, of at most 4 KiB; one newline at
its end is removed. The command starts in `/` with `PATH=/usr/local/bin:/usr/bin:/bin`
and nothing else of your environment. To set more, use a wrapper script. Its stderr is
discarded. Reading a token works on Linux and macOS only.

#### GitHub

```toml
version = 1

[forge]
kind = "github"
url = "https://github.com"
token = { file = "/etc/pr-guard/github-token" }

[[repositories]]
alias = "sample"
repository = "owner/name"
required_checks = ["checks"]
```

A required name is the name of a check run, as the pull request page shows it without
the workflow name, or the context of a commit status.
As on the pull request page, the jobs of a workflow run count only if `push`,
`pull_request`, `pull_request_review`, `pull_request_target`, `deployment`,
`deployment_status` or GitHub itself (`dynamic`) started it. A manual or scheduled run
does not count.

To use the login of `gh`, give a `command` instead of the file. The command gets no
`HOME`, so point it at a script of two lines, with your home directory:

```shell
#!/bin/sh
HOME=/home/you exec /usr/bin/gh auth token
```

pr-guard reads check runs with GitHub's Checks API. A fine-grained personal access token
[cannot call it](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/managing-your-personal-access-tokens#fine-grained-personal-access-tokens-limitations):
it has no "Checks" permission. GitHub documents that public results can be read without
that permission.

Writes (`publish`, `refresh`, `resolve`, `hold`, `release_hold`, and
`delete_landed_branch`) use `forge.write_token`, which must be distinct from
`forge.token` (different file or command, and a different token value).

| Token type | Read token (`forge.token`) | Write token (`forge.write_token`) |
| --- | --- | --- |
| Classic PAT | Public: read access (no extra scope needed). Private: `repo` scope (also grants write, so protect it). | Public: `public_repo` scope. Private: `repo` scope. |
| Fine-grained PAT | Public: read access to the repository. Private: cannot call the Checks API (see limitation above). | `Contents` (read and write) and `Pull requests` (read and write), plus `Issues` (read and write) if `forge.hold_label` is configured. |
| GitHub App installation token | Read access to `Pull requests`, `Checks`, `Commit statuses`, and `Actions`; plus `Contents` for workspaces, and `Issues` if `forge.hold_label` is configured. | Read and write access to `Contents` and `Pull requests`, plus `Issues` if `forge.hold_label` is configured. |

If a token cannot read one of the lists, GitHub answers with an error and pr-guard
refuses the read. This was not measured with a fine-grained token on a private
repository. pr-guard never takes such an error for an empty list.

#### GitLab

```toml
version = 1

[forge]
kind = "gitlab"
url = "https://gitlab.example"
token = { file = "/etc/pr-guard/gitlab-token" }

[[repositories]]
alias = "sample"
repository = "group/subgroup/project"
required_checks = ["ci"]
```

`forge.url` accepts self-hosted GitLab instances including subpath prefixes such as
`https://gitlab.example/gitlab`. `repositories.repository` accepts nested group paths
with two or more slash-separated segments (such as `group/subgroup/project`).

pr-guard authenticates to the GitLab REST API v4 with `PRIVATE-TOKEN` and to Git HTTP
with `x-access-token`. Personal, Project, and Group Access Tokens are supported:

| Token | Minimum scope and role | Used for |
| --- | --- | --- |
| Read token (`forge.token`) | `read_api` and `read_repository` scopes, Reporter role or higher (on GitLab CE 19.6.4 `read_api` itself already grants `:download_code`; `read_repository` keeps Git-over-HTTP fetch working across versions and policies) | API reads (merge requests, reviewers, notes, labels, commit statuses) and Git HTTP fetch. |
| Write token (`forge.write_token`) | `api` scope, Developer role or higher (must be distinct from `forge.token`) | Creating and editing merge requests, toggling labels, posting notes, Git HTTP push, and deleting non-protected landed branches. |

GitLab-specific limits and guards:

- **Quick actions:** any line starting with `/command` (with an optional leading BOM) in
  a merge request description or note is refused before the API write is sent. Note that
  `publish` pushes the branch before `CreatePull` refuses a quick-action description, so
  that refusal returns `uncertain` without opening a merge request.
- **Hold labels:** label names containing `,` or `::` are refused fail-closed at
  runtime because GitLab toggles labels with comma-delimited `add_labels`/`remove_labels`
  parameters and treats `::` as scoped labels.
- **Commit statuses only:** `ci_status` reads commit statuses only and does not provide
  CI job `run`, `attempt`, or log `excerpt` values.

### Checks

A check is your own command that judges new commits before they leave the machine.
[`publish`](workspaces.md#publish) and [`refresh`](workspaces.md#refresh) run checks. [`hold`](workspaces.md#holds) runs
`secret_scan` on a reason, and [`retire` with `discard`](workspaces.md#discard-the-work) on the work.
[`config check`](#check-the-file) reads these keys and runs none, and
[`preview`](workspaces.md#preview-the-changes) lists the names as `missing`.

```toml
version = 1

[forge]
kind = "forgejo"
url = "https://forge.example"
token = { file = "/etc/pr-guard/token" }

[[checks]]
name = "secrets"
command = ["/usr/local/bin/scan"]
timeout_seconds = 30

[[repositories]]
alias = "sample"
repository = "owner/name"
checks = ["secrets"]
secret_scan = "secrets"
```

| Key | Meaning |
| --- | --- |
| `checks.name` | Required. A check name that no other entry has, 1 to 100 printable characters, without space at the start or end, and not `off`. |
| `checks.command` | Required. A list of arguments. The first one is the absolute path of the program. No shell runs it. pr-guard does not test the program when it reads the file. |
| `checks.timeout_seconds` | The time limit, from 1 to 180. The default is 30. |

One publication can run each check once on the commit, and `secret_scan` twice, or three times
with a [text command](#text-command). Counted so, the time limits of the checks of one
repository must add up to at most 180 seconds. So a scan with the default of 30 seconds
leaves 120 seconds for other checks.

The built-in backend gives each write 9 minutes and 30 seconds. That is less than the
adapter's 10 minutes, so the backend answers itself. No push starts if the rest of this
time cannot cover the push and reading the result. The refusal names the step that used
the time, also after the commit. Then the commit stays in the workspace, and empty `paths`
publish it. An `uncertain` reply has no text for this. After `SIGTERM` the backend reads
nothing more, so a publication that was in a push stays unfinished.

No name can be both in `checks` and in `required_checks` of one repository.

For each repository that you want to publish, name one of its checks as `secret_scan`,
or write `"off"`. `"off"` can stand next to other checks. Without the key you have made
no choice. That is fine for reads, but such a repository is not published.

A check starts in a new private directory with these files:

- `commits/<id>`: each new commit object, with its author and message.
- `files/<id>`: each file that these commits add or change, as the exact bytes of the
  Git object. A symbolic link is a file that holds its target. A submodule has no file.

The names are object IDs. stdin is one JSON object, here wrapped:

```json
{"version":1,"check":"secrets","stage":"check","repository":"/path/clone.git",
 "commits":[{"id":"<id>","file":"commits/<id>","changes":[
   {"path":"a.txt","mode":"100644","id":"<id>","file":"files/<id>"},
   {"path":"old.txt","mode":"000000"}]}]}
```

Mode `000000` means removed. A merge lists only what differs from every parent.
`repository` is the path of a Git repository with the commits, for a check that needs
more than the changes.

`secret_scan` also runs on the title and the body before a commit has them. They are
`files/title` and `files/body`, `commits` is empty and `texts` lists them:
`"texts":[{"field":"title","file":"files/title"}]`. It judges what a
[text command](#text-command) writes in the same way, with the message in
`files/message`, and the reason of a [hold](workspaces.md#holds) in `files/reason`.

On `discard`, `secret_scan` also gets the files that are in no commit. They come as the
changes of one entry in `commits` whose `id` is 40 zeros and whose commit file is
empty. It gets the commits that are only local as usual. After a refusal it runs on
parts of the list, to find one file or commit to name.

The answer is one JSON object on stdout, with exit status 0:
`{"version":1,"result":"passed"}` or `{"version":1,"result":"refused","text":"why"}`.
Everything else means that the check could not run, which is never a pass. Examples are
another exit status, a time limit or more than 64 KiB of output.

`text` is for the agent. A refusal of a publication holds it, as one line of at most
384 characters. Name a path or a rule in it, never the matched value. Do not copy the
output of a scanner into it.

The command gets `PATH=/usr/local/bin:/usr/bin:/bin`, `GIT_NO_REPLACE_OBJECTS=1` and no
other variable of your environment. If it needs more, set it in a wrapper script.

**A check is not a sandbox.** It runs with the rights of pr-guard, so it can read and
change what your account can, also the token files.

This example refuses the header of a private key in a file, also in a binary one, or in
a commit object. It is no complete secret scanner.

```sh
#!/bin/sh
cat >/dev/null # This check needs only the files, not stdin.
LC_ALL=C grep -rqe '-----BEGIN [A-Z ]*PRIVATE KEY-----' commits files
case $? in
0) echo '{"version":1,"result":"refused","text":"a private key"}' ;;
1) echo '{"version":1,"result":"passed"}' ;;
*) exit 1 ;; # grep failed, so nothing is known.
esac
```

#### Scan with Gitleaks

This example runs [Gitleaks 8.30.1](https://github.com/gitleaks/gitleaks/releases/tag/v8.30.1)
on the files, also binary ones, on their paths, on the commit objects and on the texts.
It needs Python 3. Test it again before you use another version of Gitleaks. The command
names the program and its settings:

```toml
command = ["/usr/local/bin/scan", "/usr/local/bin/gitleaks", "/etc/pr-guard/gitleaks.toml"]
```

The settings are your own file, outside every workspace. This one has the rules of Gitleaks:

```toml
[extend]
useDefault = true
```

```python
#!/usr/bin/python3 -I
import json
import os
import subprocess
import sys

gitleaks, settings = sys.argv[1:]
request = json.load(sys.stdin)
parts = [(text["field"], text["file"]) for text in request.get("texts", [])]
paths, files = [], {}
for commit in request["commits"]:
    parts.append(("commit " + commit["id"], commit["file"]))
    for change in commit["changes"]:
        paths.append(change["path"])
        if "file" in change:
            files.setdefault(change["file"], change["path"])
parts += [(path, file) for file, path in files.items()]
with open("paths", "w", encoding="utf-8") as out:
    out.write("\n".join(paths))
parts.append(("a path", "paths"))

# Gitleaks skips a file whose first 100 kB look like a binary type, so each copy
# starts with more text than that. In a binary file a rule can miss the end of a
# secret, so each byte that is not printable ASCII becomes a new line there.
lead = b"text\n\n" * 20000
lines = bytes(b if 32 <= b < 127 else 10 for b in range(256))
os.mkdir("scan")
for number, (_, file) in enumerate(parts):
    with open(file, "rb") as source, open(f"scan/{number}", "wb") as copy:
        content = source.read()
        copy.write(lead + (content.translate(lines) if b"\0" in content else content))

# Only the file of the operator has settings. A comment in the content allows nothing.
run = subprocess.run(
    [gitleaks, "dir", "scan", "--config", settings, "--ignore-gitleaks-allow",
     "--redact=100", "--no-banner", "--exit-code=23", "--report-format=json", "--report-path=-"],
    stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
if run.returncode == 0:
    answer = {"result": "passed"}
elif run.returncode == 23:
    # Of the report, use only the names of the copies.
    found = {parts[int(os.path.basename(f["File"]))][0] for f in json.loads(run.stdout)}
    if "a path" in found:
        found = {"a path"}  # The path itself can be the secret.
    answer = {"result": "refused", "text": "a secret in " + ", ".join(sorted(found))[:300]}
else:
    sys.exit(1)  # Gitleaks failed, so nothing is known.
json.dump({"version": 1, **answer}, sys.stdout)
```

- The copies have numbers as names, so a `.gitleaks.toml` or `.gitleaksignore` of the
  commit is only content. For the same reason, a rule or an exception for certain file
  names has no effect, for example the rule for `.p12` files.
- The refusal names paths, commits or fields. pr-guard drops this text for `secret_scan`
  and keeps it for another check.
- It does not find a secret in a compressed file or in UTF-16 text.
- Each file needs 120 kB more disk space during the scan. A commit with thousands of
  files can need more than the time limit, and that is no pass.

### Text command

A text command is your own command that writes the commit message, the title and the
description, for example in a fixed form with the head commit.

A repository can name one, with `text`. Define it in [`[[checks]]`](#checks) and do not
put its name in `checks` of the same entry:

```toml
version = 1

[forge]
kind = "forgejo"
url = "https://forge.example"
token = { file = "/etc/pr-guard/token" }

[[checks]]
name = "secrets"
command = ["/usr/local/bin/scan"]
timeout_seconds = 20

[[checks]]
name = "writer"
command = ["/usr/local/bin/write-texts"]
timeout_seconds = 30

[[repositories]]
alias = "sample"
repository = "owner/name"
checks = ["secrets"]
secret_scan = "secrets"
text = "writer"
```

Without `text`, the title, body and inputs of the request are used as they are.

In the [sum of 180 seconds](#checks), the limit of the text command counts twice: it runs
before the commit and again for the new head. With a text command, the limit of
`secret_scan` counts three times, because the scan also judges both answers. So
the defaults of 30 seconds for both add up to 150, and leave 30 seconds for another check.
The example has 120.

The command starts like a [check](#checks), with the same environment and rules, in an
empty directory. It is not a sandbox either. stdin is one JSON object, here wrapped:

```json
{"version":1,"check":"writer","stage":"text","repository":"/path/clone.git",
 "base":"<id>","head":"<id>","handle":"work-example","client":"example-agent",
 "parent":"<id>","tree":"<id>","paths":["main.go"],
 "title":"...","body":"...","inputs":{"risk":"..."},
 "pull_request":{"number":7,"title":"...","body":"..."}}
```

`head` is absent before the commit is made; `parent`, `tree` and `paths` are present in
that run and absent in the run with `head`. `handle` is the workspace handle, and `client`
is present when the caller sent a valid self-reported client name. When an open pull
request exists, `pull_request` carries its live `number`, `title` and `body` in both runs.
Before the commit, `title`, `body` and `inputs` are those of the request: `body` can be
empty and `inputs` absent. In the run with `head`, they are preserved from the PR-opening
publication across later commits, `refresh` and `resolve` (`complete`) on an existing pull
request (or the last recorded publication if none was stored).
If pr-guard does not have them, it does not run the command, and the description stays as
it is. The built-in backend supports declared `[[repositories.inputs]]` and validates
supplied names, types and required values against them. `base` is the commit of the target
branch that the workspace stands on. The answer is one JSON object on stdout, with exit
status 0, as for a check. It has one of these forms:

```json
{"version":1,"result":"passed","message":"...","title":"...","body":"..."}
{"version":1,"result":"refused","text":"why"}
```

`title` and `body` have the [limits of a publication](contract.md#publication), and
`title` has at most 255 bytes. `message` has the limits of `body`. No text can be empty.
In the run with `head` only `body` is used: `message` and `title` can be absent, and when
`pull_request` is present, omitting `body` keeps the existing pull request description
unchanged (an explicit empty or `null` `body` is refused). The run
without `head` must refuse all that the run with `head` would refuse, because after the
push nothing is undone. pr-guard never cuts a text: an answer with a text over a limit, a
control character or an unknown field is not valid, and neither is more than 1 MiB of
output.

pr-guard uses the command like this:

1. Before the commit, it runs it without `head`, and the secret scan judges the three
   texts. A failure or a refusal here refuses the publication, with no effect.
2. After a push, it runs it with `head` and scans the `body`. It reads the head and the
   description of the pull request again, and writes `body` only for that head. A new
   pull request gets the title of the first run and this `body`. An open one keeps its
   title, and its description is replaced, also one that you edited on the forge (unless
   the command omits `body`, which keeps the existing description). A new
   one for a commit from before you added the command gets the title of the request.
3. If a step after the push fails, the outcome is `uncertain`, and pr-guard keeps a note
   in the workspace record. Repeat `publish`, with the same values or with empty `paths`,
   or call `refresh` after a `refresh` or a `complete`. That writes the description without
   a new commit. A command that fails each time also keeps a new pull request from being
   opened.

A `refresh` that pushes nothing and has no note does not run the command.

Do not let the command write a review result or an approval line. That is the job of a
reviewer, and pr-guard writes none for one. The texts of the request come from the agent,
so do not copy them to a place where they read as such a line.

This example keeps the title of the request and adds the head to the description. Before
the commit it counts that line with `base`, which is as long as the head:

```python
#!/usr/bin/python3
import json
import sys

request = json.load(sys.stdin)
title, head = request["title"], request.get("head")
body = request["body"] or title
full = body + "\n\nHead: " + (head or request["base"])
message = title + "\n\n" + body
if max(len(full.encode()), len(message.encode())) > 60000:
    answer = {"result": "refused", "text": "the body is too long"}
else:
    answer = {"result": "passed", "message": message, "title": title, "body": full if head else body}
json.dump({"version": 1, **answer}, sys.stdout)
```

### Check the file

Test the file before an agent uses it:

```sh
pr-guard config check --config /etc/pr-guard/config.toml
```

With `[forge]`, it also reads the token, and `write_token` if it is set, once each, so
it runs their commands. It does not send a token anywhere, so it cannot tell whether
the forge accepts it.

It runs no [check](#checks). It prints `{"outcome":"ok"}` and exits with 0. With `[forge]`
and repositories, it also prints the choice about the secret scan of each one:

```json
{"outcome":"ok","repositories":[{"alias":"sample","secret_scan":"secrets"},{"alias":"other","secret_scan":"off"},{"alias":"third","secret_scan":null}]}
```

`null` means that the choice is missing, so this repository is not published. A name or
`"off"` does not mean that publishing works: `config check` contacts no forge.

If it cannot use the file or read the token, it prints
`{"outcome":"refused"}`, names the problem on stderr, with the key or line if it can,
and exits with 3. A refusal never prints a value from the file. It shows a key name only if it
has at most 32 lowercase letters, underscores and hyphens, because another name could
be a misplaced secret. So an unknown key with another name has no name and no line in
the message. It never prints the token or the output of the command. `doctor --config`
shows the same problem with the file, but does not read the token.

### State directory

The built-in backend keeps its records, locks and private clones in `state_dir`, on
Linux and macOS only. It creates the directory when a
[workspace operation](workspaces.md#workspaces), `lanes` or the end of an MCP connection needs it.

- Use a directory on a local disk. Locks and safe replacement of files are not reliable
  on a network file system, and pr-guard will not detect one.
- Run `doctor` and `read` with the account of the MCP server. A state directory that
  another account creates, also root, is one that the server cannot use.
- Its parent directory must exist. pr-guard creates the directory and everything
  in it readable only by your account. It does not change the mode of an existing one.
- pr-guard refuses a state directory or record that is a link, or that another account
  than yours or root can write. It does not check the parent directories or access
  control lists. Make sure that only you can read and change the files.
- Do not remove or edit files in it, except to
  [remove a workspace](workspaces.md#remove-a-workspace-by-hand), to [drop a hold record](workspaces.md#holds) or to
  [repair a configuration](workspaces.md#keep-the-git-configuration). pr-guard cannot tell a lost or
  unmounted directory from a new one: it creates an empty one and finds no records.
