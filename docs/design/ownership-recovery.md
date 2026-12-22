# Ownership after a lost connection

Status: proposed for [#40](https://github.com/mikomiel/pr-guard/issues/40).
Nothing here is implemented. A maintainer decides before work starts.

## Problem

The adapter gives each connection a random label, and the test backend records
that label as the owner of a workspace. The label ends with the connection.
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
stable owner. The backend takes it from its own operator configuration. The
*holder* is the one connection that may write now, identified by the existing
label. A new connection of the same principal can become the holder.

**D. Operator only.** Keep today's rule and let the operator repair workspaces
by hand. This is safe, but #17, #18 and #20 would stop at every disconnect.

## Recommendation: C

It survives a lost `prepare` reply, puts no secret in a message and keeps the
adapter stateless. The label can only narrow what a principal may already do.

| Question | Answer |
| --- | --- |
| What proves ownership? | The principal that the backend determines for the call. A handle, label or cursor proves nothing. |
| Who stores it? | The backend, outside the workspace: principal, holder label, lease end and a record of each write. It must outlive one backend process (#43). |
| When does it expire? | The lease expires, by default 5 minutes after the holder's last call. The principal's ownership does not. Time alone never deletes a workspace. |
| How is it revoked? | The operator removes the principal's access or clears the holder in the backend. The next call sees the change. A write that has started runs to its end. |

How it works:

1. `prepare` records the principal and makes the calling connection the holder.
2. Any connection of the principal may read: list, preview, reconcile, watch.
3. Only the holder may write. The backend checks the principal, the holder and
   the current revisions under one lock per workspace, held for the whole write.
   The lock must end with the backend process, so a crash cannot block it.
4. `claim` makes the calling connection the holder. It is refused while another
   holder's lease is live or a write is running. It changes no Git or forge
   state and does not continue unfinished work.
5. An expired lease does not stop the holder. It only allows another connection
   to claim. After that, the old holder's writes are refused.

A backend that cannot tell principals apart must refuse `claim`. Ownership then
ends with the connection, as it does today.

## Who can do what

| Client | Can | Cannot |
| --- | --- | --- |
| Second client, same principal | Read. Claim once the lease has expired. | Write before a successful claim, or claim during a write. |
| Second client, other principal | Nothing with this workspace. | Learn that the handle exists. The refusal is the same as for an unknown handle. |
| Stale client, after another claim | Read. Claim again under the same rules. | Write, even with a correct snapshot and tip. |
| Client with a copied label | Nothing more than before. No request has a field for a label. | Become the holder by sending it as an argument or in `_meta`. |
| Client with a copied handle or cursor | Only what its own principal allows. | Use either one as proof. |

**Limits.** This separates connections, not processes on one machine. A program
running as the same system user could edit the files, change the backend's
records or start the adapter itself. Two clients that need protection from each
other need different principals and separate system access.

## What each issue needs

Shared changes, before the three issues:

- The adapter adds the connection label to each backend request, outside the
  client's arguments. It never appears in a tool schema, result or error.
- New operation `claim` with `handle`. It returns the workspace and the
  remaining lease in seconds. Repeating it on the same connection is safe.
- `lanes` lists all workspaces of the principal, including those without a pull
  request, each with `holder`: `self`, `other` or `none`.
- New reason codes on top of #38: `unknown_workspace`, `not_holder`, `held` and
  `busy`. Only a client of the owning principal can receive the last three.

**#17, watches.** Watching is a read and needs no claim. A cursor belongs to the
repository, pull request and commit, not to the connection, so a new connection
can continue from it. If the backend can no longer order a cursor, it refuses
with `unknown_cursor` and the client starts again from the current state. Reuse
of one watch is per workspace and connection.

**#18, publication.** The backend records the intended write before its first
effect. New read `reconcile` takes a `handle` and returns that record with the
local commit, remote tip and pull request observed now. A tip that points to
another commit is reported, not dropped (#38). The test backend refuses a
second `publish` after a commit because HEAD has moved. New write `resume`
therefore names one remaining step and the commit and remote tip the client
saw. It needs the holder and is refused if either changed or the evidence is
ambiguous.

**#20, replacement and cleanup.** `supersede` and `retire` are separate writes
and need the holder. The replacement belongs to the same principal. `retire`
names the expected commit and remote tip and refuses uncommitted content. An
interrupted cleanup is reconciled, then finished only by a new request.

## Tests

Use two principals and synthetic Git state.

| Area | Must show |
| --- | --- |
| Lost `prepare` reply | A new connection finds the workspace in `lanes`, claims it and creates no second one. |
| Claim | Refused for a live lease, a running write and another principal. Of two concurrent claims, one succeeds. |
| Stale holder | After a claim by another connection, its write has no effect. A write that started first finishes before the claim can succeed. |
| Forged identity | A label sent in arguments or `_meta` changes nothing. A foreign handle and an unknown handle give equal replies. |
| Backend restart | Principal, holder and write record survive. Missing or unreadable records refuse writes. |
| Revocation | The next call is refused and the files are kept. |
| #17 | A reconnect continues from a cursor and never reports an older attempt as current. |
| #18 | Replies dropped after commit, push and pull request creation reconcile to one effect. A claim or reconnect alone writes nothing. |
| #20 | A different principal and a connection that is not the holder cannot retire. An interrupted cleanup loses no uncommitted content. |

The current sandbox refuses every read from a second connection. With option C
that stays true for another principal and changes for the same one.

## Decisions for the maintainer

1. **Accept option C?** Recommended: yes.
2. **Where is the principal set?** Recommended: only in the backend's own
   configuration, so the adapter has no identity option. An operator who wants
   two separate principals starts two adapters with differently configured
   backends. The alternative is an adapter start argument passed to the backend.
3. **May a client of the same principal claim without the operator?**
   Recommended: yes, after the lease expires. Requiring approval would make
   every disconnect a manual step.
4. **Is 5 minutes the right default lease?** It is a proposal, not a measured
   value. A shorter lease means less waiting after a crash. A longer one
   protects a client that is busy outside the adapter.
