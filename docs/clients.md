# Client configuration

Each client below starts `pr-guard` over stdio. Install it first via `uv tool install mm-pr-guard` (which installs the `pr-guard` command), `uvx mm-pr-guard mcp`, `go install`, or a [release archive](../README.md#install).

For real repositories, append `["--config", "/absolute/path/to/config.toml"]` to `args` (or pass `--backend /absolute/path/to/program`). Without either option, every answer is synthetic example data. If a client cannot find `pr-guard`, pass its absolute path as `command` (`command -v pr-guard`, or `(Get-Command pr-guard).Source` in PowerShell).

Client formats below follow each client's configuration schema and were not executed inside every client application.

## Claude Code

Project `.mcp.json`:

```json
{
  "mcpServers": {
    "pr-guard": {
      "type": "stdio",
      "command": "uvx",
      "args": ["mm-pr-guard", "mcp"],
      "env": {}
    }
  }
}
```

For a direct binary with the built-in backend:

```json
{
  "mcpServers": {
    "pr-guard": {
      "type": "stdio",
      "command": "/absolute/path/to/pr-guard",
      "args": ["mcp", "--config", "/absolute/path/to/config.toml"]
    }
  }
}
```

### Claude Code marketplace plugin

This repository ships [`.claude-plugin/marketplace.json`](../.claude-plugin/marketplace.json), bundling the `pr-guard` MCP server and skill together. Add the repository as a marketplace source in Claude Code and install the `pr-guard` plugin; it launches `pr-guard mcp` and exposes the skill from `internal/plugin/skills/pr-guard`.

## Claude Desktop

- macOS: `~/Library/Application Support/Claude/claude_desktop_config.json`
- Linux: `~/.config/Claude/claude_desktop_config.json`
- Windows: `%APPDATA%\Claude\claude_desktop_config.json`

Apps launched from a desktop menu may not inherit your shell `PATH`, so use an absolute path:

```json
{
  "mcpServers": {
    "pr-guard": {
      "command": "/absolute/path/to/pr-guard",
      "args": ["mcp", "--config", "/absolute/path/to/config.toml"]
    }
  }
}
```

Restart Claude Desktop after editing the file. (On Windows, `go install` works for synthetic reads, while `--config` and `--backend` require Linux or macOS.)

## Cursor

Project `.cursor/mcp.json`, or `~/.cursor/mcp.json` globally:

```json
{
  "mcpServers": {
    "pr-guard": {
      "type": "stdio",
      "command": "uvx",
      "args": ["mm-pr-guard", "mcp"]
    }
  }
}
```

To connect a real forge, switch to the absolute binary path and `["mcp", "--config", "/absolute/path/to/config.toml"]`.

## VS Code Copilot

Workspace `.vscode/mcp.json`, or VS Code's user `mcp.json` (open with the `MCP: Open User Configuration` command):

```json
{
  "servers": {
    "pr-guard": {
      "type": "stdio",
      "command": "uvx",
      "args": ["mm-pr-guard", "mcp"]
    }
  }
}
```

Use `["mcp", "--config", "/absolute/path/to/config.toml"]` with an absolute `command` path for real pull requests.

## Codex CLI

`~/.codex/config.toml`, or `.codex/config.toml` in a trusted project:

```toml
[mcp_servers.pr-guard]
command = "uvx"
args = ["mm-pr-guard", "mcp"]
```

With a local binary and configuration file:

```toml
[mcp_servers.pr-guard]
command = "/absolute/path/to/pr-guard"
args = ["mcp", "--config", "/absolute/path/to/config.toml"]
```

## OpenCode

`opencode.json` (project or global config):

```json
{
  "mcp": {
    "pr-guard": {
      "type": "local",
      "command": ["uvx", "mm-pr-guard", "mcp"],
      "enabled": true
    }
  }
}
```

For real pull requests:

```json
{
  "mcp": {
    "pr-guard": {
      "type": "local",
      "command": ["/absolute/path/to/pr-guard", "mcp", "--config", "/absolute/path/to/config.toml"],
      "enabled": true
    }
  }
}
```

## Any other stdio client

Launch one `pr-guard` process per client over stdin/stdout with `args` set to `["mcp"]` (synthetic) or `["mcp", "--config", "/absolute/path/to/config.toml"]` (built-in backend). Do not point two unrelated clients at the same workspace lease; each MCP connection gets its own session identity.

Verify any setup from the shell with:

```sh
pr-guard doctor --config /absolute/path/to/config.toml
```

Add `--probe` to send an opt-in read-only connectivity check to the configured forge.

## Install the skill

`pr-guard` serves its workflow guide directly over MCP as `skill://pr-guard/SKILL.md`. For clients that load skills from a directory on disk, install the matching version explicitly:

```sh
pr-guard install-skill --target claude    # also: codex, opencode, cursor, pi
```

Pass `--dir DIR` to override the destination directory, or `--force` to overwrite an existing file. To inspect the Markdown text without writing to disk, run `pr-guard skill`.

See also: [Agent setup](agent-setup.md), [Command line](cli.md), and [Upgrading](upgrading.md).
