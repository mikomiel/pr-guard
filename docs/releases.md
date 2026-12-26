# Releases: support, tests and verification

## Compatibility

| What | Supported | Tested by CI |
| --- | --- | --- |
| Go, to build | 1.27.5 or later | 1.27.5 |
| Read contract version | 1 | 1 |
| MCP revisions | `2024-11-05`, `2025-03-26`, `2025-06-18`, `2025-11-25`, `2026-07-28` | Connections with `2025-06-18` and `2026-07-28` only |
| Linux, amd64 | Release archive, backend program | Tests with the race detector; the program from the archive starts |
| Linux, arm64 | Release archive, backend program | Build only |
| macOS, amd64 | Release archive, backend program | Tests with the race detector, except Linux-only ones; the program from the archive starts (release pull requests and build changes) |
| macOS, arm64 | Release archive, backend program | The program from the archive starts (release pull requests and build changes) |
| Windows, amd64 | `go install` or your own build; no backend program | Build only |
| MCP client applications | Examples for Claude Code and Codex | None. Tests use the Go SDK client or send protocol messages |

## Race-test results

CI runs `go test -race ./...` with Go 1.27.5 in two places:

- job `checks` of
  [CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml?query=branch%3Amain),
  on `ubuntu-24.04`, for every pull request, and for a push to `main` that is not
  an automatic merge;
- job `macos` of
  [Extended checks](https://github.com/mikomiel/pr-guard/actions/workflows/extended-checks.yml?query=branch%3Amain),
  on `macos-15-intel`, when Go files, modules, fuzz inputs or that workflow change.

An automatic merge starts no run on `main`. Its results are on its pull request.
The release workflow runs no tests. A release commit changes no Go code, so for
macOS use the last commit before it that changed Go code, or that commit's pull
request if the commit has no run. The race detector does not check the programs
that `TestConformance` and `TestBuiltWorkflow` build.

## Verify a release

The inputs of a release build are the tagged commit, the Go version, the modules in
`go.mod` with their checksums in `go.sum`, and the flags in
[scripts/build_release.sh](../scripts/build_release.sh).

`gh` must be logged in (`gh auth login`), and the `gh attestation verify` command
below needs GitHub CLI 2.68.0 or later. Without them, download the archive and
`SHA256SUMS` from the [release page](https://github.com/mikomiel/pr-guard/releases/latest)
and check only the checksums. They do not prove who built the archive. The macOS programs
are not notarized by Apple, so macOS can block a copy that you download with a browser.
Use `gh` there.

Replace `X.Y.Z` with the release and `linux_amd64` with your platform. Check the
checksums and the provenance, and stop if a check fails. The last two commands need Go
and Git:

```sh
gh release download vX.Y.Z --repo mikomiel/pr-guard
sha256sum --check --ignore-missing SHA256SUMS    # macOS: shasum -a 256 in place of sha256sum
gh attestation verify pr-guard_X.Y.Z_linux_amd64.tar.gz --repo mikomiel/pr-guard \
  --signer-workflow mikomiel/pr-guard/.github/workflows/release.yml \
  --source-ref refs/tags/vX.Y.Z
tar -xzf pr-guard_X.Y.Z_linux_amd64.tar.gz
go version -m pr-guard_X.Y.Z_linux_amd64/pr-guard
git ls-remote https://github.com/mikomiel/pr-guard refs/tags/vX.Y.Z
```

The program is `pr-guard_X.Y.Z_linux_amd64/pr-guard`.

`go version -m` shows the Go version in its first line, the release in the `mod`
line and each module with its checksum in a `dep` line. In the `build` lines,
`GOOS` and `GOARCH` are the platform, `vcs.revision` must be the commit that
`git ls-remote` prints, and `vcs.modified` must be `false`.

To rebuild, use Linux with GNU tar, the Go version that the program shows and
default Go settings:

```sh
git clone https://github.com/mikomiel/pr-guard.git pr-guard-source
cd pr-guard-source
git checkout vX.Y.Z
go mod download
go mod verify
bash scripts/build_release.sh X.Y.Z ../rebuilt
cd ../rebuilt
sha256sum pr-guard_*.tar.gz
```

Compare the lines with `SHA256SUMS`. The script says that the same clean checkout,
tag and Go version give the same bytes. No job compares them on its own, but a
maintainer can run the release workflow again on the tag. That run fails if its
files differ from the published ones. The archive bytes can also depend on your
`tar` and `gzip`. If only the archives differ, compare the programs inside them.
