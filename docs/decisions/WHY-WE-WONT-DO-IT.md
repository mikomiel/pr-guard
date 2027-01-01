# Why we won't do it

This file records what pr-guard deliberately does not do.
An agent proposes an entry and the maintainer decides.
An entry is never rewritten: a new entry supersedes it.

## WONT-001: No commands, paths or credentials from the client

- **Status:** active, 2026-12-17
- **Decision:** Clients get a fixed set of typed tools. The adapter accepts no
  executable paths, shell commands, credentials or permission changes, and only the
  backend authorizes an operation.
- **Why:** Client input is kept separate from execution and authorization.
- **Rejected:** not recorded
- **Evidence:** [SECURITY.md](../../SECURITY.md), [AGENTS.md](../../AGENTS.md), commit
  abcbf3d
- **Revisit when:** not recorded

## WONT-002: pr-guard never merges or approves

- **Status:** active, 2026-12-26
- **Decision:** pr-guard shows evidence only. It does not merge, approve, queue, deploy,
  tag or rerun CI, and nothing that it returns is permission to merge.
- **Why:** That decision belongs to a person or a separate tool, such as merge-guard.
- **Rejected:** not recorded
- **Evidence:** [limits of the built-in backend](../design/built-in-backend-trust.md#limits),
  [README](../../README.md)
- **Revisit when:** not recorded

## WONT-003: Not a sandbox against the same account

- **Status:** active, 2026-12-26
- **Decision:** pr-guard does not claim to isolate an agent. An agent with the same
  account or its own forge token can go around it. Separation needs a second account or
  a container.
- **Why:** A program that runs as the same account can read the token and change
  pr-guard's files.
- **Rejected:** not recorded
- **Evidence:** [the same account](../design/built-in-backend-trust.md#the-same-account),
  [SECURITY.md](../../SECURITY.md)
- **Revisit when:** not recorded

## WONT-004: Writes are never repeated automatically

- **Status:** active, 2026-12-31
- **Decision:** The adapter never repeats a write, including after a disconnect or an
  uncertain result. A repeat is always a decision of the client.
- **Why:** Some writes cannot be undone, and a lost reply is not evidence that a write
  failed.
- **Rejected:** Automatic retry.
- **Evidence:** [SECURITY.md](../../SECURITY.md), [a program that writes](../contract.md#a-program-that-writes)
- **Revisit when:** not recorded
