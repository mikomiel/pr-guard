# Command line

[Install](../README.md#install) or [build](../README.md#build) the executable first.
`version`, `doctor`, `tools`, `read`, `config check` and `cleanup` write JSON to stdout and diagnostics to stderr.

| Command | Result |
| --- | --- |
| `pr-guard help` | Prints usage as text. `--help` and `-h` do the same, also after another command. |
| `pr-guard version` | Reports the program and read contract versions. `--version` does the same. |
| `pr-guard doctor` | [Checks the MCP server and the backend](#doctor). Starts no listener. |
| `pr-guard tools` | Lists the available tools with their schemas, as the MCP server publishes them. |
| `pr-guard read [--version N] NAME` | Runs one [read operation](contract.md#read-operations). |
| `pr-guard mcp` | Serves one [MCP client](../README.md#connect-an-mcp-client) over stdio. |
| `pr-guard config check --config FILE` | [Checks the configuration file](#configuration-file). |
| `pr-guard cleanup --config FILE [--unstarted-max-age-seconds SECONDS]` | [Removes workspaces whose work has landed](#clean-up-landed-workspaces). |
| `pr-guard run --config FILE HANDLE PROGRAM [ARG...]` | [Runs a program while it holds the lock of a workspace](#run-a-program-in-a-workspace). |
| `pr-guard backend --config FILE` | Answers one request as the [built-in backend](#built-in-backend). pr-guard starts it itself. |

`mcp`, `read`, `doctor` and `tools` also accept [`--backend PATH`](#backend) or
[`--config FILE`](#built-in-backend), not both.

`version` prints:

```json
{"contract_version":1,"name":"pr-guard","version":"X.Y.Z"}
```

`X.Y.Z` stands for the version of your program, for example of a release. A build
from a checkout reports the version that Go derives from Git, or `dev` without one.

## Backend

By default, a synthetic example answers every read. To use your own
[backend program](contract.md#backend-programs), put `--backend` and its path
after the command:

```sh
printf '%s\n' '{}' | ./pr-guard read --backend /usr/local/bin/my-backend lanes
```

This option is supported on Linux and macOS. The path must be absolute and lead
to a regular file. Otherwise the command fails before it reads any input, saying
whether the path is not absolute, cannot be found or read, or is not a regular
file (without repeating the path). No
environment variable or request can set the path. Anyone who can edit the
configuration of your MCP client can change it, so protect that file from the
clients that use it.

With `--backend` or `--config`, `mcp`, `read`, `doctor` and `tools` also accept
`--max-programs N` (2 to 128, default 16) and `--max-waits N` (1 to 127, default 8,
strictly less than `max_programs`) once each, as two arguments. With `--config`,
these flags override `max_programs` and `max_waits` from the configuration file.

If a request to the program fails, the adapter writes
[one line with the cause](contract.md#backend-programs) to stderr. With `mcp`,
look where your MCP client keeps the stderr of its servers.

With a program, `mcp` also offers the [workspace tools](contract.md#workspace-operations)
`prepare`, `claim`, `preview`, `publish`, `hold`, `release_hold`, `refresh`, `resolve`
and `retire`. All except `preview` change something, so choose the program with care.
`tools --backend` lists them without starting the program. All of them appear, also if
the program supports only reads. Such a program refuses them with `backend_unavailable`.

The program does not get your environment: `HOME` and tokens are missing, so a tool such
as `gh` is not logged in. Set what it needs in a
[wrapper script](contract.md#backend-programs). If a read is `refused` or `uncertain`
and you do not know why, run the program by hand in a similar environment. You then
see its stderr:

```sh
(cd / && printf '%s\n' '{"version":1,"operation":"status","arguments":{"pull_request":7}}' |
  env -i PATH=/usr/local/bin:/usr/bin:/bin /usr/local/bin/my-backend)
```

## Built-in backend

`--config FILE` selects the built-in backend. **It is experimental.** It reads the Forgejo
server or [github.com](#github), as its [configuration file](#configuration-file) says,
and it creates, lists, claims and previews [workspaces](#workspaces) for Forgejo
repositories, [publishes](#publish) from them, [refreshes](#refresh) them,
[resolves](#resolve) a conflict, [holds](#holds) their pull requests and
[retires](#retire) them. It needs Forgejo 17 or later. GitHub
Enterprise Server is not supported. The plan is in
[#106](https://github.com/mikomiel/pr-guard/issues/106). To set it up, follow the [quick
start](quick-start.md).

```sh
printf '%s\n' '{}' | ./pr-guard read --config /etc/pr-guard/config.toml lanes
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["sample"],"lanes":[]}}
```

| Operation | Answer of the built-in backend |
| --- | --- |
| `lanes` | The configured aliases, or only the one that the request names, and the [workspaces](#workspaces). It contacts no forge. |
| `workflow_status` | `state` (`open`, `closed` or `merged`), `draft`, [`findings`](#review-findings) and [`next_step`](#next-step). |
| `publish_requirements` | The [`required_checks`](#configuration-file) of the repository. The list can be empty. |
| `status` | The result of the [required checks](#required-checks). |
| `ci_status` | The current result of each check of the head, and `pending` for a required name without one. On Forgejo, also [`run`, `attempt` and `excerpt`](#runs-and-log-excerpts). |
| `wait_event` | [`ci_completed`](#waiting) on Forgejo, [`settled`](#waiting) or `timeout`. |

Every other operation, except [`prepare`, `claim`, `preview`](#workspaces),
[`publish`](#publish), [`refresh`](#refresh), [`resolve`](#resolve),
[`hold` and `release_hold`](#holds) and [`retire`](#retire), is `refused` with
`backend_unavailable` and has no effect.

```sh
printf '%s\n' '{"pull_request":7}' | ./pr-guard read --config /etc/pr-guard/config.toml workflow_status
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"0123456789abcdef0123456789abcdef01234567","state":"open","draft":false}}
```

Each request except [`wait_event`](#waiting) reads the pull request once and answers
about that `head`, which can change right after. A `ci_status` reply over 1 MiB, which takes thousands of checks, ends as
`uncertain`. A pull request that the forge closed after its content landed in another
way is `closed`, not `merged`.

The reads of a pull request and `prepare` need [`[forge]`](#forge), and each such
request reads the token:

| Refusal | When |
| --- | --- |
| `not_found`, field `repository` | No entry has the alias. |
| `invalid_request` with `missing_field`, field `repository` | The request names no repository, and the file does not have exactly one. `prepare` always needs the name. |
| `not_found`, field `pull_request` | The forge finds no pull request with this number, or the number is an issue. A forge also answers so for a repository that the token cannot see. |
| `backend_unavailable` | No `[forge]`, no token, a rejected token or a missing permission, a rate limit, a renamed repository on GitHub, a forge that cannot be reached, an answer that is not valid, or more than 4 minutes for a read. No request is sent again after a rate limit, also not by a [wait](#waiting). |

This option is supported on Linux and macOS. `FILE` must be the absolute path of a
regular file, otherwise the command fails before it reads any input. Each backend
process reads the file again. If it cannot use the file, every operation is `refused`
with `backend_unavailable`. Only the operator sets the option, in the command or in
the configuration of the MCP client.

For each request, pr-guard starts its own executable as
`pr-guard backend --config FILE`. The new process is a
[backend program](contract.md#backend-programs): the same time limits, size limits,
environment and process group stop apply. If you replace the executable file at the
same path, the next request starts the new one. Restart the MCP server after an
upgrade that moves the executable or points a symlink to another file. You do not need
to run `backend` yourself. It is listed here because you can see it among the
processes, and you can try it with one request on stdin.

With `--config`, `mcp` offers only the [workspace tools](contract.md#workspace-operations)
that the built-in backend implements: `prepare`, `claim`, `preview`, `publish`, `refresh`,
`resolve`, `hold`, `release_hold` and `retire`. `publish`, `refresh` and `resolve` appear
only if at least one repository has a [`secret_scan`](#checks), also `"off"`, because
they can push. `mcp` reads the file for this once, when it starts, so restart it after
your first `secret_scan` or after changing `max_programs` or `max_waits`. The others appear also without [`forge.hold_label`](#forge), and
`hold` and `release_hold` are then refused. `doctor` reports `backend` as `program`. Its
`ok` shows that the backend process answers, not that a forge works.

### Workspaces

This part is **experimental**. `prepare` makes a Git worktree below `workspace_dir`,
detached at the tip of `target_branch`, from a private clone below `state_dir`. The
agent can edit its files. `lanes` lists the workspaces of the `principal`, `claim`
makes a connection the holder of one, `preview` [reports its changes](#preview-the-changes),
`publish` [commits and pushes them](#publish), `refresh`
[brings in the target branch](#refresh), `resolve` [ends a held conflict](#resolve) and
`retire` [removes it](#retire).

- `prepare` needs [`[forge]`](#forge) with `kind = "forgejo"`, `state_dir`,
  `workspace_dir` and `principal`. With GitHub, `prepare`, `claim`, `preview`, `publish`,
  `refresh`, `resolve` and `retire` are always refused. It fetches with the read token.
  With `mcp`, `git` must be in `/usr/local/bin`, `/usr/bin` or `/bin`.
- `claim` and `lanes` need `state_dir` and `principal`. Without `state_dir`, `lanes`
  lists no workspace. With `state_dir` and no `principal`, `lanes` and therefore
  [`doctor`](#doctor) are refused.
- The [holder and lease](contract.md#holder-and-lease) rules apply, with a lease of 30
  minutes. When an MCP connection ends, its leases end too.
- `claim` and `preview` first settle an
  [unfinished publication](contract.md#an-unfinished-publication), for at most 30
  seconds. They push nothing and make no commit. They can update the index of the
  workspace. What they cannot read or prove stays unfinished, also a commit that `HEAD`
  does not have any more, and neither fails for it. They read the forge first, so a slow
  forge does not block another request. To settle, they need `[forge]`, the read token
  and `workspace_dir`. `lanes` settles nothing.
- `lanes` leaves `path` out if the directory is no longer the worktree that was made.
  It lists a workspace also after its repository has left the configuration file.
- `lanes` shows `pull_request` and `head` as the last `publish` or `refresh` with the
  outcome `ok` proved them. It does not ask the forge, so both can be old.
- One record that cannot be read, such as a damaged one, makes `lanes` fail as a whole:
  it is refused and lists nothing, also no other workspace. The `pr-guard: backend:` line
  names the record.
- Each workspace's `.git` file points to `state_dir/clones/<alias>.git/worktrees/<handle>`,
  so a sandboxed agent needs its repository's `workspace_dir` and the corresponding
  clone/worktree Git metadata reachable, without exposing other repositories' workspace roots.

After a `prepare` with an uncertain result, look at `lanes`. An unfinished preparation
is listed with `unresolved` `true` and no `path`. No request continues it, and
`retire` answers `unresolved`, so
[remove it by hand](#remove-a-workspace-by-hand). A `prepare` that still runs is listed
with `unresolved` `false` and no `path`.

Each workspace counts against `max_workspaces`, also an `unresolved` one, which a
failed `prepare` can leave. At the limit, [retire](#retire) a workspace or raise the
value. `retire` does not end an unfinished preparation.

With `kind = "forgejo"`, when `prepare` or `claim` answers `backend_unavailable` or an
uncertain result, the backend writes a line that starts with `pr-guard: backend:` to its
stderr, without paths, addresses or tokens. `mcp` and `read` discard it. `doctor` shows
it for `lanes`, but does not send `prepare`. To see the line for `prepare`, send the
request to [`backend`](#built-in-backend) yourself, with a `session` of your choice:

```sh
printf '%s\n' '{"version":1,"session":"by-hand","operation":"prepare","arguments":{"repository":"sample"}}' |
  pr-guard backend --config /etc/pr-guard/config.toml
```

If this succeeds, it makes a workspace.

#### Preview the changes

[`preview`](contract.md#preview) needs `state_dir`, `workspace_dir` and `principal`.
It changes nothing on the forge, and nothing in the workspace or the private clone unless it
settles an [unfinished publication](#workspaces). A report to the
holder renews its lease, except while a [`run`](#run-a-program-in-a-workspace) or a write
uses the workspace. No other connection can claim it then.

- `tip` is the commit of the forge branch that has the name of the handle, or `absent`.
  To read it, `preview` needs `[forge]` and the read token, and waits at most 30
  seconds. Without an answer, the report has no `tip`.
- `requirements` has each name of `checks` of the repository as `missing`, because
  `preview` runs no [check](#checks). Without such names it is empty. It includes any
  `inputs` declared in `[[repositories.inputs]]` (and omits `inputs` when none are
  declared). A repository that is no longer configured gives `backend_unavailable`.
- Commit nothing by hand in a workspace: `publish` and `refresh` then answer
  `requirements_not_met`, also after a checkout or a merge by hand. `changes` compares with
  `HEAD`, so it does not show what is in that commit. The first of the `requirements` is
  then `failed` and names the commit. It names no command that undoes it, because the clone
  cannot tell where a commit comes from. Ask the operator, or give the commit up with
  [`discard`](#discard-the-work). A commit that `publish` or `refresh` made is not a commit
  by hand.
- A nested repository, such as one that `git init` made in a directory, is reported: each
  of its files is a `??` change, and its `.git` is one more. Git does not look into it, so
  this includes the files that your `.gitignore` names. If the directory itself is
  ignored, nothing in it is reported. The `snapshot` covers also every file in that
  `.git`. While there is a reported one, `publish` makes no commit and names it.
- A change that cannot be reported, for example a submodule or Git LFS content, refuses
  the whole preview with `requirements_not_met` and a problem. So do a report over the
  1 MiB limit of a reply and a directory that is no longer the worktree. An existing
  `index.lock` gives `busy`, and an unfinished `prepare` or an interrupted `retire` gives
  `unresolved`.

#### Publish

[`publish`](contract.md#publication) commits the named paths of a workspace, pushes the
commit to the branch that has the name of the handle, never forced, and opens a pull
request if there is none. It needs what `preview` needs, a
[`forge.write_token`](#forge) and a [choice about the secret scan](#checks). It reads
the write token shortly before a write; a call that then finds nothing to write can have
read it too.

On Forgejo, `write_token` needs the scope `write:repository` for `publish`. Reads,
`prepare` and `preview` need `read:repository` for `token`. This is tested with Forgejo
17.0.5. A complete configuration for writes, where `secrets` is a command like the
[example check](#checks):

```toml
version = 1
state_dir = "/var/lib/pr-guard"
workspace_dir = "/var/lib/pr-guard-work"
principal = "agent"

[forge]
kind = "forgejo"
url = "https://forge.example"
token = { file = "/etc/pr-guard/token" }
write_token = { file = "/etc/pr-guard/write-token" }

[[checks]]
name = "secrets"
command = ["/usr/local/bin/scan"]

[[repositories]]
alias = "sample"
repository = "owner/name"
checks = ["secrets"]
secret_scan = "secrets"
```

- Author and committer are the `principal`, with the address
  `<principal>@pr-guard.invalid`. The commit message is the title, with the body below it.
  No commit hook of the repository runs, and the commit is not signed.
- The title has at most 255 bytes. Any `inputs` declared in `[[repositories.inputs]]`
  are validated for name, type and required values.
- With a [text command](#text-command), the command writes the message, the title and
  the description, and writes the description again for each new head.
- Every [check](#checks) runs once before the commit becomes the `HEAD` of the
  workspace, and a normal `publish` reuses that verdict for the push. `secret_scan` also
  judges the title and the body.
- A request that did not end can be repeated with the same values, while nothing in the
  workspace changes. Empty `paths` push the recorded commit and open the missing pull
  request. Neither makes a second commit. With empty `paths`, leave out `title`, `body`
  and `inputs`.
- A push can be refused, for example by branch protection, or because `write_token` or
  its account may not write to the repository. The reply is then `refused` with
  `requirements_not_met`, and a problem says what to check. The commit stays in the
  workspace and the publication is unfinished. Remove the cause, then publish with
  empty `paths`. A second problem names the `git reset --soft` that undoes the commit.
- pr-guard says `refused` only for a 401 or 403 before it sends anything, or if the
  server refuses the branch and the branch has not changed. A push without a confirmed
  end is `uncertain`. The reply never has the words of the server.
- If no pull request from the branch of the workspace is open, but one is closed or
  merged, a new change or finishing a recorded commit is refused with
  `pull_request_closed`, without pushing or opening another pull request.
  Prepare a new workspace and copy the changes into it. If a person has opened another
  pull request from the same branch, publishing goes on.
- An interrupted retry reruns the checks on the recorded commit before the push. If a
  check refuses it, empty `paths` get the same refusal. A problem names the
  `git reset --soft` that undoes the commit and keeps the files. Change them, preview and
  publish again.
- If the remote branch has commits that the workspace does not have, `publish` does not
  merge them. [`refresh`](#refresh) takes them over, but not with uncommitted changes.

- Empty `paths` without a record of a publication are refused, also if the pull request
  is open.

Not yet:

- Without a [text command](#text-command), a later `publish` does not fill in a
  description that the forge lost during an interrupted create.

#### Refresh

[`refresh`](contract.md#refresh-and-resolve) brings the current target branch into a
workspace. It never rebases and never forces. It needs what `preview` needs, a read token
and a [choice about the secret scan](#checks), and a [`forge.write_token`](#forge) only
when it pushes.

- It pushes only a branch that exists, so it creates no branch and no pull request.
  Without a remote branch, a fast-forward keeps your uncommitted files.
- A merge has the `principal` as author and committer. Every [check](#checks) judges the
  new commits before the workspace changes. A commit that an interrupted `publish` left
  in the workspace is pushed only after the same checks.
- With a [text command](#text-command), a push also replaces the description of the open
  pull request. The title stays.
- A conflict between commits gives `resolving`: the files of the workspace hold the
  merge, with markers in text conflicts, and `HEAD` does not move. A file that has a
  directory or another type in its place has the name `path~commit`. Until
  [`resolve`](#resolve) ends the merge, the workspace is `unresolved`. A repeat returns
  the same merge.
- If the target branch has moved, `refresh` moves the held merge to the new tip. Edits
  are kept for files whose merge inputs have not changed, also unfinished ones and
  deletions; send `keep` again if a file needs it.
- A file whose input changed gets the new merge result and is in `paths` again (also if
  Git could merge it alone or it was not in conflict before): edit it, delete it, or name
  it in `keep`.
- Earlier resolutions stay in the private clone, as trees below
  `refs/pr-guard/resolution/<handle>/`. pr-guard never pushes these refs, and both
  [`retire`](#retire) and [`cleanup`](#clean-up-landed-workspaces) delete them when
  removing a workspace. To read one, run
  `git for-each-ref refs/pr-guard/resolution/<handle>` and `git show <ref>:<path>`.
- That move is refused with `requirements_not_met` and changes nothing if there are
  several merge bases, if an edited file is above 100 MiB, if an edited file collides
  with a directory of the new merge or is a `path~commit` that the new merge no longer
  has, if no conflict is left, or if the remote branch has commits that the merge does
  not have. Save your edits, abort, then refresh again.
- If that move was stopped, only `refresh` ends it. A file that has changed since then can
  be newer work, so `refresh` changes nothing: `local_changes`. Save your change. Then run
  `git restore --source=refs/pr-guard/merge/<handle>:old --staged --worktree -- <file>`,
  or remove the file, also from the index, if that tree does not have it. The tree has
  your edits from before the move.
- `conflicted` lists `paths` and changes nothing: uncommitted changes of tracked files
  are where the target branch changes them.
- `refused` with `local_changes`: the workspace has a remote branch and uncommitted
  changes, or an ignored or untracked file is where the target branch has one.
- After an uncertain result or a lost reply, call `refresh` again. Until its push is
  confirmed, `lanes` and `claim` show the workspace as `unresolved`, and only `refresh`
  or `publish` changes that. A `publish` of new changes on top pushes the merge too.
  `refresh` first finishes an interrupted merge, also if the pull request has closed
  since. If it cannot do that safely, it is `refused` with `unresolved`: ask the operator.

#### Resolve

[`resolve`](contract.md#refresh-and-resolve) ends the merge that `refresh` holds. Edit the
files, then call `complete`. It commits the files of the merge as they are on disk, with
`HEAD` and the target branch as parents, and then delivers the commit as
[`refresh`](#refresh) does: checks and secret scan, push if the workspace has a remote
branch, and the text command.

- A conflict that is left is `requirements_not_met`, and `problems` names the file:
  conflict markers, a file in conflict that is unchanged and not in `keep`, a name in
  `keep` that is not in conflict, or a name `path~commit` that Git has made. Delete that
  file, after you have saved what you need of it. To keep it, move it to `path` in place
  of the directory. A submodule in conflict can only be kept or removed. A file in
  conflict above 100 MiB can only be removed.
- If the target branch has moved, `complete` is `stale_revision`: call `refresh`. If the
  remote branch has commits that the merge does not have, abort, then refresh again.
- A refusal changes nothing. After an uncertain result, call `refresh`.
- After the pull request has closed, only `abort` ends a held merge.
- `abort` brings back `HEAD`, index and files as before the merge. It gives up every edit
  in the files of the merge and reads nothing from the forge.
- If another file has changed, or a new file exists that Git does not ignore, `complete`
  and `abort` change nothing: `local_changes`. Undo or move that change. The merged
  `.gitignore` counts, so a file that was ignored before can be such a new file. The same
  holds for an ignored file where `abort` has to restore a file.
- After an uncertain result or a lost reply, call `abort` again. `requirements_not_met`
  then says that no merge is held.
- If an `abort` was stopped while it wrote, `refresh` first finishes it and then merges
  again. If you have since edited a restored file or staged a file of the merge, `refresh`
  and `abort` change nothing: `local_changes`. Save your change and undo it, also in the
  index.
- Do not commit during a held merge. After a commit by hand, `refresh` and `resolve` are
  refused and name no command that undoes it: ask the operator.

#### Holds

[`hold` and `release_hold`](contract.md#holds) work on Forgejo with
[`forge.hold_label`](#forge). They need what `preview` needs and a
[`forge.write_token`](#forge). Without one of these they are refused with
`backend_unavailable`. So are they with GitHub.

- All holds of a pull request share this one label. Create it in each repository first.
  A label whose name has a `%` or a `.` or `..` part, or an exclusive label with a `/`,
  is refused.
- pr-guard records each hold, with its owner and an ID that it never uses again, below
  [`state_dir`](#state-directory). Every installation that writes with one account of
  the forge must share this directory. Otherwise one of them can remove a label that
  another one still needs.
- The label counts as a hold of another owner if pr-guard did not add it: a person or
  another program added it, or added it again. pr-guard does not remove it then. So
  is it if the state directory is lost: a person has to remove the label.
  pr-guard tells its own additions by the account. So give pr-guard an account of its
  own if it offers holds: a label that a person or another program adds with that
  account, while `hold` runs or after a label request with an unknown result, counts as
  that of pr-guard. For a release request that arrives late, see the limit in
  [Holds](contract.md#holds).
- `hold` and `release_hold` use the issue routes of Forgejo. So the read token also
  needs the scope `read:issue` and the write token `write:issue`, besides what they need
  for other work. Tested on Forgejo 17.0.5: they work with `read:repository` and
  `read:issue` on the read token and `write:issue` on the write token.
- A label request that arrives after its hold was released counts as a hold of another
  owner: `release_hold` keeps that label, and a person has to remove it. If it arrives
  while a new hold is placed, it is the label of the new hold and goes with it.
- If pr-guard cannot read the labels and their whole history, it assumes a hold.
  `release_hold` is then refused or `uncertain`, and keeps the label. A history that is
  too long for pr-guard stays unreadable: a person has to remove the label.
- While a hold exists, do not change the account of the write token or the `repository`
  of its alias. Otherwise a person has to remove the label.
- Do not change `hold_label` or delete that label on the forge while a hold exists.
  pr-guard finds a hold by the events of the label. Without them, `hold` and
  `release_hold` are refused for everyone on each pull request with a recorded hold, and
  its owner gets no `release_hold` step. After a change of `hold_label`, set the old name
  again, release the holds, then change it. Forgejo deletes the events with a label, so
  a new label of the same name does not help. Then remove the record of the pull request,
  while no `hold` or `release_hold` runs, and its label by hand. This drops all its
  holds. The record is `holds/p-<sum>.json` below `state_dir`, where this prints
  `<sum>`, with `owner/name` in lowercase:

  ```sh
  printf '%s' 'owner/name#1' | shasum -a 256 | cut -c1-32
  ```

- Each new hold posts one comment on the pull request. The comment contains the
  `reason`, if there is one. `secret_scan` judges the reason first, as `files/reason`,
  so a `reason` needs a [choice about the secret scan](#checks). If the forge does not
  confirm the comment, the outcome is `uncertain` and the label stays. Repeat the
  request. The forge can notify people whom the reason mentions.
- A workspace with an unfinished write refuses both with `unresolved`. Finish an
  unfinished publication with `publish`, an interrupted refresh with `refresh` and a held
  merge with [`resolve`](#resolve) first.
- What keeps a held pull request from being merged is your setup: the merge queue or
  the people who merge must respect the label.

#### Retire

[`retire`](contract.md#retire) removes a workspace: its directory, its entry in the
private clone, its [saved edits](#refresh) and its record. It needs `[forge]` with the read token, `state_dir`,
`workspace_dir` and `principal`, and Git to be done with the workspace. It needs a write
token only to [delete the remote branch](#delete-the-remote-branch), which is off by default.

It removes nothing, and says why, while:

- a pull request from the branch of the workspace is open, into any branch, or the pull
  requests cannot be read;
- a merge, rebase or pick is not finished;
- there are uncommitted changes, also ones that `git status` hides, unless you
  [discard](#discard-the-work) them;
- without `discard`, a commit exists only in this workspace: it has not landed in the
  target branch, and neither the remote branch of the workspace nor a ref of the private
  clone has it. This includes commits that only a reflog of the workspace, its
  `ORIG_HEAD`, its `BISECT_HEAD` or its record names. What only `FETCH_HEAD` names does
  not count;
- there is an ignored file, also with `discard`, that
  [`recreatable`](#files-that-can-be-created-again) does not cover. Move or delete it;
- there is a submodule repository;
- a program has its working directory or an open file in the workspace, or pr-guard
  cannot tell: `busy`, see [the limits of this check](../SECURITY.md).

`kept` names the archive of `discard`, the remote branch and the refs of the private
clone that have commits of this workspace which are not in the target branch, also only
the earlier ones. All workspaces of a
repository share one stash, so `kept` names `refs/stash` as long as it exists, also if
the work there is from another workspace. Before it removes anything, pr-guard also writes this list, also an empty one,
to `retired/<handle>.json` below `state_dir`, where it stays.

A commit that is made while `retire` runs stops it, or stays reachable. If `retire` is
interrupted, `lanes` shows the workspace as `unresolved`, and the same request finishes
it or, before the last check, decides again and can leave the workspace whole. Until then,
keep `workspace_dir` as it was: with another directory, the answer is `uncertain`.

A `refresh` that was interrupted during its merge gives `unresolved`. Only `refresh` ends
it, `discard` does not: call `refresh` again, also if the pull request has closed. It
finishes the merge. While its push is not confirmed, `retire` without `discard` also gives
`unresolved`, unless the merge is on the remote branch or has landed in the target branch.
`refresh` confirms the push. If the pull request has closed, it no longer pushes, so give
the merge up with `discard`.

A merge with conflicts that `refresh` holds also gives `unresolved`, and `discard` does not
end it either. End it with [`resolve`](#resolve): `complete`, or `abort` to give it up. After
the pull request has closed, only `abort` works. Then call `retire` again.

Without `discard`, an unfinished publication gives `unresolved`, unless its commit is on
the remote branch or has landed in the target branch. Finish it with `publish` first. If
the pull request of the workspace has already closed and none is open, `publish` refuses to
push or open a new pull request, so give the unpushed commit up with `discard` (or run
`git reset --soft` to its parent and call `publish` with empty `paths`; resetting leaves
the unpushed commit in the workspace reflog, so retiring without publishing still requires
`discard`). That
holds also if you have moved `HEAD` away from the commit: `publish` with empty `paths` then
closes the publication without it. If Git no longer has the recorded commit, and neither
branch brings it back, `publish` answers `unresolved`, `claim` and `preview` still work,
and `retire` removes the workspace only with `discard`.

##### Delete the remote branch

With `delete_landed_branch = true` in a [repository](#configuration-file), `retire` also
deletes the remote branch of the workspace, after the files and only if:

- the server confirmed that `publish` created it, which a lost reply can prevent;
- its work [has landed](contract.md#retire) in the target branch;
- no open pull request has it as head or base.

Right before the deletion, also in a repeat, pr-guard fetches the target branch, proves again
that the work has landed, and reads the tip and the pull requests. The deletion names the
proven commit. pr-guard does not see what changes after these reads. A branch that has moved,
or whose work is no longer proven, stays, and `kept` names it. If the forge refuses, the branch stays and `retire`
succeeds. If the target branch or all pull requests cannot be read, `retire` is refused, or `uncertain` after
the files are gone. Then, and after a lost reply, repeat the request.

##### Files that can be created again

`recreatable` of a [repository](#configuration-file) lists ignored files and directories
that `retire` deletes with the workspace, for example:

```toml
recreatable = ["node_modules", "build/out"]
```

An entry without `/` is a name at any depth. An entry with `/` is a path from the root of
the workspace. Each entry also covers everything below it. There are no wildcards, and the
case counts. No archive has these files, also with `discard`.

The setting is only for files that Git ignores. Tracked, changed and untracked files stay
work, also in a listed directory. These stop the removal although they are listed:

- an ignored file with the [name of a credential file](#discard-the-work). Inside a
  `recreatable` entry, a regular `.pem` file of at most 2 MiB is allowed when it contains
  only valid X.509 `CERTIFICATE` or `PUBLIC KEY` PEM blocks (without PEM headers), with
  optional blank lines, `#` comments, or printable ASCII CA bundle headers followed by `===`
  underlines (such as `certifi/cacert.pem` in a Python environment). Symlinks, special
  files, malformed or non-PEM `.pem` files, private keys (`.key`, `PRIVATE KEY` PEMs,
  `.p12`, `.pfx`), `.env` files, and other credential names still stop the removal;
- a nested Git repository, which can have work of its own. pr-guard knows it by its
  `.git`, so it does not find a bare repository;
- a directory that pr-guard cannot read, or that its owner may not write.

A link is deleted, and what it points to stays and is not looked at.

##### Discard the work

`discard` is the `snapshot` of a [`preview`](#preview-the-changes). If the workspace or
the remote branch changed since, the answer is `stale_revision`. The snapshot also covers a
commit that was [made by hand](#preview-the-changes). `changes` does not show what is in it,
so look at the commit first. The archive gets it if it exists only in the workspace.

Before it removes the workspace, pr-guard writes an archive to
`archives/<name>.tar` below `state_dir`, readable only by its account. `kept` names it
with the kind `archive`. It has:

- the changed and untracked files with their modes and links, also all files of nested
  repositories and their `.git` directories;
- the index, and the deleted files;
- the commits that exist only in the workspace, also those of an unfinished publication
  and of the last `refresh`. `kept` also names a recorded commit of these, if it is not
  `HEAD`.
  `refs/stash` is shared by all workspaces, so it stays in the clone and is not archived.

Nothing is removed if:

- a file has the name of a credential file, such as `.env`, `id_rsa` or `*.pem`; the
  templates `.env.example`, `.env.sample` and `.env.template` do not count. The problem
  names the file and says where it is: a changed or untracked file, to move or delete; a
  version in the index, to take out with `git restore --staged`; or a commit that only
  the workspace has, also in its reflog, for which you
  [remove the workspace by hand](#remove-a-workspace-by-hand). A version that the target
  branch or the remote branch has at the same path does not count in the index, and
  commits of the remote branch do not count;
- a nested repository keeps a part of itself elsewhere: its `.git` is a file or a link,
  as a linked worktree has it, or has a link, `commondir` or `objects/info/alternates`
  inside. Move or remove it;
- the [`secret_scan`](#checks) refuses a file or a commit: `requirements_not_met`, and
  the problem names a file, or a commit by its ID. If none is refused alone, it says
  `the files together` or `the commits together`. Without a choice about the scan, `discard` gives
  `backend_unavailable`. The scan sees a compressed file as it is, for example the Git
  objects of a nested repository, so it finds nothing inside. It takes at most 10000
  files and 64 MiB: with the scan on, you cannot discard more than that;
- the archive would be larger than `archive_limit_mb`, or cannot be written completely.

An archive expires after `archive_days`, but only a later `retire`, of any workspace,
removes it. `archive_limit_mb` limits one archive, nothing limits all of them together.
A kill during the write can leave an unfinished `.tmp` file, which expires the same way.
The archive of an interrupted `retire` stays until a repeat finishes that request,
and its days start again then. While a record cannot be read, no archive is removed.

##### Read an archive

No command of pr-guard restores an archive. Copy the file to a place of your own, and
treat its content as you treat the agent that made it: do not run Git or anything else
inside a restored nested repository before you have read its `.git/config` and hooks.
`tar -xOf "$ARCHIVE" manifest.json` shows the workspace, the base commit and the
`commits`, which you can read with `git log` after these commands. Run them in an empty
directory. `REMOTE` is a clone URL or path of the repository, whose clone must still have
the base commit, and `ARCHIVE` the absolute path of the file:

```sh
set -e
git clone --quiet --no-checkout "$REMOTE" restored
cd restored
tar -xf "$ARCHIVE" -C .git objects
# The empty tree as the source of attributes: files come back byte for byte.
git --attr-source=4b825dc642cb6eb9a060e54bf8d69288fbee4904 -c core.autocrlf=false \
	checkout --quiet --detach "$(tar -xOf "$ARCHIVE" head)"
tar -xOf "$ARCHIVE" index | git update-index -z --index-info
tar -xOf "$ARCHIVE" deleted | xargs -0 rm -f --
find . -mindepth 1 ! -path './.git' ! -path './.git/*' -type d -empty -delete
tar -xf "$ARCHIVE" --strip-components=1 files
git fsck --no-dangling >/dev/null
```

The commands need `tar`, `xargs` and Git 2.41 or later. Empty directories are not
saved: if Git does not accept a restored nested repository, run `git init` in it.

#### Clean up landed workspaces

`cleanup` removes every workspace of `principal` whose work is proven landed in
its target branch, using the same removal route and checks as [`retire`](#retire):

```sh
pr-guard cleanup --config /etc/pr-guard/config.toml [--unstarted-max-age-seconds SECONDS]
```

The command is for the operator. It is not an MCP tool, and no client can run it
through pr-guard. It needs `[forge]` with `kind = "forgejo"`, the read token,
`state_dir`, `workspace_dir` and `principal`, Linux or macOS, and the account of
the MCP server. There is no force or discard option. When `delete_landed_branch = true`
and `forge.write_token` is set, `cleanup` lazily reads `write_token` on the first
deletion and deletes the landed remote branch (including on crash recovery) unless
an open pull request uses it as head or base; a forge refusal leaves the branch and
notes it in `kept`.

`cleanup` runs local workspace checks before contacting the forge, shares one
target-branch fetch per repository per sweep (re-fetching before committing
removal of a workspace checked against a cached tip), skips remote branch and
pull-request reads when `HEAD` has not landed, and prunes unreachable objects
older than 24 hours in each private bare clone at most once per 24 hours (unless
a linked worktree has an unfinished Git operation). With
`--unstarted-max-age-seconds N` (`1` to `315360000`), it also removes clean
abandoned unstarted workspaces at least `N` seconds old whose remote branch is
absent, with no open pull request and no extra commits beyond `Base`.

By default, it removes a workspace only when it has at least one commit of its own that
has landed in `target_branch` (as an ancestor or with the same result), and when any
commits on the remote branch of the workspace ahead of `HEAD` have landed too (with
`--unstarted-max-age-seconds N`, it also removes clean abandoned unstarted workspaces
at least `N` seconds old that have no own commits, remote branch or open pull request).
An unlanded commit that a ref of the private clone still holds (for example, an
earlier commit saved on a branch in the clone, or `refs/stash`) does not keep
the workspace once `HEAD` and the remote branch have landed; nothing is lost and
`kept` names that ref, just like `retire`. It deletes ignored files listed in
[`recreatable`](#files-that-can-be-created-again) and writes
`retired/<handle>.json` below `state_dir`, just like `retire`.

It keeps a workspace when:

- it has no commit of its own (unless `--unstarted-max-age-seconds` applies), or its
  work has not landed in `target_branch`;
- it has uncommitted changes (including ones that `git status` hides), a commit
  that exists only in this workspace (not in `target_branch`, on its remote branch,
  or in a ref of the private clone, including commits named only by its reflog,
  `ORIG_HEAD`, `BISECT_HEAD` or record), non-recreatable ignored files, a
  submodule repository, or an unfinished merge, rebase or pick;
- a connection holds a live lease, or a write or program holds its lock;
- an earlier `prepare`, `publish`, `refresh` or `retire` is unresolved, or a
  merge with conflicts is held;
- a pull request from its branch is open, into any branch;
- a program uses its files, or pr-guard cannot tell (see
  [the limits of this check](../SECURITY.md));
- it belongs to another principal;
- Git, the workspace record, the forge or a complete pull request list cannot be
  read, or its repository is no longer configured.

Each workspace is locked, read again and checked before removal, and checked again
under its lock after moving the directory out of place. If a run is killed, run
`cleanup` again to finish an interrupted cleanup removal or restore the workspace
and decide again. Once cleanup has committed deletion by moving a verified clean
landed workspace to `.<handle>.removing`, recovery finishes removing it even if a new
lease was acquired in between. An interrupted `retire` stays unresolved and is left for
`retire`.

`cleanup` writes JSON to stdout with `outcome`, `removed` (each removed
workspace with `repository`, `handle` and `kept`), `kept` (each kept
workspace with `handle`, `repository`, `reason` and, when a check or removal
failed, `failed: true`), and `pruned_clones` (repository aliases pruned during
this run, omitted when empty). A failure on one workspace or clone does not hide
the results of the others. It exits with 0 when every workspace was removed or
safely kept, 2 for invalid arguments, 3 when the configuration, token or
directories cannot be used, 4 (`outcome: "uncertain"`) when at least one
workspace or clone failed to be checked, removed or pruned, and 130 when canceled.

#### Run a program in a workspace

An agent can start another program, for example a second coding agent, that still edits a
workspace after the agent's connection has ended. Start such a program with `run`, so
no other connection can claim or write to the workspace while it works:

```sh
pr-guard run --config /etc/pr-guard/config.toml work-example /usr/local/bin/second-agent --its-option
```

The command is for the operator. It is no MCP tool, and no client can start it through
pr-guard. It needs `state_dir`, `workspace_dir` and `principal`, Linux or macOS, and the
account of the MCP server.

`PROGRAM` is an absolute path. No shell runs it, and it gets everything after its path
unchanged. It starts in the workspace directory with your environment, terminal and
rights. pr-guard reads no token and sets no token for it, but the program can read what
your account can, also the token files. The agent can write every file of the workspace
and the Git configuration of its clone, so Git in this directory can run a program that
the agent has set. `run` is not a sandbox.

`run` does not start in a workspace that holds a merge. A program can commit or change
the index there, and then `abort` could not bring back what was there. End the merge with
[`resolve`](#resolve) first.

While it runs, `claim` and every write to this workspace get `busy`, also after the
lease has ended. `run` changes no holder, lease or record. If the connection of the
holder ends during this time, its lease is not released and ends by itself.

The program gets the lock as an open file, descriptor 3, and its child processes
inherit it. The lock is held until `run`, the program and every child that keeps this
file have ended, also if `run` or its parent is killed. **A child that closes the files
it inherited loses the lock**, and many tools close them in the programs that they start.
After `run` has ended, nothing protects the work of such a child. A child in the
background that keeps the file holds the lock after `run` has ended: the workspace stays
`busy` until it ends.

`run` ends with the exit code of the program, or with 128 plus the number of the signal
that ended it. It passes `SIGTERM` and `SIGHUP` on to the program. `Ctrl+C` and `Ctrl+\`
of a terminal reach the program directly, and `run` waits for it. A `SIGINT` or `SIGHUP`
that was ignored when `run` started stays ignored in the program, as for a background job of
a script or under `nohup`. An ignored `SIGQUIT` or `SIGTERM` does not: the program gets the
default action. If it does not start
the program, it writes one `pr-guard:` line to stderr. It exits with 2 for a wrong
command and otherwise with 3, for example if a write is running, another program holds
the lock, the handle is unknown, the workspace holds a merge or it has no complete
directory.

#### Keep the Git configuration

All workspaces of a repository share the configuration of its private clone. After a
command that writes it, such as `git config` or `git remote add`, `prepare` refuses
the repository and `preview` each of its workspaces with `backend_unavailable`. The
problem of `preview` names the key. A repository inside a submodule has the same
effect on the `preview` of its workspace. In a workspace, use `git -c` or environment
variables instead. To repair it, remove what was added, here the key `user.name` in the
clone of `sample`:

```sh
git config --file /var/lib/pr-guard/clones/sample.git/config --unset user.name
```

#### Remove a workspace by hand

This deletes all that is in the workspace, without a way back: changed, new and ignored
files, and the commits made there. Copy out the files that you need first, and make
sure that nothing uses the workspace. The commands run no Git, because Git there can
run a program that the agent put in the configuration.

Each workspace has a record `workspaces/<handle>.json` below `state_dir`, with its
`repository`. `lanes` shows the handles of your `principal`. An interrupted `retire`
can leave the directory as `.<handle>.removing` in `workspace_dir`, and the entry of the
clone as `<handle>.removing`: remove these too. List all records, also
those of another principal or those that cannot be read:

```sh
ls /var/lib/pr-guard/workspaces/*.json
```

In the next commands, `state_dir` is `/var/lib/pr-guard`, `workspace_dir` is
`/var/lib/pr-guard-work`, the alias is `sample` and the handle is `work-example`:

```sh
rm -rf /var/lib/pr-guard-work/work-example /var/lib/pr-guard/clones/sample.git/worktrees/work-example
rm -f /var/lib/pr-guard/workspaces/work-example.json /var/lib/pr-guard/workspaces/work-example.lock
```

### After an uncertain result

An `uncertain` result or a lost reply does not say whether a write happened. pr-guard
never repeats a write by itself. From a new connection, `claim` the workspace before you
write to it.

| After | Call next | Rule |
| --- | --- | --- |
| `prepare` | `lanes`. Do not repeat `prepare`. | [Workspaces](#workspaces) |
| `claim` | `claim` again. | [Holder and lease](contract.md#holder-and-lease) |
| `publish` | `publish` with the same values while nothing in the workspace has changed, or with empty `paths`. | [Publish](#publish) |
| `refresh` | `refresh` again. | [Refresh](#refresh) |
| `resolve` with `complete` | `refresh`. | [Resolve](#resolve) |
| `resolve` with `abort` | `resolve` with `abort` again. | [Resolve](#resolve) |
| `hold` | `hold` again. It returns the ID of your hold. | [Holds](#holds) |
| `release_hold` | `release_hold` again until the result is `ok`, `not_found` for `hold` or `pull_request_closed`, before a new `hold`. | [Contract](contract.md#holds) |
| `retire` | `retire` again with the same values. `unknown_workspace` means that the workspace is gone. | [Contract](contract.md#retire) |

### Waiting

`wait_event` reads the forge until it has [an event](contract.md#waiting-for-events)
or the time is over. pr-guard keeps no watch and no file for it: each wait is one
backend process, and the cursor is all that the next one needs.

- With [`"until":"settled"`](contract.md#waiting-until-settled), the event is `settled`
  as soon as the pull request is not open, or its [`next_step`](#next-step) is known and
  is not `wait`. This can still report `settled` when a `Reviews()` read fails if an
  independent `next_step` is already established (`refresh` on a conflict, which skips
  reading statuses, or `fix_checks` on a failed required check). A required check whose
  closing run cannot be read, see below, holds up the second case for every step.
- Without `until`, the event is `ci_completed` for a job that ended, on Forgejo only.
  `run` and `attempt` are those of [`ci_status`](#runs-and-log-excerpts). The backend
  reports the current result of each check name, the oldest first. A check without
  `run` and `attempt` there gives no event. Neither does a result that a newer one
  replaced before a read saw it, for example after a rerun.
- On GitHub, a wait without `until` is refused with `backend_unavailable`: the backend
  cannot read runs and attempts there. With `until`, it gives no cursor, so `after`
  above 0 is refused with `unknown_cursor`.
- Forgejo writes no new entry if a check ends again with the same state and text as
  before, for example skipped twice. Such a job gives no event.
- A job that ends late writes a new status entry, so it comes after every cursor that
  the backend gave before. The same job can be reported twice with a new cursor.
- A cursor is that entry and a mark of the repository, pull request and head. Another
  cursor is refused with `unknown_cursor`, with a chance of less than one in a billion
  to be taken for one of the backend. It is not a secret and gives no right.
- It reads at once, then every 20 seconds, and a last time at `timeout_ms`. This last
  read replaces a read that would come less than 20 seconds before it. In a wait
  shorter than 20 seconds it follows sooner. A `timeout` always comes from a read that
  began at `timeout_ms` or later.
- A read that fails is tried again. It never becomes `ci_completed` or `settled`. If the
  run of a result cannot be read, no later result is reported before it. If the run of
  a [closing](#required-checks) cannot be read, no result is reported until it is, and
  `until` does not end on a required check of it.
- The wait is refused with `backend_unavailable` if the last read of the pull request
  failed, or without `until` if the last read of the results or their runs did. With
  `until`, a last read of only the reviews, results or runs that failed gives `timeout`.
  It is refused at once after a rate limit, an oversized reply (`ErrTooLarge`, unless
  a `next_step` is already established independently without the oversized read —
  `refresh` on a conflict, which skips reading statuses, or `fix_checks` on a failed
  required check — in which case `until` can still report `settled`; otherwise it refuses
  immediately without retrying), or if the
  forge does not permit a read of the pull request, its reviews, its results or their
  runs. For a command-backed `forge.token`, an HTTP `401` refreshes the token once per
  error streak (up to 3 refreshes per wait) before refusing; HTTP `403`, rate limits,
  and static file tokens are never retried.

### Review findings

`findings` follows the [contract](contract.md#findings-and-excerpts). It comes from the
reviews of the current head that are submitted and not dismissed:

- A review that requests changes is blocking, whoever wrote it. It has no entry if the
  same reviewer approved or requested changes later on the same head. So only the newest
  of these reviews of a reviewer counts, also if it is dismissed. A comment review does
  not replace a change request. A review whose author the forge does not name is not
  replaced.
- An approval or a comment review has an entry only with a text or comments on lines.
- Comments on lines are not shown. The entry says so. A comment on the pull request
  that is not a review is not included.
- Blocking entries come first, and then the newest ones.

pr-guard removes control characters, invisible characters, the read token, tokens of
some large services, private key blocks, `Authorization` values, credentials in URLs
and user names in home directory paths. It cannot recognize every secret. A short note
replaces a review text of more than 64 KiB, and one with terminal codes other than
colors.

On GitHub, pr-guard also reads the review requests, and the comments on lines, to say
which review has some.
GitHub can name the current head for an approval of an earlier one, if only the base
branch was merged since. It does not say what a dismissed review was. GitHub dismisses
no comment review, so pr-guard takes it for an approval or a change request.

`findings` is absent if pr-guard cannot read all reviews. On Forgejo, this is also so
while another user has a review that is not submitted: Forgejo counts it but does not
send it.

### Next step

An open pull request can have a [`next_step`](contract.md#next-step). It is never a
permission to merge.

| `next_step` | When |
| --- | --- |
| `refresh` | A workspace of the `principal` for the pull request [holds a merge](#refresh): `refresh` returns it, and [`resolve`](#resolve) ends it. Or the pull request has a conflict: on GitHub `mergeable` is `false`, on Forgejo pr-guard [found it itself](#conflicts-on-forgejo). |
| `fix_checks` | A required check failed. |
| `address_review` | A review asks for changes, is not dismissed, and its author did not approve or ask for changes later, also not in a review that is dismissed now. A comment does not replace it. A review of the current head is answered only by a review of that head. After a push without a new review request, it waits while required checks or `waiting_checks` are running on the current head, then returns `address_review` once those checks finish (unless a required check failed). |
| `release_hold` | Nothing above, and the `principal` has a [hold](#holds) on the pull request. |
| `wait` | A required check runs, is pending or has no entry, and is not late (see below), a name in [`waiting_checks`](#configuration-file) is pending, or a review is requested. |
| `ask_maintainer` | Nothing of the above. For example, all required checks passed, or one is canceled, skipped, missing or not started for too long, or has a state that pr-guard does not know. |

- Only required checks and `waiting_checks` count. Another check that runs or fails
  changes nothing.
- A required check without an entry is missing for too long when the pull request
  did not change for `start_limit_seconds`. Every change counts, also a comment.
  Without the key, pr-guard waits for it without a limit.
- The same time rule holds for a pending required check that has not started. Its
  conclusion stays `pending`. The time counts from the last change of the pull
  request, not from when the job began to wait. So a job that waits for a long job
  before it, or that was tried again, can be late at once.
- A check that started, or of which the forge does not say this, gives `wait`
  without a limit.
- On Forgejo, pr-guard reads this only when the limit has passed: the job of the
  result must be `waiting` or `blocked`. A result without a [run](#runs-and-log-excerpts)
  of this pull request does not say it. If the run cannot be read, a step that depends
  on whether that check started (such as `wait`, or `release_hold` with an unanswered
  prior-head change request) is left out.
- On GitHub, a check run or a workflow run that is `queued`, `requested` or
  `pending` has not started. A commit status does not say it. An app can keep its
  check run `queued` while it works.
- On GitHub, a required check whose result waits for a person does not run: the
  conclusion `action_required` and the status `waiting` of a deployment approval. A
  name in `waiting_checks` with such a result still gives `wait`.
- A workflow run that waits for a person before it has jobs gives its required checks
  no entry. They are missing, so the rule for `start_limit_seconds` above applies.
- A draft whose required checks all passed, with nothing else to do, has no
  `next_step`: it must be marked as ready first.
- Without `required_checks`, `ask_maintainer` is left out.
- A hold of another owner changes nothing here: with nothing else running, the step is
  `ask_maintainer`. If pr-guard cannot read the label of the own hold and its history,
  only `refresh`, `fix_checks` and `address_review` still appear.
- On GitHub, `release_hold` does not occur. `workflow_status` reads no holds and no
  labels there, so a pull request with a label that holds it can get `ask_maintainer`.

`next_step` is absent for a closed or merged pull request, and if pr-guard cannot read all
reviews and checks. On GitHub, it is also absent while GitHub computes whether there is a
conflict. On Forgejo, it is absent while Forgejo does not say that the pull request can be
merged without a conflict, unless a workspace holds the merge or pr-guard
[found the conflict](#conflicts-on-forgejo). That is so while Forgejo still looks for a
conflict and for **every draft**. With the same two exceptions, it is also absent while the ref
`refs/pull/<number>/head` is not at the head of the pull request, for example right after
a push. This check does not catch every case: for a moment after a push, the step on
Forgejo can still use the conflict state and the time of the earlier head.

#### Conflicts on Forgejo

Forgejo does not say why a pull request cannot be merged. So pr-guard plans the merge of
the target branch itself, as [`refresh`](#refresh) does, and gives `refresh` only if that
merge has a conflict. It does this for an open pull request into `target_branch` that is
not a draft whenever `state_dir` is configured: it fetches the workspace branch when the
`principal` has a local workspace, or `refs/pull/<number>/head` (initializing the bare
clone in `state_dir` if absent) when no local workspace exists on this host. **Without
`state_dir` (or for another pull request), a conflict gives no `next_step`**, and
`wait_event` with `until` does not end on it.

- The plan needs Git and `state_dir`. When the clone already exists, it takes no lock
  and changes no workspace, adding only Git objects to the clone. When the clone does
  not exist yet, it initializes the bare clone in `state_dir` first.
- It takes 30 seconds at most, less in a short wait. If it fails, the `next_step` stays
  absent. The reason is not in the reply.
- `wait_event` reads the target branch each time. It fetches and plans again only for
  another head or target commit, and after a failure not for 5 minutes.

### Required checks

`status` and `ci_status` read the results of the head. The first and the last rule
below hold for both forges. The others are about Forgejo, where the results are the
commit statuses. For GitHub, also read [its rules](#results-on-github).

- Only the required checks decide `status`. Each one matches by its exact name, and
  its newest entry counts (for GitHub, see below). A required name without an entry is `pending`. Without any
  required check, `status` is never `success`: it stays `pending`, so do not wait for it.
- Because `skipped` does not count as `success`, mutually exclusive or conditional CI
  profiles should report one required summary check rather than listing each branch of
  the matrix directly.
- A required name must belong to one workflow job only. Workflows that share the name
  write one result, and the last one to report can hide a failure.
- A failure with the description exactly "Has been cancelled" counts as `canceled`.
  This is a text match that another Forgejo version can break. It is tested with
  17.0.5.
- The commit states `error` and `warning` count as `failure`.
- Closing a pull request can start runs that only skip jobs. Such a skipped result does
  not replace an earlier `success`, `failure` or `canceled` of the same name. pr-guard
  reads the run and needs the action `closed` in it. This is the closing of any pull
  request with this head. The `pending` results of that run go with it, for example of
  a job that needs another one. Forgejo writes no new result for a job that is skipped
  again. So pr-guard also reads the newest 50 runs of the same workflow file for the
  same pull request, and the newest 50 for this head. The skipped result counts if one
  of them is later than the closing, was started by `pull_request` or
  `pull_request_target` but not by a closing, and can have results of this head, for
  example after a reopen. It also counts if a list does not go back to the run of the
  closing. Every other skipped result counts as the newest one, also if the runs cannot
  be read. But `next_step` is then absent for a required check, unless it is `refresh` or
  `fix_checks`. The skipped results of a merge count too: its runs do not name the pull
  request.
- A commit status names neither the pull request nor its base. A result of the same
  commit can come from another pull request.
- Anyone who may write statuses can set a required name, also to `success`.

### Runs and log excerpts

On Forgejo, `ci_status` also reads the runs behind the results. `run` is the ID of the
run in the API of Forgejo, not the number in its web address. `attempt` counts the
tries of one job. A check has both only if all of this holds, and neither otherwise:

- Forgejo Actions wrote the result, and the result names the run and the job.
- The run is of this pull request and this head.
- The job has the name of the check, and its current attempt has the same
  `conclusion`. On Forgejo, attempt 1 of a canceled Actions job also matches a
  `failure` commit status even if its description text differs from "Has been
  cancelled" (keeping `conclusion` as `failure`). Attempt 2 or later stays strict.

So a result from another program or from a `push` run has no `run`. A run that a
closing started under `pull_request_target` has none either. Forgejo writes no new
result for a run that ends like the last one, for example skipped again. `run` then
names the earlier run.

An `excerpt` is the end of the log of that attempt, for a check with a `run` and the
`conclusion` `failure` or `canceled`. At most 5 logs are read: required names first, and
`failure` before `canceled`. pr-guard removes the same secrets as from
[findings](#review-findings) from the whole log, and then keeps the end. A log of more
than 1 MiB has no excerpt. A note replaces a log with terminal codes other than colors.

All of these reads together have at most one minute. A read that fails leaves the
fields out and changes no `conclusion`. The token needs no more than it needs for the
results. GitHub gives none of the three fields yet.

### Results on GitHub

The results of a commit are its check runs, its commit statuses and its workflow runs.
They give one result for each name:

- GitHub numbers these separately, so of the current results of one name the worst one
  counts: `failure`, `canceled`, `pending`, `success`, `skipped`, in this order. Two
  jobs with one name, or a check run and a status with one name, must both pass.
- A later run of a workflow for the same event, branch and head repository replaces an
  earlier one and its jobs. A job that the later run skipped keeps its earlier result.
  A skipped run replaces nothing. While a run is tried again, its finished jobs are
  `pending`.
- A run that failed or waits, and has no job that shows it, is an entry with the name
  of the workflow.
- `neutral` and `skipped` are `skipped`, so a required check with such a result does
  not pass, although GitHub lets it pass. `stale` is `canceled`. `action_required` is
  `pending`. `timed_out`, `startup_failure` and a value that pr-guard does not know are
  `failure`.
- A workflow that GitHub did not start, for example because of a path filter, has no
  entry: a required name of it stays `pending`.
- A result of the same commit can come from another pull request. A later run of
  another pull request from the same branch also replaces an earlier one, also a
  failed one.
- A commit with 1000 check suites or workflow runs or more is refused, because GitHub
  cuts these lists.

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
| `workspace_dir` | Default directory for [workspaces](#workspaces), in the form of `state_dir` and not equal to, inside or around it. pr-guard compares the text of the two paths and does not follow links. Its parent directory must exist. If it exists itself, the rules of the [state directory](#state-directory) hold: no link, and only your account or root may write it. It can be absent, including when repositories set `repositories.workspace_dir`. |
| `archive_limit_mb` | The largest size of one [archive](#discard-the-work), from 1 to 1024 MiB. The default is 64. |
| `archive_days` | How long an archive stays, from 1 to 3650 days. The default is 30. |
| `max_programs` | How many backend processes one adapter runs at the same time, from 2 to 128. The default is 16. `mcp` reads this once at startup, so restart the MCP server after changing it. |
| `max_waits` | How many of those processes may be `wait_event`, from 1 to 127 and strictly less than `max_programs`. The default is 8. `mcp` reads this once at startup, so restart the MCP server after changing it. |
| `principal` | Who owns the workspaces, in the form of an [alias](contract.md#repositories). See [Holder and lease](contract.md#holder-and-lease). It can be absent. |
| `repositories` | A list of tables, one for each repository. It can be absent. |
| `repositories.alias` | Required. An [alias](contract.md#repositories) that no other entry has. |
| `repositories.workspace_dir` | Optional per-repository workspace directory, with the same path and trust rules as `workspace_dir`. It must not be equal to, inside or around `state_dir`, and must not be strictly inside or around `workspace_dir` or another repository's `workspace_dir` (exact equality is allowed to share a directory). |
| `repositories.repository` | Required with `[forge]`, otherwise an error. `owner/name` on the forge: each part has letters, digits, `.`, `_` or `-` and is not `.` or `..`. A GitHub owner has no `.` and starts with a letter or digit. No two entries can have the same one, also in another case. |
| `repositories.required_checks` | Only with `[forge]`. It can be absent. 1 to 50 different check names, not empty, without space at the start or end. |
| `repositories.waiting_checks` | Only with `[forge]`. 1 to 50 names as in `required_checks`, whose `pending` means that somebody else is at work, for example a merge queue. Used by [`next_step`](#next-step). It can be absent. |
| `repositories.start_limit_seconds` | Only with `[forge]`. From 1 to 604800. After this time without a change of the pull request, a required check without an entry, or one that has not started, no longer counts as running. Used by [`next_step`](#next-step). It can be absent. |
| `checks` | A list of [`[[checks]]`](#checks) tables, one for each command. It can be absent. |
| `repositories.checks` | Only with `[forge]`. Names from `[[checks]]`, each once, in the order in which they run. It can be absent. |
| `repositories.secret_scan` | Only with `[forge]`. The [choice about the secret scan](#checks): one of the names in this entry's `checks`, or `"off"`. It can be absent. |
| `repositories.recreatable` | Only with `[forge]`. 1 to 50 different names or relative paths of [ignored files that can be created again](#files-that-can-be-created-again), so `retire` may delete them. Each has at most 255 bytes, no `*`, `?`, `[`, `\` or control character, no `/` at the start or end, and no `.`, `..` or `.git` part. It can be absent. |
| `repositories.delete_landed_branch` | Only with `[forge]`. `true` lets `retire` and `cleanup` [delete the remote branch](#delete-the-remote-branch) of landed work. It needs `kind = "forgejo"` and `forge.write_token`. The default is `false`. |
| `repositories.text` | Only with `[forge]`. The name of the [text command](#text-command) in `[[checks]]`. It can be absent. |
| `repositories.target_branch` | Only with `[forge]`. The branch that changes are for, as a Git branch name without `refs/heads/`. The default is `main`. |
| `repositories.max_workspaces` | Only with `[forge]`. How many workspaces the repository may have, from 1 to 1000. The default is 20. |

Any other key, a wrong type and a key or table that is defined twice are errors. Keys
are case-sensitive. pr-guard uses all of the file or nothing of it.

The file must be a regular file of at most 64 KiB. On Linux and macOS, your account or
root must own it, and neither its group nor others may write it (`chmod go-w FILE`).
pr-guard does not check the directories that contain the file, symlinks in the path or
access control lists. Make sure that only you can change them. On Windows, the owner
and the permissions are not checked at all.

### Forge

The built-in backend reads the forge of this table. The token must be able to
read the configured repositories and their pull requests. On Forgejo, the tested scope
is `read:repository`, and [holds](#holds) need more. For GitHub, see [below](#github).
Only [`publish`](#publish), [`refresh`](#refresh), [`hold` and `release_hold`](#holds) and,
if you allow it, [`retire`](#delete-the-remote-branch) write, with `write_token`. On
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
| `forge.kind` | `"forgejo"` or `"github"`. One file has one forge. |
| `forge.url` | The web address: an `https` URL without user, query or fragment. `http` is accepted only for `localhost` or a loopback address. For `"github"` it must be `https://github.com`. |
| `forge.token` | Where the token is, with exactly one of `file` and `command`. The configuration file never holds the token. |
| `forge.token.file` | The absolute path of a file with the token. Your account or root must own it, and its group and others must have no access (`chmod go= FILE`). |
| `forge.token.command` | A list of arguments that prints the token. The first one is the absolute path of the program. No shell runs it. |
| `forge.token.timeout_seconds` | Only with `command`. The time limit, from 1 to 30. The default is 10. |
| `forge.write_token` | It can be absent. A second token, for changes on the forge, with the same keys as `forge.token`. It must not be the same file or the same command, and it must not give the same token. |
| `forge.hold_label` | It can be absent. Only with `kind = "forgejo"`. The name of the label of a [hold](#holds), without space at the start or end. Without it, `hold` and `release_hold` are refused. |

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

| Repository | Token |
| --- | --- |
| Public | A fine-grained token with read access to the repository, or a classic token. |
| Private | A classic token with the scope `repo`, or a GitHub App installation token with read access to "Pull requests", "Checks", "Commit statuses" and "Actions". |

A classic token with `repo` can also write, so protect it. If a token cannot read one of
the lists, GitHub answers with an error and pr-guard refuses the read. This was not
measured with a fine-grained token on a private repository. pr-guard never takes such an
error for an empty list.

### Checks

A check is your own command that judges new commits before they leave the machine.
[`publish`](#publish) and [`refresh`](#refresh) run checks. [`hold`](#holds) runs
`secret_scan` on a reason, and [`retire` with `discard`](#discard-the-work) on the work.
[`config check`](#check-the-file) reads these keys and runs none, and
[`preview`](#preview-the-changes) lists the names as `missing`.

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
`files/message`, and the reason of a [hold](#holds) in `files/reason`.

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
[workspace operation](#workspaces), `lanes` or the end of an MCP connection needs it.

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
  [remove a workspace](#remove-a-workspace-by-hand), to [drop a hold record](#holds) or to
  [repair a configuration](#keep-the-git-configuration). pr-guard cannot tell a lost or
  unmounted directory from a new one: it creates an empty one and finds no records.

## Doctor

`doctor` lists the tools of the MCP server over an in-memory connection and
reads `status` for PR 1 from the backend. The output is one line of JSON,
wrapped here:

```json
{
  "version": 1,
  "outcome": "ok",
  "data": {"synthetic": true, "repository": "example", "pull_request": 1, "head": "0123456789abcdef0123456789abcdef01234567", "conclusion": "success"},
  "build_version": "X.Y.Z",
  "go_version": "go1.27.5",
  "contract_version": 1,
  "mcp_protocol_versions": ["2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"],
  "backend": "synthetic",
  "note": "The backend is synthetic. Results are example data, not a real repository or forge.",
  "checks": {"backend_read": "ok", "mcp_server": "ok"}
}
```

If a check fails, `checks` shows its outcome, `data` is omitted and the exit
code is not 0. A refused backend read also has a
[`reason`](contract.md#reasons). `backend` is `none` without a backend and
`unknown` if the read does not identify it.

With `--backend` or `--config`, `doctor` reads `lanes` instead, which covers all visible
repositories. `backend` is `program` and there is no `note`. `doctor` copies up to
64 KiB of the program's stderr to its own. The other commands discard it, because
it can contain private data. `doctor` does not check the other reads. If one of
them is `uncertain`, run the [conformance test](contract.md#write-and-check-a-program)
to see why.

## Read input and output

Write one JSON argument object to stdin and close the stream. The limit is
64 KiB including whitespace. Use `{}` for `lanes`:

```sh
printf '%s\n' '{}' | ./pr-guard read --version 1 lanes
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":true,"repositories":["example"],"lanes":[{"handle":"example","repository":"example","base":"89abcdef0123456789abcdef0123456789abcdef","created_at":"2026-01-01T00:00:00Z","holder":"none","unresolved":false,"pull_request":1,"head":"0123456789abcdef0123456789abcdef01234567"}]}}
```

Omitting `--version` selects contract version 1. Explicit versions are
checked as supplied. A malformed command has no parsed version to report.

`outcome` is one of the [contract outcomes](contract.md#outcomes). The `data`
field matches the MCP structured result. A failed read omits `data`. If it was
invalid or refused, it can have a [`reason`, a `field`](contract.md#reasons) and
[`problems`](contract.md#problems):

```sh
printf '%s\n' '{"pull_request":2}' | ./pr-guard read status
```

```json
{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}
```

The diagnostic on stderr names the outcome or the usage problem (such as a
joined `--flag=value`, a missing option value, a missing operation, an
unexpected argument, an unknown command or operation, or a non-integer
`--version`), without repeating user-supplied values. For usage problems it
points to `pr-guard help`. For a rejected contract version number or JSON input,
it does not.

## Exit codes

Check the process exit code before using the output.
[`run`](#run-a-program-in-a-workspace) ends with the exit code of its program instead.

| Exit | Meaning |
| --- | --- |
| 0 | Success |
| 1 | `mcp` only: the session failed |
| 2 | Invalid command, arguments or version |
| 3 | Refused by the backend or no backend available |
| 4 | Uncertain outcome or I/O failure |
| 130 | Canceled command (`read`, `cleanup`, `config check`, `doctor` or `tools`), including Ctrl+C, SIGTERM or SIGHUP during a wait |
