# Working on pr-guard

Read README.md, CONTRIBUTING.md and SECURITY.md before editing. Use one
branch and one pull request per change. Run the documented checks and report
anything not tested. Use synthetic data only. Do not copy real logs or settings.

Before a design change, read `docs/decisions/`. If the task conflicts with an
active entry, stop and ask the maintainer.

Keep client input separate from execution and authorization. Keep protocol
traffic on stdout and diagnostics on stderr. Do not add a network listener
or a background worker as part of the stdio adapter.

Never self-approve, bypass checks or merge a pull request as its authoring
agent. The owner publishes a release by merging its release pull request. Do not
create a tag, package or release in another way.
