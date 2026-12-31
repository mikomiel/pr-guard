# From task to deployment

This page shows which steps of a change pr-guard covers. It covers two of seven:
the workspace and the pull request. pr-guard does not merge or deploy.

![Seven steps from task to deployment. pr-guard covers only workspace and pull request. The list below gives each step and its owner.](change-path.svg)

## The steps and their owners

1. **Task**: you or your task tracker.
2. **Workspace**: the part of pr-guard. Its tools ask your backend program to do the work.
3. **Pull request**: the part of pr-guard. Its tools ask your backend program to do the work.
4. **CI**: your CI. pr-guard can only read its result.
5. **Review**: a person or a review tool. pr-guard can only read review findings, if
   the backend returns them.
6. **Merge decision**: a person, or [merge-guard](https://github.com/mikomiel/merge-guard), a separate project.
7. **Deployment**: outside pr-guard. Your deployment tool or a person does it.

The picture is simplified. CI and review can run at the same time, and a change can
go back to an earlier step.

## What is available

- For custom rules or other forges, you can write your own
  [backend program](contract.md#backend-programs). The
  [workspace tools](contract.md#workspace-operations) for this work over MCP only.
  They have no command line form.
- To read a pull request and its CI, you can also use the [command line](cli.md). An
  included [example backend](../examples/gh-backend/README.md) reads GitHub.
- Without a backend, pr-guard answers with example data.
- The built-in backend is experimental and supports Forgejo (17 or later) and
  `github.com`. It reads pull requests and checks with a read token, and creates,
  lists, claims, previews and retires local workspaces. From them it can
  [publish](workspaces.md#publish): it commits, pushes and opens a pull request. It can
  also [hold](workspaces.md#holds) that pull request. Read
  [what it protects and what it does not](design/built-in-backend-trust.md).
