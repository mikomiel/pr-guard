# Quick start

In a few minutes your coding agent reads the state and the check results of your real
pull or merge requests, on Forgejo 17 or later, on github.com, or on GitLab. It needs Linux or macOS. The
built-in backend that does this is experimental.

**Before you give it a token:** an agent that runs as your account can read the token
file and go around pr-guard. Read
[what pr-guard protects and what it does not](design/built-in-backend-trust.md).

## 1. Install

For Forgejo and GitHub you need pr-guard 0.13.0 or later. GitLab support is not yet in
a published release (the latest release in `CHANGELOG.md` is `0.14.1`), so build from
`main` until the next release is published. With `uv` (no Go toolchain needed):

```sh
uv tool install mm-pr-guard
```

You can also run it without installing via `uvx mm-pr-guard mcp`, download a release
archive, or build with Go 1.27.5 or later:

```sh
go install github.com/mikomiel/pr-guard/cmd/pr-guard@latest
```

The commands below need `pr-guard` on your `PATH`. See
[Install in the README](../README.md#install) for wheel platforms, release archives,
and where Go puts the binary.

## 2. Create a token

- **Forgejo:** in your user settings, under "Applications", create an access token with
  only the scope `read:repository`.
- **GitHub, public repository:** a fine-grained personal access token with read access
  to public repositories.
- **GitHub, private repository:** a classic token with the scope `repo`. It can also
  write, so protect it. [Why not a fine-grained one](configuration.md#github).
- **GitLab:** a Personal, Project, or Group Access Token with the scopes `read_api` and
  `read_repository`, and Reporter role or higher (on GitLab CE 19.6.4 `read_api`
  already grants `:download_code`, while `read_repository` keeps Git-over-HTTP fetch
  working across versions and policies). See [GitLab](configuration.md#gitlab).

Make a private file for it:

```sh
mkdir -p "$HOME/.config/pr-guard"
chmod 700 "$HOME/.config/pr-guard"
(umask 077 && touch "$HOME/.config/pr-guard/token")
chmod 600 "$HOME/.config/pr-guard/token"
```

Open `~/.config/pr-guard/token` in an editor, paste the token on one line and save. Do
not type the token in a command: your shell can keep it in its history.

## 3. Write the configuration

Replace `https://forge.example` with the address of your Forgejo, and `owner/name`
with your repository. `sample` is the short name that the agent sees.

```sh
cat >"$HOME/.config/pr-guard/config.toml" <<END
version = 1

[forge]
kind = "forgejo"
url = "https://forge.example"
token = { file = "$HOME/.config/pr-guard/token" }

[[repositories]]
alias = "sample"
repository = "owner/name"
END
chmod 600 "$HOME/.config/pr-guard/config.toml"
```

For GitHub, change these two lines of the file:

```toml
kind = "github"
url = "https://github.com"
```

For GitLab, set `kind = "gitlab"`, set `url` to your GitLab server address (for example
`https://gitlab.example`, including any subpath prefix), and set `repository` to the
project path (including nested groups such as `group/subgroup/project`).

Check the file:

```sh
pr-guard config check --config "$HOME/.config/pr-guard/config.toml"
```

```json
{"outcome":"ok","repositories":[{"alias":"sample","secret_scan":null}]}
```

`null` is fine for reads. This check does not contact the forge.

As optional helpers, `pr-guard config init` writes a new `0600` starter file without
overwriting an existing file, and `pr-guard doctor --probe --config FILE` sends an
opt-in read-only probe to verify forge access and repository visibility. See the
[agent setup guide](agent-setup.md) for the step-by-step walkthrough.

## 4. Read a pull request

Replace 7 with the number of one of your pull requests:

```sh
printf '%s\n' '{"pull_request":7}' | pr-guard read --config "$HOME/.config/pr-guard/config.toml" ci_status
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"0123456789abcdef0123456789abcdef01234567","checks":[{"name":"CI / test (pull_request)","conclusion":"success"}]}}
```

`backend_unavailable` here usually means a wrong address, token or permission. The
[refusals](cli.md#built-in-backend) list the other causes. `not_found` for
`pull_request` can also mean a wrong `owner/name`, or a token that cannot see it.

`status` answers `pending` until you name the checks that must pass. Add this line at
the end of the file, in the repository entry, with the names exactly as `ci_status`
printed them. On GitHub a name is plain, such as `test`
([required checks](workspaces.md#required-checks)):

```toml
required_checks = ["CI / test (pull_request)"]
```

## 5. Connect your MCP client

Print the entry with the absolute paths of your computer:

```sh
cat <<END
{"mcpServers":{"pr-guard":{"type":"stdio","command":"$(command -v pr-guard)","args":["mcp","--config","$HOME/.config/pr-guard/config.toml"]}}}
END
```

For Claude Code, save it as `.mcp.json` in your project root, or add the `pr-guard`
entry to the file that is there, and approve the server when asked. For another client,
use the same command and arguments, as in the
[Codex example](../examples/codex.config.toml). Restart the client and ask it for the
checks of your pull request with the pr-guard `ci_status` tool.

## What does not work yet

On GitHub and GitLab, `wait_event` works only with `"until":"settled"`, see
[waiting](workspaces.md#waiting).

With this configuration the backend only reads. For Forgejo, GitHub, and GitLab repositories it can also make
separate working directories for agents, see [workspaces](workspaces.md#workspaces),
[publish](workspaces.md#publish) from them, [hold](workspaces.md#holds) their pull/merge requests and
[retire](workspaces.md#retire) them. That needs more settings, and to publish and to hold also a
second token with write access: see the
[complete example](workspaces.md#publish).

More: [all operations of the built-in backend](cli.md#built-in-backend) and
[every key of the configuration file](configuration.md#configuration-file).
