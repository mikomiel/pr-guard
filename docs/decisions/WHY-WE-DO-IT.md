# Why we do it

This file records the choices that pr-guard keeps.
An agent proposes an entry and the maintainer decides.
An entry is never rewritten: a new entry supersedes it.

## WHY-001: A separate Go adapter process for each connection

- **Status:** active, 2026-12-17
- **Decision:** pr-guard is a portable MCP adapter written in Go, with one process per
  client. A backend does the work and decides what is allowed.
- **Why:** A disconnect or failure of one connection should affect only that client.
  In an unpublished lab test, a small native process also used much less memory than
  Python bridge processes.
- **Rejected:** A shared Python server, whose first version lost that failure isolation.
  Keeping a FastMCP server with a program that translates each request.
- **Evidence:** [README](../../README.md), commit abcbf3d (first design). The lab
  comparison is not published.
- **Revisit when:** not recorded

## WHY-002: Workspace ownership is a stable principal plus an expiring holder

- **Status:** active, 2026-12-22
- **Decision:** A workspace belongs to a principal that the backend takes from its own
  configuration. One connection holds writes on a 30-minute lease, and another
  connection of the same principal can claim it afterwards.
- **Why:** It survives a lost `prepare` reply, puts no secret in a message and stores
  nothing in the adapter. The lease length is a judgment, not a measured value.
- **Rejected:** A recovery token, which passes through model context and logs. A label
  saved by the adapter, which cannot tell a stale client from a current one.
  Operator-only repair, which stops work at every disconnect.
- **Evidence:** [ownership after a lost connection](../design/ownership-recovery.md)
- **Revisit when:** not recorded
