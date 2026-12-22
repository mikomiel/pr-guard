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

When Go files change, CI also builds and tests on macOS, checks for known
vulnerabilities and fuzzes the request decoders for a short fixed time. These
checks are not required, but a failure stops an automatic merge. To repeat a
fuzz run:

```sh
go test -run '^$' -fuzz '^FuzzRead$' -fuzztime 30s ./internal/contract
go test -run '^$' -fuzz '^FuzzWorkspace$' -fuzztime 30s ./internal/contract
go test -run '^$' -fuzz '^FuzzPublish$' -fuzztime 30s ./internal/contract
```

Go writes a failing input to `internal/contract/testdata/fuzz/`. Commit that
file with the fix; `go test` then runs it every time.

Commit locally with a public-safe identity. Review the full diff and messages.
Run `bash scripts/scan.sh` before pushing. Use only synthetic examples; the
scanner cannot recognize every private name. The scan uses only its own
settings and stops if the checkout has a root `.gitleaksignore` file. Never
paste real configuration, credentials or unsanitized output into an issue, PR
or test.

The required `public-content` job checks the result of the pinned merge-guard
scan before running the local scanner. Both scans must pass. The shared scan
uses the base branch's identifier checker and checksum exception on pull
requests. The exception covers every version of one public Go module, so the
local scan also compares each such line with the public Go checksum database.
This step needs network access. The caller grants only `contents: read` and
passes no repository secrets.

## Review and merge

Open a focused PR against current `main`. The required checks are `checks`,
`public-content`, `dependency-review` and `review`. Each revision needs a new
independent approval from the configured Gandalf App on that exact commit.
If the App cannot review a fork, the owner can propose the change on a new
branch for review. A human approval does not substitute for the App.

The review relay has no token permissions. It signals pull request and
review changes without checking out the proposed code. A separate workflow
on the protected default branch reads the current state from GitHub after a
relay or CI run completes and on a schedule. A historical green status alone
cannot authorize a merge.

Only paths explicitly listed in [.github/merge-guard.toml](.github/merge-guard.toml)
are eligible for automatic merge. The list includes the synthetic example,
benchmark program and usage guides. The two single-directory patterns cover
`latency_*_bench.go` in `cmd/pr-guard-bench` and `read-*.md` in `docs/usage`.
Keep security changes, identity and permission checks outside these paths.
The owner can merge manually after the same checks. Changes to tests,
dependencies, workflows, scripts, instructions, permissions, security,
licensing or any unlisted file require a human merge.
A merge does not publish a release.

By contributing you agree to the [code of conduct](CODE_OF_CONDUCT.md) and
license your contribution under [Apache-2.0](LICENSE).
