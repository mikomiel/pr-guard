# What Forgejo returns for the checks of a commit

These are measured facts, not a design. They are the input for the rules that decide
the result of required checks. Measured on 2026-12-26 in two rounds. The fixtures come from the
second round. Some facts were seen only in the first round and have no fixture.

pr-guard supports Forgejo 17 or later, and no older version. The 15.0.15 results below
are history. Only the review and combined page fixtures of 15.0.15 remain.

## Versions

| Role | Forgejo | Support ends |
| --- | --- | --- |
| Older line (LTS), not supported by pr-guard | 15.0.15 | 15 July 2027 |
| Newest stable | 17.0.5 | 28 January 2027 |

Sources, read on 2026-12-26: [Forgejo releases](https://forgejo.org/releases/) and the
[release schedule](https://forgejo.org/docs/latest/admin/release-schedule/). Version
16 ended on 29 October 2026. Version 18 was not released yet. Both servers used
forgejo-runner 13.3.0.

## How to repeat it

1. Download the Linux amd64 binaries of Forgejo from the
   [Forgejo releases](https://codeberg.org/forgejo/forgejo/releases) and the runner
   from the [runner releases](https://code.forgejo.org/forgejo/runner/releases). Check
   each file against its published `.sha256`.
2. Give each server its own empty directory and runner. Listen on 127.0.0.1 only.
   Use SQLite, `INSTALL_LOCK = true`, `OFFLINE_MODE = true` and Actions enabled.
   Jobs run on the host, so use an unprivileged user and a disposable place. The first
   round ran as root with `I_AM_BEING_UNSAFE_RUNNING_AS_ROOT = true`.
3. Register the runner with `forgejo forgejo-cli actions register` and a random secret.
   Give it the label `host:host`, capacity 1 and no cache.
4. Create a private repository. Add a workflow on `pull_request` with the types
   `opened`, `synchronize`, `reopened` and `closed`. Its jobs: one passes, one runs
   `exit 1`, one has `if: false`, one `needs` the failing job, one sleeps 8 seconds.
   All but `skip` and `after-fail` have `if: github.event.action != 'closed'`. Add
   three one-job workflows with the job name `lint`. Two of them have the same
   workflow `name`, and one of those two fails.
5. For the case table, open one pull request per case, with one workflow, so that the
   commit has only that case. Use a sleeping job for queued, running and canceled, and
   a newer push to cancel. Stop the runner to keep a job queued.
6. Drive the first repository by API: open, close, reopen and push to a pull request.
   Read `statuses/{sha}`, `commits/{ref}/status` and `actions/runs` after each step.
7. Post statuses as another program. Post 121 names on one commit to test pages. Post
   two names in both orders to test the combined status.
8. Open a pull request from a fork of a user who has only read access.
9. Start a job that sleeps one hour. Kill the runner and the processes of the step.
10. Review with a user who may write and one who may only read. Request a review.
    Read with tokens of one scope each.

Version 15.0.15 has no API to rerun or cancel a run. For those two cases a script used
the web pages with a signed-in session.

## Facts

### Cases

Each entry is `id state "description" +seconds` in `id` order. Seconds count from the
first entry. W is "Waiting to run", S is "Has started running", B is "Blocked by
required conditions". "Combined" is the `state` of `commits/{ref}/status` at the same
moment. Where one column is given, both versions gave the same. A name is
`Case / <job> (pull_request)`. The times of each entry are in the fixtures.

| Case | Entries, 15.0.15 | Entries, 17.0.5 | Combined 15 / 17 |
| --- | --- | --- | --- |
| Queued, no runner | 1 pending W +0 | same | pending |
| Running | 1 pending W +0, 2 pending S +0 | same | pending |
| Second job waits for `needs` | 1 pending W +0, 2 pending B +0 (second job), 3 pending S +1 | same | pending |
| Waits for approval | 1 pending B +0 | same | pending |
| Passed | 1 pending W +0, 2 pending S +1, 3 success "Successful in 0s" +1 | same | success |
| Failed | 1 pending W +0, 2 pending S +1, 3 failure "Failing after 0s" +1 | same | failure |
| Canceled by a newer push | 1 pending W +0, 2 pending S +0, 3 failure "Has been cancelled" +3 | 1 pending W +0, 2 pending S +2, 3 failure "Has been cancelled" +4 | failure |
| **Skipped** | 1 pending W +0, 2 pending S +1, 3 **success** "Has been skipped" +1 | 1 **skipped** "Has been skipped" +0 | **success / skipped** |
| Before a rerun | 1 pending W +0, 2 pending S +0, 3 failure +0 | 1 pending W +0, 2 pending S +1, 3 failure +1 | failure |
| After the rerun passed | adds 4 pending W +7, 5 pending S +8, 6 success +8 | adds 4 pending W +8, 5 pending S +9, 6 success +9 | success |
| Runner lost, a second job needs the first | 1 pending W +0, 2 pending B +0, 3 pending S +0, 4 failure "Failing after 13m48s" +828 | 1 pending W +0, 2 pending B +0, 3 pending S +2, 4 failure "Failing after 14m36s" +878 | failure |
| Another program posts its own name | one entry with a `creator` | same | its state; `error` gives failure |
| Another program posts the failed job's name | after "Failed": 4 success +16 | after "Failed": 4 success +14 | **success** |
| Two workflows with one name, one job fails | 2 pending W +0, 10 pending S +3, 11 success +3, 12 pending S +5, 13 failure +5 | same | see below |

The last row is one name in a commit that also had other jobs. So the combined
`state` says nothing about that name alone. The newest entry of the name was the failure.

A canceled run also ends this way after a cancel by API or web page (first round).

### Names, order and entries

| Fact | Both versions unless a version is named |
| --- | --- |
| Name of an entry | `<workflow name> / <job name> (<event>)`. Case matters. Trailing space is cut. |
| `id` of an entry | Counts per commit, starting at 1. It is not unique on the server. |
| Changes | Entries are added, not changed. One job can write several entries. |
| Default order of the status list | Not newest first. Newer seconds came first, but entries of one second were oldest first. |
| `sort=highestindex` | Ascending `id`. `sort=leastindex` is descending. |
| Actions entry | `creator` is `null`. |
| Entry from another program | `creator` is the user of the token. |
| Two workflows with the same `name` and job | One name. The job that reports last wins. |
| Another program posts a job's name | It becomes the newest entry. It can turn a failure into success. |

### Runs that write again

- A rerun of an **older** run, after a newer run on the same commit, writes new entries.
  They are the newest, and their `target_url` points to the older run.
- **Closing** a pull request starts the workflows that listen for `closed`. Their
  skipped jobs write entries on the head. On 17.0.5 the newest entry of a failed job
  became `skipped`. On 15.0.15 it became `success`.
- Closing does not cancel a running job. The old run can write again later, after the
  entries of the `closed` run.
- A newer push canceled the unfinished runs of the old head. Their jobs ended
  `failure`, "Has been cancelled", on the old commit.
- Closing a pull request that waited for approval: the blocked jobs ended `failure`,
  "Has been cancelled". The `closed` run needed no approval. On 17.0.5 the cancel
  entries were newest. On 15.0.15 the `closed` run wrote `success`, "Has been
  skipped", after them.
- On 17.0.5 a later run sometimes added no entry: a job skipped again, when the newest
  entry of that name already said "Has been skipped". That entry still points to the
  earlier run.

### A lost runner

The server failed the running job 13 to 15 minutes after the kill, in both rounds on
both versions. The entry looks like a real failure. The job that `needs` it got no
final entry. It stayed `pending`, also after the runner came back. The run said
`blocked` on 17.0.5 and `failure` on 15.0.15. It was watched for 25 minutes or less,
not longer.

### The combined status

It takes the newest entry per name and makes one state from them. **The result can
depend on the order of the names.** Two names, posted in the order shown:

| Other state X | success, X | X, success | failure, X | X, failure |
| --- | --- | --- | --- | --- |
| `canceled`, `cancelled`, `blocked`, `neutral`, an invented word | success | X | failure | **X** |
| `skipped`, 15.0.15 | success | skipped | failure | **skipped** |
| `skipped`, 17.0.5 | success | success | failure | failure |
| empty | success | success | failure | failure |
| `pending` | pending | pending | failure | failure |
| `warning` | warning | warning | failure | failure |
| `error` | failure | failure | failure | failure |

So a state in the first two rows that comes first **can hide a later failure**. The API accepted all
of these states. The fixtures hold only some cases with `canceled`, an invented word
and `skipped`, not the whole table.

One entry alone keeps its own value, for example `skipped` or an invented word.
`error` alone gives `failure`. No entry gives `""`.

The combined status also describes only **one page**. Its `state` and `total_count`
cover only that page. With 121 names, the first page said `success` and the last page
said `failure`. The header `X-Total-Count` has the number of all names.

### Pages

| Endpoint | Without `page` | With `page` |
| --- | --- | --- |
| `statuses/{sha}`, `commits/{ref}/statuses` | All rows. `limit` is ignored. | 30 by default, at most 50 |
| `commits/{ref}/status` | 30, or `limit` up to 50 | same |
| `actions/runs`, `actions/tasks` | All rows seen. `limit` is ignored. | 30 by default; `tasks` at most 50 |
| `pulls/{n}/reviews` | All rows seen. `limit` is ignored. | `limit` applies |

`/api/v1/settings/api` reported `max_response_items` 50 and `default_paging_num` 30.
These are server settings. The test used the defaults. With `sort=highestindex` a new
entry comes last, so earlier pages do not move. An old name with a new result is on the
last page. Runs are listed newest first by `id`. A rerun does not move its run.

### Runs, attempts and logs

| Read | 15.0.15 | 17.0.5 |
| --- | --- | --- |
| `actions/runs`, `actions/runs/{id}` | yes | yes |
| `actions/runs/{id}/jobs`, each job with `attempt` | **404** | yes |
| Job log, one attempt with `?attempt=n` | **404** | yes |
| All logs of a run, as a zip file | **404** | yes |
| `actions/tasks`, one row per job that a runner took | yes, no attempt number | yes |

- A run object has `commit_sha`, `prettyref` (`#1`), `need_approval`, `status` and
  `event_payload`, a JSON text with `action`. It has no attempt number. So a run that
  only the closing started can be recognized.
- On 15.0.15 a run said `failure` while other jobs of it still waited.
- A run that waits for approval: `need_approval` is true. Its `status` is `blocked` on
  17.0.5 and `waiting` on 15.0.15.
- `head_sha` filters the run list. The list had the `closed` run too. Adding
  `event=pull_request` gave the same number of runs. `event=push` gave none.
- On 17.0.5, a log of a job that never ran answers 404 with a JSON message. A running
  job and the job of a lost runner return the lines written so far.
- A token with `read:repository` read every row above, the statuses, the pull request
  and its reviews. `read:issue`, `read:user` or `read:misc` alone got 403. Without a
  token a private repository answers 404.

### From a status to a job, on 17.0.5

Seen on one more Forgejo 17.0.5 in use, with `GET` requests only, and in the
[source](https://codeberg.org/forgejo/forgejo/src/tag/v17.0.5/services/actions/commit_status.go).

- `target_url` of an Actions entry is `/<owner>/<repo>/actions/runs/<n>/jobs/<i>`.
  `n` is `index_in_repo` of the run, not its `id`. `i` counts from 0 in the jobs of the
  run, ordered by `id`, which is the order of `actions/runs/{id}/jobs`. It has no
  attempt.
- `actions/runs?run_number=<n>` finds the run. On that server, the request answered 404
  without `page`.
- The name ends with `/ <job name> (<event>)`, where `<event>` is `pull_request_target`
  or `pull_request`. It is not the field `event` of the run, which says `pull_request`
  for both. The name of the workflow is before that. Without one, the source gives a name
  that starts with `/ `.
- `commit_sha` of a pull request run is the head. For a `pull_request_target` run that
  a closing started, it was another commit there. `prettyref` is `#<number>`. The next
  section has a second measurement.
- `attempt` belongs to a job. A rerun keeps the run, the job `id` and the
  `target_url`, and adds new entries. In one run, rerun jobs had attempt 2 and the
  others attempt 1.
- A new run adds no entry if the newest one of the name already has the same state and
  description. That entry still points to the earlier run.
- `actions/jobs/{id}/logs` answers 200 with `text/plain`, and `?attempt=n` gives an
  earlier attempt. A running job gives the lines written so far. An unknown job, an
  unknown attempt and most jobs without a task answer 404 with JSON.
- The log endpoint sends `Accept-Ranges: bytes`. A range, also `bytes=-n` for the end,
  answers 206, and a range after the end answers 416.
- Logs of several hundred KB are normal, so a limit of 64 KB would leave many out.

A part of a log is not safe to show: a private key block that begins before the part
has nothing that shows it is a key. So pr-guard reads the whole log or none of it.

### Runs of open, close, reopen and merge, on 17.0.5

Measured on 2026-12-27 on a new server without a runner, and read in the
[source](https://codeberg.org/forgejo/forgejo/src/tag/v17.0.5/services/actions/notifier_helper.go).
One workflow listened for `pull_request`, another one for `pull_request_target`.

| Action | `commit_sha`, both triggers | `prettyref` |
| --- | --- | --- |
| `opened`, `synchronized`, `closed`, `reopened` | head | `#<number>` |
| `closed` by a squash merge | commit of the merge | that commit, not `#<number>` |

- `event` was `pull_request` for both. Only `trigger_event` tells them apart.
- `commit_sha` is the commit that Forgejo reads from the ref when it makes the run. The
  result goes to `pull_request.head.sha` in `event_payload`. The two can differ, as for
  a merge.
- `actions/runs` honours `run_number`, `head_sha`, `workflow_id`, `event`, `ref` and
  `status`. A value without a match gives an empty list. `ref` is the full name, so
  `refs/pull/<number>/head`. `#<number>` gives nothing. `event=pull_request_target`
  gives nothing either, and `event=pull_request` left out the run of a push, which only
  `event=pull_request_sync` gave.
- After a reopen that skipped the job again, no entry was added. The newest one still
  pointed to the run of the closing.

### Reviews

- A push sets `stale` on earlier reviews. The push does not set `dismissed`.
- An approval by the same user set `dismissed` on their earlier `REQUEST_CHANGES`. A
  `COMMENT` review did not.
- A later `REQUEST_CHANGES` by the same user also set `dismissed` on the earlier one.
- For a user who may write, `official` was true for an approval, for a
  `REQUEST_CHANGES` that was not dismissed and for a pending request. It was false for
  their `COMMENT` reviews and their dismissed reviews. It was also false for the user
  with only read access. So false does not mean "no write access".
- A dismissal by API sets `dismissed`. The review stays in the list.
- A pending request is a review with the state `REQUEST_REVIEW`. It went away when the
  user sent a `COMMENT` review.
- The field `requested_reviewers` of the pull request also listed a user who had
  approved and had no new request. It did not list a user whose only review was a
  comment. Do not read it as the list of pending requests.

## What follows for the rules

For the rules of the check result (issue 114):

1. Never use the combined status for a result.
2. Read all pages with `page` set and `sort=highestindex`. The largest `id` of a name
   is the newest. Do not use the default order or the times.
3. A state other than `success` is not success. On 17.0.5 a skipped job has the state
   `skipped`, also in the
   [source](https://codeberg.org/forgejo/forgejo/src/tag/v17.0.5/services/actions/commit_status.go),
   so no description text is needed for it. A canceled job has the state `failure`.
4. "Canceled" and "waiting for approval" have no state of their own. Only the
   description or the run tells them apart.
5. The newest entry can come from an older run, also from a `closed` run. A closed
   pull request can show results that say nothing about the code.
6. A required name shared by two workflows cannot give a safe result.
7. `creator` separates Actions from other programs. It is evidence, not proof of who
   decided the state.

For later rules:

- A job behind a lost one can stay `pending` with no end. A time limit is needed.
- Find review requests in the reviews, not in `requested_reviewers`.

## Not measured

- Forgejo behind HTTPS or a proxy, another database, or changed page settings.
- Runners in containers, other runner versions, job timeouts and abandoned jobs.
- Events other than `pull_request`, matrix jobs, reusable workflows, `concurrency`.
- Merges other than a squash merge. Approving a blocked run. Rerun of a `closed` run.
- Whether logs hide secrets. The largest possible log and log removal by age.
- Target URLs behind a subpath, matrix jobs and reusable workflows.
- More than 122 entries on a commit, or more than 54 runs.
- The combined status with three or more different states, beyond one case.
- Scopes of fine-grained access to single repositories.

The fixtures are in
[internal/forge/forgejo/testdata](../../internal/forge/forgejo/testdata/README.md).
