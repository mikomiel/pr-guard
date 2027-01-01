# Releases: support, tests and verification

## Compatibility

| What | Supported | Tested by CI |
| --- | --- | --- |
| Go, to build | 1.27.5 or later | 1.27.5 |
| Read contract version | 1 | 1 |
| MCP revisions | `2024-11-05`, `2025-03-26`, `2025-06-18`, `2025-11-25`, `2026-07-28` | All five revisions (`TestMCPProtocolRevisions` in `cmd/pr-guard/main_test.go` plus full session tests for `2025-06-18` and `2026-07-28`) |
| Linux, amd64 | Release archive, backend program | Tests with the race detector; the program from the archive starts |
| Linux, arm64 | Release archive, backend program | Build only |
| macOS, amd64 | Release archive, backend program | Tests with the race detector, except Linux-only ones; the program from the archive starts (release pull requests and build changes) |
| macOS, arm64 | Release archive, backend program | The program from the archive starts (release pull requests and build changes) |
| Windows, amd64 | Release archive, wheel; no backend program | `go vet` and build; the program from the archive and the wheel starts (release pull requests and build changes) |
| MCP client applications | Examples for Claude Code and Codex | None. Tests use the Go SDK client or send protocol messages |
| [Built-in backend](cli.md#built-in-backend), experimental | Forgejo 17 or later, github.com, and GitLab: reads, workspaces, `publish`, `refresh`, `resolve`, `hold`, `release_hold`, `retire` and `cleanup`. See [known limits](cli.md#built-in-backend) and [trust boundaries](design/built-in-backend-trust.md) | Fake servers for Forgejo, GitHub, and GitLab (including end-to-end backend tests for all three, and built-binary workflow and conformance tests), partly with recorded replies of Forgejo 17.0.5 and github.com; live API and auth behavior was also verified against GitLab CE 19.6.4 (CI jobs/runners and Enterprise/Premium `requested_changes` merge blocking were not measured against a live instance); no automated run against a real forge. `publish` was also tried by hand on Forgejo 17.0.5 |

## Race-test results

CI runs `go test -race` on `./...` with Go 1.27.5 in two places:

- job `checks` of
  [CI](https://github.com/mikomiel/pr-guard/actions/workflows/ci.yml?query=branch%3Amain),
  on `ubuntu-24.04`, for every pull request, and for a push to `main` that is not
  an automatic merge;
- the jobs `macos`, which share the packages, of
  [Extended checks](https://github.com/mikomiel/pr-guard/actions/workflows/extended-checks.yml?query=branch%3Amain),
  on `macos-15-intel`, for a pull request that changes Go files, modules, fuzz inputs
  or that workflow, and once a day for `main`.

An automatic merge starts no run on `main`. Its results are on its pull request.
The release workflow runs no tests. A release commit changes no Go code, so for
macOS use the pull request of the last commit before it that changed Go code. That
pull request had to be up to date, so its run tested the merged files. To test
`main` without waiting for the daily run, start Extended checks by hand.
The race detector does not check external programs built for `TestConformance`.
`TestBuiltWorkflow` and `TestBuiltInWorkflow` forward `-race` when the test binary
runs with `-race` (`cmd/pr-guard/testhelpers_test.go`).

## Install and upgrade

Static Go binaries are distributed via GitHub Releases, `go install`, and PyPI
platform wheels (`uv tool install mm-pr-guard` or `uvx mm-pr-guard mcp`). For standalone
release-archive installs, `pr-guard update` verifies `SHA256SUMS` and runs
`gh attestation verify` automatically before swapping binaries; see
[upgrading.md](upgrading.md) for all install methods.

## Verify a release

The inputs of a release build are the tagged commit, the Go version, the modules in
`go.mod` with their checksums in `go.sum`, the
[`release-go` action](https://github.com/mikomiel/exactmerge/blob/main/docs/release-actions.md#go-programs)
of ExactMerge at the commit in [release.yml](../.github/workflows/release.yml),
and `scripts/build_wheels.py` for the PyPI wheels.

The release workflow publishes the wheels to PyPI with trusted publishing and
attaches the same files to the GitHub Release and `SHA256SUMS`. The `finalize` job
refuses to publish the release unless PyPI already serves exactly those wheels. To
check a published wheel, run `pip download --no-deps mm-pr-guard==X.Y.Z` in a clean
environment and compare its SHA-256 with `SHA256SUMS`.

After the GitHub Release is published, the `registry` job validates and publishes
`server.json` to the [MCP registry](https://registry.modelcontextprotocol.io) through
GitHub OIDC. The entry points at the PyPI package `mm-pr-guard`, and the registry reads
the `mcp-name` marker in the published PyPI README.

`gh` must be logged in (`gh auth login`), and the `gh attestation verify` command
below needs GitHub CLI 2.68.0 or later. Without them, download the archive and
`SHA256SUMS` from the [release page](https://github.com/mikomiel/pr-guard/releases/latest)
and check only the checksums. They do not prove who built the archive. The macOS programs
are not notarized by Apple, so macOS can block a copy that you download with a browser.
Use `gh` there. The wheel files attached to the release are the ones published to
PyPI for the same version.

Replace `X.Y.Z` with the release and `linux_amd64` with your platform. Check the
checksums and the provenance, and stop if a check fails. The last two commands need Go
and Git. On Windows the archive is `pr-guard_X.Y.Z_windows_amd64.tar.gz` and the program
inside is `pr-guard_X.Y.Z_windows_amd64/pr-guard.exe`; pass that path to `go version -m`.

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

The program is `pr-guard_X.Y.Z_linux_amd64/pr-guard` on Linux and
`pr-guard_X.Y.Z_windows_amd64/pr-guard.exe` on Windows.

`go version -m` shows the Go version in its first line, the release in the `mod`
line and each module with its checksum in a `dep` line. In the `build` lines,
`GOOS` and `GOARCH` are the platform, `vcs.revision` must be the commit that
`git ls-remote` prints, and `vcs.modified` must be `false`.

To rebuild, use Linux, the Go version that the program shows and default Go settings.
`ACTION_COMMIT` is the 40-digit commit after `release-go@` in
`.github/workflows/release.yml` of the tag. For `python3`, use the `python-version` in
`actions/release-go/action.yml` of ExactMerge at that commit, or Python 3.12 if that
file names none. If the tag has `scripts/build_release.sh`, run
`bash scripts/build_release.sh X.Y.Z ../rebuilt` in place of the commands between
`go mod verify` and `sha256sum`:

```sh
git clone https://github.com/mikomiel/pr-guard.git pr-guard-source
cd pr-guard-source
git checkout vX.Y.Z
go mod download
go mod verify
git clone https://github.com/mikomiel/exactmerge.git ../exactmerge
git -C ../exactmerge checkout --detach ACTION_COMMIT
GO_VERSION=X.Y.Z GO_PACKAGES=./cmd/pr-guard GO_TARGETS=linux/amd64 GO_OUTPUT=../rebuilt \
  python3 -I ../exactmerge/actions/release-go/release_go.py
sha256sum ../rebuilt/pr-guard_*.tar.gz
```

Compare the line with `SHA256SUMS`. The action says that the same commit gives the same
bytes with the same Go, Python and zlib. No job compares them on its own, but a
maintainer can run the release workflow again on the tag. That run fails if its
files differ from the published ones. If only the archives differ, compare the programs
inside them: the compressed bytes can depend on zlib.
