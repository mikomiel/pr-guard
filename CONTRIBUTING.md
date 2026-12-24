# Contributing to pr-guard

We welcome reproducible bug reports, documentation fixes and small changes
that help ship an MCP adapter that is read-only by default. Start a [discussion in an issue](https://github.com/mikomiel/pr-guard/issues/new/choose)
before adding an operation or dependency. This is a volunteer project. Review
may take time and there is no guaranteed response deadline.

## Local checks

Use Git, Bash, Python 3.11+ and Gitleaks 8.30.1. From a clean checkout,
fetch the public policy engine once, then run its consumer checks offline:

```sh
git clone https://github.com/mikomiel/merge-guard.git .policy-engine
git -C .policy-engine checkout --detach e7967c07fa04edab09f7a5028cefaedccccf91a3
python3 -I scripts/check_policy.py
```

Use Go 1.27.5 and a C compiler for the race detector. Run `go mod tidy -diff`,
`go mod verify`, `gofmt -l .` (expect no paths), `go vet ./...`,
`go test -race ./...` and `go build ./...`. Include a test that would have
caught the bug. Update documentation for changes in behavior.

When Go files change, CI also builds and tests on macOS, checks for known
vulnerabilities and fuzzes the request decoders for a short fixed time. For a
release pull request and for a change to the build, CI also starts the program from
both macOS release archives. These checks are not required, but a failure stops an
automatic merge. To repeat a fuzz run:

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
are eligible for automatic merge. The list covers the guides, the contract, the
examples and the synthetic test backend. It does not cover the code that starts,
selects and runs a backend, the MCP server and its tool inputs, or the tests of these
parts. A pattern covers one directory, and a new file in `internal/adapter` is not on
the list. The contract is program code: it checks requests and replies. The owner
accepts its automatic merge after an App approval of the exact head and green checks.
Keep security changes, identity and permission checks of the program outside these
paths. The ownership rules in `internal/sandbox` are on the list because they are
test code: `scripts/check_policy.py` fails if the program imports that package.
The owner can merge manually after the same checks. Changes to dependencies,
workflows, scripts, instructions, permissions, security, licensing or any
unlisted file require a human merge. So does a release pull request.

## Releases

Use [Conventional Commits](https://www.conventionalcommits.org/). Release Please
collects them in one release pull request, which owns the version and
`CHANGELOG.md`. Do not edit either by hand. The owner publishes a release by
merging that pull request. No other merge publishes anything.

The merge creates the tag and a draft release. The tag starts
[release.yml](.github/workflows/release.yml), which checks the tag, builds the
archives with `scripts/build_release.sh`, attests them and publishes the draft
with `SHA256SUMS`. A published release cannot change.

To continue a failed release, run the failed jobs again or run
`gh workflow run release.yml --ref vX.Y.Z`. If the code is wrong, release the
next version. The [release actions](https://github.com/mikomiel/merge-guard/blob/main/docs/release-actions.md)
describe the checks and their refusals. A failed `release-please` job is different:
if a draft release exists already, do not run that job again. Follow
[its section](https://github.com/mikomiel/merge-guard/blob/main/docs/release-actions.md#the-release-please-job-failed)
of that document.

## License

By contributing you agree to the [code of conduct](CODE_OF_CONDUCT.md) and
license your contribution under [Apache-2.0](LICENSE).
