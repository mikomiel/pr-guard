# Contributing to pr-guard

We welcome reproducible bug reports, documentation fixes and small changes
that help ship a read-only MCP adapter. Start a [discussion in an issue](https://github.com/mikomiel/pr-guard/issues/new/choose)
before adding an operation or dependency. This is a volunteer project. Review
may take time and there is no guaranteed response deadline.

## Local checks

Use Git, Bash, Python 3.11+ and Gitleaks 8.30.1. From a clean checkout,
fetch the public policy engine once, then run its consumer checks offline:

```sh
git clone https://github.com/mikomiel/merge-guard.git .policy-engine
git -C .policy-engine checkout --detach 647f49640a6d444b0b7481799df89ae376371f37
python3 -I scripts/check_policy.py
```

Use Go 1.27.5 and a C compiler for the race detector. Run `go mod tidy -diff`,
`go mod verify`, `gofmt -l .` (expect no paths), `go vet ./...`,
`go test -race ./...` and `go build ./...`. Include a test that would have
caught the bug. Update documentation for changes in behavior.

Commit locally with a public-safe identity. Review the full diff and messages.
Run `bash scripts/scan.sh` before pushing. Use only synthetic examples; the
scanner cannot recognize every private name. Never paste real configuration,
credentials or unsanitized output into an issue, PR or test.

## Review and merge

Open a focused PR against current `main`. The required checks are `checks`,
`public-content`, `dependency-review` and `review`. Each revision needs a new
independent approval from the configured Gandalf App on that exact commit.
If the App cannot review a fork, the owner can propose the change on a new
branch for review. A human approval does not substitute for the App.

Only paths explicitly listed in [.github/merge-guard.toml](.github/merge-guard.toml)
are eligible for automatic merge. The owner can merge manually after the same
checks. Changes to tests, dependencies, workflows, scripts, instructions,
permissions, security, licensing or any unlisted file require a human merge.
A merge does not publish a release.

By contributing you agree to the [code of conduct](CODE_OF_CONDUCT.md) and
license your contribution under [Apache-2.0](LICENSE).
