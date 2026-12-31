# Contributing to pr-guard

We welcome reproducible bug reports, documentation fixes and small changes
that help ship an MCP adapter that is read-only by default. Start a [discussion in an issue](https://github.com/mikomiel/pr-guard/issues/new/choose)
before adding an operation or dependency. This is a volunteer project. Review
may take time and there is no guaranteed response deadline.

## Local checks

For a change to documentation only, commit it and run `bash scripts/scan.sh`. It needs
Git, Bash, Python 3.11+, network access and
[Gitleaks 8.30.1](https://github.com/gitleaks/gitleaks/releases/tag/v8.30.1). CI runs
the other checks. For any other change, run all checks in this section except the fuzz
runs, which are optional. From a clean checkout,
fetch the public policy engine once, then run its consumer checks offline:

```sh
git clone https://github.com/mikomiel/merge-guard.git .policy-engine
git -C .policy-engine checkout --detach "$(sed -nE 's/.*uses: mikomiel\/merge-guard@([0-9a-f]{40}).*/\1/p' .github/workflows/merge-guard-merge.yml)"
python3 -I scripts/check_policy.py
```

If you have an older `.policy-engine`, do not clone it again. Run
`git -C .policy-engine fetch` and then the last two commands.

Use Go 1.27.5 and a C compiler for the race detector. Run `go mod tidy -diff`,
`go mod verify`, `gofmt -l .` (expect no paths), `go vet ./...`,
`go test -race ./...` and `go build ./...`. Include a test that would have
caught the bug. Update documentation for changes in behavior.

To see the program and the example backend work together, run this on Linux or macOS:

```sh
go test -count=1 -run TestBuiltWorkflow -v ./cmd/pr-guard
```

The test builds both programs itself. It loses one `publish` reply on purpose, so one
`backend failed` line before `PASS` is expected. To measure startup, memory and calls,
use the [synthetic benchmark](docs/benchmarks.md).

When Go files change in a pull request, CI also builds and tests on macOS and runs
[govulncheck](.github/workflows/govulncheck.yml) against the published Go
vulnerability database. The macOS tests also run once a day on `main`. The request
decoders are fuzzed on a weekly schedule or on demand in [fuzz.yml](.github/workflows/fuzz.yml), which uploads a failing input
as an artifact. For a release pull request and for a change to the build, CI also
starts the program from both macOS release archives and the Windows release
archive. These checks are not required, but a failure stops an automatic merge.
To repeat a fuzz run:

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

Open a focused PR against current `main`. The PR title and description become the
commit message on `main`:

- Write the title as a [Conventional Commit](https://www.conventionalcommits.org/), for
  example `fix: ...`, `feat: ...` or `docs: ...`. The next version and the changelog
  come from it.
- Keep local paths, host names, private addresses and unsanitized output out of the
  description. No check reads it before the merge. The scan of the history can fail
  afterwards, but it does not find every private name.
  `python3 -I scripts/check_public.py < draft.md` finds some local paths and private
  addresses in a draft. Read the text yourself too.

For your first PR from a fork, GitHub waits until a maintainer approves the workflow
runs. Until then the checks do not start. A pending `review` status with
`current_head_approval_required` means that the App has not approved this commit yet.
Neither of them means that your change is wrong.

An automatic merge needs a branch that contains the current `main`. If `main` has moved,
update your branch. The new commit needs a new approval, and so does a new base branch.

The required checks are `checks`,
`public-content`, `dependency-review` and `review`. Each revision needs a new
independent approval from the configured Gandalf App on that exact commit.
An AI model writes the App's reviews.
If the App cannot review a fork, the owner can propose the change on a new
branch for review. A human approval does not substitute for the App.

The review relay has no token permissions. It signals pull request and
review changes without checking out the proposed code. A separate workflow
on the protected default branch reads the current state from GitHub after a
relay or CI run completes and on a schedule. A historical green status alone
cannot authorize a merge.

After each merge, `merge-guard-advance.yml` updates one approved pull request of
this repository that is behind `main`, so that its checks run again. It never
merges.

Only paths explicitly listed in [.github/merge-guard.toml](.github/merge-guard.toml)
are eligible for automatic merge. The list covers the guides, the contract, the
examples and the test helpers in `internal/sandbox`. It does not cover the code that starts,
selects and runs a backend, the MCP server and its tool inputs, or the tests of these
parts. A pattern covers one directory, and a new file in `internal/adapter` is not on
the list. The contract is program code: it checks requests and replies. The owner
accepts its automatic merge after an App approval of the exact head and green checks.
Keep security changes, identity and permission checks of the program outside these
paths. The files in `internal/sandbox` are on the list because they are
test code: `scripts/check_policy.py` fails if the program imports that package.
The owner can merge manually after the same checks. Changes to dependencies,
workflows, scripts, instructions, permissions, security, licensing or any
unlisted file require a human merge. So do a release pull request and every pull
request from a fork.

## Releases

Release Please collects the [commits](#review-and-merge) in one release pull
request, which owns the version and
`CHANGELOG.md`. Do not edit either by hand. The owner publishes a release by
merging that pull request. No other merge publishes anything.

The merge creates the tag and a draft release. The tag starts
[release.yml](.github/workflows/release.yml), which checks the tag, builds the
archives with the `release-go` action of merge-guard, attests them and publishes the draft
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
