# Ownership after a lost connection

Status: accepted by the maintainer on 2026-12-22 for
[#40](https://github.com/mikomiel/pr-guard/issues/40). The
[contract](../contract.md#workspace-operations) defines `claim`, `release` and
leases. With a
[backend program](../contract.md#backend-programs), `claim`, `publish`, `refresh`,
`resolve` and `retire` are tools and the adapter sends `release`. The
[built-in backend](../workspaces.md#workspaces) implements `claim`, `release`, the leases and the
parts for #15 (the pull request of `publish`), #16 (`hold` and `release_hold`), #17
(`wait_event`), #18 (`publish`, as [decided on 2026-12-24](#decided-on-2026-12-24)), #19
(`refresh` and `resolve`) and #20 (`retire`).

## Problem

The adapter gives each connection a random label. A backend that records only that
label as the owner of a workspace loses the owner when the connection ends.
After a disconnect the files and commits still exist, but every request for
them is refused. No client can then reconcile a publication (#18), continue a
watch (#17) or retire the workspace (#20).

These rules stay:

- A client never chooses or sends an identity.
- Only the backend authorizes a request, and it does so on every call.
- A write is never repeated automatically.

## Options

**A. Recovery token.** `prepare` returns a secret that a later connection sends
to take the workspace back. Whoever copies it owns the workspace, and it would
pass through model context and logs. If the reply to `prepare` is lost, so is
the token.

**B. Label saved by the adapter.** The adapter keeps its label in a file and
reuses it. Two clients that read the same file look like one, so the backend
cannot tell a stale client from a current one. The adapter also gains state to
protect and clean up.

**C. Principal and holder.** Split ownership in two. A *principal* is the
stable owner, taken by the backend from its own operator configuration. The
*holder* is the one connection that may write now, identified by its label. A
new connection of the same principal can become the holder.

**D. Operator only.** Keep today's rule and let the operator repair workspaces
by hand. This is safe, but #17, #18 and #20 would stop at every disconnect.

## Decision: C

It survives a lost `prepare` reply, puts no secret in a message and stores
nothing in the adapter. The label only narrows what a principal may do.

| Question | Answer |
| --- | --- |
| What proves ownership? | The principal that the backend determines for the call. A handle, label or cursor proves nothing. |
| Who stores it? | The backend, outside the workspace: principal, holder label, lease end and a record of each [write with several steps](#interrupted-writes). It must outlive one backend process (#43). |
| When does it expire? | The [lease](#lease) does, after 30 minutes. The principal's ownership does not. Time alone never deletes a workspace. |
| How is it revoked? | The operator removes the principal's access or clears the holder in the backend. The next call sees the change. A write that has started runs to its end. |
| What if a principal is renamed or revoked? | A new name is a new principal and owns nothing. After either change, files and records stay until the operator assigns them again. |

How it works:

1. `prepare` records the principal and makes the calling connection the holder.
2. Any connection of the principal may read: list, preview, watch.
3. Only the holder may write. The backend checks the principal, the holder and
   the current revisions under one lock per workspace, held for the whole write.
   The lock ends when the backend process and every process it started have ended.
4. `claim` makes the calling connection the holder. It is refused while another
   holder's lease is live or a write is running. It does not push, commit or
   change the forge. Like `preview`, it can first settle an
   [unfinished publication](#interrupted-writes): record, index and a fetch into
   the private clone.
5. An expired lease does not stop the holder. It only allows another connection
   to claim. After that, the old holder's writes are refused.
6. When a connection has ended cleanly and its writes have finished, the adapter
   asks the backend once to `release` the leases of its own label.

A backend that has no principals must refuse `claim`. Ownership then ends with
the connection, as it does today. A backend that uses principals but finds none
for a call refuses the call.

Writes and `claim` need the label of an MCP connection. A command line read has
no label, so it shows `holder` as `other` during a live lease and `none`
otherwise, never `self`.

### Lease

The lease is long because clients edit files without calling the adapter. With a
short one, a second client could claim a directory that the first still edits.

- An accepted call by the current holder that names the handle sets the end to
  the call's completion time plus the lease. This also works after expiry, if
  nobody has claimed. Refused calls and calls without a handle do not renew.
- A remaining time above the configured lease is cut to it. A clock change
  therefore cannot extend a lease.
- `release` avoids the wait after a normal disconnect. Clients cannot call it. It
  ends only leases that the label still holds, skips a workspace with a running
  write and changes no files. If the call is lost, the lease runs out.
- A clean end does not prove that editing stopped, so `claim` reports a takeover.
- After expiry, `holder` stays `self` for the holder, which can still write, and
  is `none` for others. After a release or an operator clear it is `none` for all.

### Interrupted writes

A lock cannot reach the remote side. A push can move the remote tip after its
connection, its process and its lock are gone.

- A disconnect or cancel does not cancel a write that has started. The adapter
  waits for it, up to the time limit for a backend process, and then stops that
  process. A client that waits for the reply gets the result or `uncertain`, never
  `canceled`. A client that cancels the request or closes the connection may get
  no reply. The write still runs to its end, and the client treats this like any
  other lost reply.
- `prepare` and `publish` have several steps, so the backend keeps a record of
  them. It records the intended write before its first effect. For `publish`, it
  records the commit before the push, or proves afterwards from the record, including
  the content, that the commit in the workspace is the recorded one. It records the
  end only when the evidence shows it. Without an end, and with no process still
  running, the write is *unresolved*.
- `claim` stays possible after the lease and reports an unresolved write. Until
  it is resolved, other writes to that workspace are refused, with the exceptions
  below. Reads still work.
- Every remote write depends on the tip that the client named, so a late push
  cannot overwrite a newer one. It is never forced.

A single forge write of #15 or #16 (create or edit the pull request, comment,
hold, release or rerun) has only one effect. It needs the holder and the lock
like any other write, and it is refused while a recorded write is unresolved.
But it has no record and is never unresolved itself, so `claim` does not report
it. After `uncertain`, the client repeats the same request. The backend first
looks for the effect and acts only if it is missing. The pull request step of
`publish` is not such a write: it stays part of the record of `publish`.

There is no separate operation to inspect or continue a publication. Before each
claim and preview, and before a write that needs the result, the backend compares the record
with the workspace and the remote, and closes the record if they prove the result. The
[contract](../contract.md#an-unfinished-publication) lists the evidence. What is left is
a commit that exists only in the workspace. The way out is one of these requests:

- `publish`: the same request again, empty `paths` or, if the backend accepts it, a new
  change on top;
- `refresh`, which brings in the target branch. Without a remote branch, the backend can
  ask for `publish` first;
- `retire` with `discard`, which gives the commit up.

Only the client repeats a publication, and only an unchanged one: the rule that a
write is never repeated automatically stays. If the remote cannot be read, the write
stays unresolved, because neither an absent tip nor silence proves that a push failed.
It also stays unresolved if the backend cannot prove which commit is the recorded one,
or if the workspace's commit does not contain it. If the remote can be read, `preview`
and then `retire` with `discard` are the way out. Other writes are refused.

An unfinished `prepare` stays unresolved and visible in `lanes`. No request continues
it, so the operator removes it.

## Who can do what

| Client | Can | Cannot |
| --- | --- | --- |
| Second client, same principal | Read. Claim once the lease has ended. | Write before a successful claim, claim during a write, or start a new write while one is unresolved. |
| Second client, other principal | Nothing with this workspace. | Learn that the handle exists. The refusal is the same as for an unknown handle. |
| Stale client, after another claim | Read. Claim again under the same rules. | Write, even with a correct snapshot and tip. |
| Client with a copied label | Nothing more than before. No request has a field for a label. | Become the holder by sending it as an argument or in `_meta`. |
| Client with a copied handle or cursor | Only what its own principal allows. | Use either one as proof. |

**Limits.** All clients of one operator that share a principal can claim each
other's workspaces once the lease has ended. Refusing the old holder's writes
does not stop it from editing files. A program running as the same system user
could also change the backend's records. Clients that need protection from each
other need different principals and separate system access.

## What each issue needs

Shared changes, before the three issues:

- The adapter adds the connection label to each backend request, outside the
  client's arguments. It never appears in a tool schema, result or error.
- New operation `claim` with `handle`. It returns the workspace, the remaining
  lease in seconds, `unresolved` and `taken_over`. If `taken_over` is true,
  another connection held the workspace before, and the files may contain its
  unfinished edits. Repeating `claim` on the same connection is safe and keeps
  this warning.
- New backend request `release`, sent only by the adapter. It is not a tool or
  command.
- `prepare` records principal, holder, repository, base, handle and creation time
  before its first effect.
- `lanes` lists all workspaces of the principal, including unfinished
  preparations. Each has `handle`, `repository`, `base`, creation time, `holder`
  (`self`, `other` or `none`), whether a write is unresolved, and the pull
  request if there is one. A client can then recognize its workspace after a lost
  reply.
- New reason codes on top of #38: `unknown_workspace`, `not_holder`, `held`,
  `busy`, `unresolved` and `unknown_cursor`. Only a client of the owning
  principal can receive `not_holder`, `held`, `busy` or `unresolved`.

**#17, watches.** Watching is a read and needs no claim. A cursor belongs to the
repository, pull request and commit, not to the connection, so a new connection
can continue from it. A backend never reuses a cursor for another commit. For a
cursor of an older head, or one that it can no longer order, it refuses with
`unknown_cursor`. The client then starts again from 0. The adapter keeps no watch: it
starts one program for each `wait_event`. Whether programs share a watch is a decision
of the backend.

**#18, publication.** Implements the record and the evidence rules
[above](#interrupted-writes).

**#19, refresh.** A held conflict is an unresolved write. `claim` works as for every
other one, and the new holder continues with the files as they are. Only `refresh` and
`resolve` are accepted then: `refresh` returns the held merge, and `resolve` completes
or aborts it. `refresh` is also the request after a lost reply, except to `abort`: the
client repeats that one. If a conflict leaves no markers, an unchanged file can be a
decision or an oversight, so the client must say which in `keep`.

**#20, cleanup.** `retire` is a write and needs the holder. It names no commit or remote
tip. Without `discard`, it is accepted only if no work is lost. `discard` is the snapshot
of a preview, which also covers the current commit and the remote tip. It confirms what
the client gives up.

- Uncommitted changes, and commits that exist nowhere else, prevent it without
  `discard`.
- An ignored file prevents it, also with `discard`, only if the backend can neither
  keep it nor create it again.
- An open pull request always prevents it. `retire` never closes one.
- `retire` never deletes a remote branch whose tip has not
  [landed in the target branch](../contract.md#retire), also with `discard`. It may
  delete one whose tip has.
- An unresolved write prevents it, except for a publication, with `discard`, if the
  backend can read the remote.
- The result lists in `kept` the branches, commits and archives that still hold work of
  the workspace, never a path on the host.

After a lost reply, the client repeats the request. `unknown_workspace` then means that
the workspace is gone.

## Tests

Use two principals and synthetic Git state. The tests of the built-in backend are in
[`internal/backend`](../../internal/backend/ownership_test.go) and
[`internal/workspace`](../../internal/workspace/create_test.go). For the rows of #15, #16
and #20, see also:

- #15: `TestPublishLostCreate` and `TestPublishLostDescription` in `internal/backend`.
- #16: `TestHoldDroppedReplies` and `TestHoldRefused` in `internal/backend`. No test shows
  that `claim` and `publish` go on after a lost reply to a hold. The contract has no
  operation to comment or to rerun.
- #20: `TestRetire` and `TestRetireRecreatable` in `internal/backend`, and
  `TestRetireRefused`, `TestRetireCommits`, `TestRetireKilled` and `TestRetireAfterKill`
  in `internal/workspace`. No test calls `retire` as another principal.

| Area | Must show |
| --- | --- |
| Lost `prepare` reply | A new connection recognizes the workspace in `lanes`, claims it and creates no second one. A crash during `prepare` leaves an entry that can be finished. |
| Claim | Refused for a live lease, a running write and another principal. Of two concurrent claims, one succeeds. A takeover is reported, also when `claim` is repeated. |
| Lease | An accepted call renews it, also after expiry. A refused call and a call without a handle do not. Moving the clock does not extend it. |
| Release | A clean end allows an immediate claim. A lost release only delays it. A late release affects neither a new holder nor a running write. |
| Disconnect during a push | The write runs to its end and no other write starts before it. If the backend process is killed, the remote tip can still move later: the next claim, preview or write finds the commit there and closes the record. |
| Stale holder | After a claim by another connection, its write has no effect. A write that started first finishes before the claim can succeed. |
| Forged identity | A label sent in arguments or `_meta` changes nothing. A foreign handle and an unknown handle give equal replies. |
| Missing principal | Every workspace request is refused, including `prepare`, and nothing changes. |
| Backend restart | Principal, holder and write record survive. Missing or unreadable records refuse writes. |
| Revocation or rename | The next call is refused. Files and records are kept. |
| #15, #16 | After a lost reply, `claim` reports no unresolved write and `publish` is accepted. The same request again finds the effect and does not add a second one. While a `publish` is unresolved, these writes are refused. |
| #17 | A reconnect continues from a cursor and never reports an older attempt as current. A cursor of an older head gives `unknown_cursor`. |
| #18 | After a reply dropped after the commit, the push or the pull request, a repeat or empty `paths` lead to one effect. A repeat after an edit is refused and commits nothing. An absent tip and an unreachable remote differ. A claim or reconnect never pushes, commits or changes the forge. |
| Way out | A commit that exists only in the workspace can be published or discarded. It can also be refreshed, unless the backend asks for `publish` first. Then `publish` works although the target branch has moved. If the backend cannot prove which commit is the recorded one, or the workspace's commit does not contain it, a readable remote still allows a preview and `retire` with `discard`. A failed commit closes its own record, but not that of an unfinished publication below it. |
| #20 | A different principal and a connection that is not the holder cannot retire. An ignored file that can be neither kept nor created again prevents it, even if a plain `git status` is clean. A commit that was never pushed prevents it without `discard`. An interrupted cleanup loses no content that was not discarded before it commits deletion (once cleanup commits deletion of a verified clean landed workspace by moving it to `.<handle>.removing`, recovery finishes removal). |

Existing tests refuse every read from a second connection. With option C that
changes for the same principal only.

## Decided on 2026-12-22

1. Ownership follows option C.
2. The principal is set only in the backend's own configuration. The adapter has
   no identity option, so two principals need two backend configurations.
3. A client of the same principal may claim without the operator once the lease
   has ended. Requiring approval would make every disconnect a manual step.
4. The lease is 30 minutes. This is a judgment, not a measured value. A
   shorter lease risks two clients editing the same files. A longer one means
   more waiting after a crash, when no `release` is sent.

## Decided on 2026-12-24

5. `publish` commits, pushes and opens the pull request in one request. A client can
   finish an interrupted publication with the same request in an unchanged workspace,
   or with empty `paths` from another connection. This replaces `reconcile`, `resume`
   and `stop`, which would have given the client a list of states to handle.
6. An operator permission is never an input of a request.
