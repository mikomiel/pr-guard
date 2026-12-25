# GitHub backend

**Example, reads only.** This [backend program](../../docs/contract.md#backend-programs)
answers `status`, `ci_status` and `workflow_status` for one repository on github.com.
It starts your installed [`gh`](https://cli.github.com) and sends only GET requests.
It turns off the telemetry of `gh`.

## First call

You need Linux or macOS, Go 1.27.5 and a `gh` that is logged in. Run this in a checkout
of pr-guard. The adapter gives the program no `HOME`, so a wrapper script sets it:

```sh
dir="$HOME/pr-guard-gh"
go build -o "$dir/" ./cmd/pr-guard ./examples/gh-backend
cat > "$dir/backend.sh" <<END
#!/bin/sh
export HOME="$HOME" PATH="$(dirname "$(command -v gh)"):/usr/bin:/bin"
exec "$dir/gh-backend" mikomiel/pr-guard
END
chmod 700 "$dir/backend.sh"
printf '%s\n' '{"pull_request":96}' | "$dir/pr-guard" read --backend "$dir/backend.sh" status
```

```json
{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"pr-guard","pull_request":96,"head":"882b6c7d772dbc2eb3d98198a48fb08694034166","conclusion":"success"}}
```

If the answer says that `gh` is not logged in, but it works in your shell, your login
needs another variable in the script, for example `GH_CONFIG_DIR`, or on Linux
`DBUS_SESSION_BUS_ADDRESS` for a system keyring. Never write a token into the script.

To read another repository, change `mikomiel/pr-guard` in the script. A request cannot
do that. The `repository` in requests and results is the name without the owner, in
lowercase, with `-` for each dot and without `-` or `_` at the start.

For an [MCP client](../../README.md#connect-an-mcp-client), use the absolute paths:

```json
{"mcpServers":{"pr-guard":{"type":"stdio","command":"/absolute/path/to/pr-guard-gh/pr-guard","args":["mcp","--backend","/absolute/path/to/pr-guard-gh/backend.sh"]}}}
```

## Limits

- The program can read whatever the login of `gh` can read. Use a login with few rights,
  and let only yourself change the wrapper. The program itself never handles the token.
- `status` combines all checks that GitHub shows for the head commit. The first of
  `failure`, `canceled`, `pending`, `success` and `skipped` that occurs is the result. It
  does not know which checks are required, or an app that has not reported yet.
- If a workflow ran more than once for a commit, the checks of every run count. An old
  failure or cancellation can therefore remain, although the contract asks a backend to
  leave it out. A neutral check counts as skipped.
- `workflow_status` has no `next_step` and no `findings`.
- Everything else is refused with `backend_unavailable`, also `lanes`, all
  workspace operations and therefore `pr-guard doctor`.
- It also refuses if `gh` fails, needs more than a minute, or returns data that is
  incomplete or unknown. A message in `problems` says why.
