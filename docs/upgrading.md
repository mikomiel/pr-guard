# Upgrading `pr-guard`

Update checks and self-updates are strictly on-demand CLI commands. `pr-guard` never checks for updates or downloads release assets during MCP startup or tool execution.

## Check for a newer version

```sh
pr-guard check-update
```

By default, stdout is JSON (`outcome`, `current_version`, `latest_version`, `status`, `update_available`, `release_url`, `install_method`, `update_command`). Pass `--text` for a human-readable summary on success; on failure, `--text` still writes `{"outcome":...}` JSON to stdout and a value-free diagnostic to stderr.

`status` is `update_available`, `up_to_date`, or `dev_build` for a program without a semver version. A prerelease or a changed build is compared by its version.

Exit codes: `0` ok, `2` invalid flags, `3` refused (network, HTTP, TLS, redirect, oversize, or invalid release metadata), `4` output failure, `130` canceled.

## Upgrade by install method

| Install method | Command |
| --- | --- |
| Standalone release archive (Linux/macOS, `amd64`/`arm64`) | `pr-guard update` (dry-run: `pr-guard update --check`) |
| `uv tool` | `uv tool upgrade mm-pr-guard` |
| `uvx` | `uvx --refresh mm-pr-guard version` (or pass your subcommand) |
| `pipx` | `pipx upgrade mm-pr-guard` |
| Claude Code plugin | Runs `pr-guard` from `PATH`; upgrade that executable via its own install method and update the plugin via Claude Code's plugin manager |
| Homebrew | `brew upgrade pr-guard` |
| Nix | Update the flake input or package channel |
| Container image | Pull the new container image digest |
| `go install` | `go install github.com/mikomiel/pr-guard/cmd/pr-guard@latest` |

`pr-guard update` detects `uv_tool`, `uvx`, `pipx`, `claude_plugin`, `homebrew`, `nix`, and `container` installs and refuses them with exit `3` and the matching upgrade command above (making zero network calls and zero disk writes). The PyPI distribution is `mm-pr-guard`, and `uv tool install mm-pr-guard` installs the `pr-guard` command. A `go install` binary under `GOPATH/bin` has no distinct marker and is reported as `standalone`; upgrade it with `go install` instead of `pr-guard update`.

### Container detection caveat

Container detection checks `/.dockerenv`, `/run/.containerenv`, non-empty `KUBERNETES_SERVICE_HOST` / `container` environment variables, and Linux `/proc/1/cgroup` runtime tokens (`docker`, `kubepods`, `containerd`, `crio`, `libpod`, `lxc`, `buildkit`). A markerless non-Kubernetes container running on cgroup v2 with none of those signals can still appear as `standalone`; in that case, pull a new image digest instead of running `pr-guard update`.

## Attested standalone self-update

```sh
pr-guard update --check              # resolve target version without downloading assets
pr-guard update                      # install the latest release
pr-guard update --version X.Y.Z      # install one specific release (no leading v)
```

`pr-guard update` fails closed at every gate and has **no checksum-only fallback**:

1. **Install-method gate:** refuses non-`standalone` installs (`uv_tool`, `uvx`, `pipx`, `claude_plugin`, `homebrew`, `nix`, `container`).
2. **Platform gate:** supports `linux`/`darwin` on `amd64`/`arm64` only (refuses Windows and other targets).
3. **No-downgrade gate:** refuses targets older than a semver `current_version`; returns `up_to_date` with zero downloads when equal. The order is that of SemVer 2.0.0: a prerelease or pseudo-version is older than its release, and build metadata such as `+dirty` does not count. A build without a semver version, such as `dev`, can update to any release.
4. **Hardened HTTPS downloads:** fetches `SHA256SUMS` (max 64 KiB) and the platform `.tar.gz` (max 64 MiB) over TLS 1.2+ with at most 2 allowlisted HTTPS redirects (`Authorization` stripped on redirect).
5. **SHA-256 verification:** verifies the archive digest in constant time against `SHA256SUMS` inside a private `0700` temp directory (rejects missing or duplicate entries).
6. **Mandatory build provenance attestation:** requires GitHub CLI `gh` `>= 2.68.0` and runs `gh attestation verify` against `--repo mikomiel/pr-guard`, `--signer-workflow mikomiel/pr-guard/.github/workflows/release.yml`, and `--source-ref refs/tags/vX.Y.Z`. If `gh` is missing or verification fails, the update aborts before extraction.
7. **Safe extraction and staging:** extracts only the exact single regular binary entry into the executable's directory via `os.OpenRoot`, stripping unsafe mode bits and cleaning up temporary files on any failure.
8. **Pre-swap self-check:** runs `<staged> version` and verifies `name == "pr-guard"` and `version == X.Y.Z` before performing an atomic rename.

## Rollback

Because `pr-guard update` refuses downgrades, roll back by reinstalling the previous release manually:

- **`uv tool` / `pipx`:** reinstall the pinned version explicitly (`uv tool install --force mm-pr-guard==PREV.Y.Z` or `pipx install --force mm-pr-guard==PREV.Y.Z`).
- **Standalone archive:** download `vPREV.Y.Z`, verify `SHA256SUMS` and `gh attestation verify` as shown in [Verify a release](releases.md#verify-a-release), and replace the binary.
- **Containers:** revert to the previous image digest.

Restart any running MCP client after upgrading or rolling back so it spawns the new executable.

See also: [Releases](releases.md), [Client configuration](clients.md), and [Agent setup](agent-setup.md).
