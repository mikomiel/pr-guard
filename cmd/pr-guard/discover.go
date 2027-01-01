package main

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"strings"

	"github.com/mikomiel/pr-guard/internal/backend"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const usage = `pr-guard serves pull request reads. By default they describe a synthetic example.

Usage:
  pr-guard help                        Show this text (also --help, -h)
  pr-guard version                     Print the program and contract versions (also --version)
  pr-guard skill                       Print the embedded pr-guard skill as Markdown
  pr-guard install-skill --target NAME [--dir DIR] [--force]
                                       Install the skill for claude, codex, opencode, cursor or pi
  pr-guard check-update [--text]       Check GitHub Releases for a newer version
  pr-guard update [--check] [--version X.Y.Z]
                                       Update a standalone install with attestation
  pr-guard doctor [--probe]            Check the MCP server and the backend
                                       (--probe requires --config FILE; read-only forge check)
  pr-guard tools                       List the available tools and their schemas
  pr-guard read [--version N] NAME     Run one read with JSON arguments from stdin
  pr-guard mcp                         Serve MCP over stdio
  pr-guard config check --config FILE  Check the configuration file
  pr-guard config init --out FILE (--forge forgejo --url URL | --forge github [--url URL] | --forge gitlab --url URL) --alias NAME --repo OWNER/NAME [--token-file FILE] [--state-dir DIR] [--workspace-dir DIR] [--principal NAME]
                                       Write a starter 0600 configuration file (--url required for forgejo and gitlab; defaults to https://github.com for github)
  pr-guard cleanup --config FILE [--unstarted-max-age-seconds N]
                                       Remove landed (and old unstarted) workspaces
  pr-guard run --config FILE HANDLE PROGRAM [ARG...]
                                       Run a program while it locks a workspace
  pr-guard backend --config FILE       Answer one request as the built-in backend

NAME is lanes, status, publish_requirements, workflow_status, ci_status or
wait_event.

mcp, read, doctor and tools accept --backend PATH once after the command. PATH is
the absolute path of the program that answers the requests. Write two arguments,
not --backend=PATH.

With --backend, mcp also offers workspace tools. Most of them change things.

The same commands accept --config FILE instead of --backend. It selects the
built-in backend. It is experimental: it reads pull requests and checks from
Forgejo, GitHub or GitLab. For Forgejo and GitHub it also creates, lists, claims, previews, refreshes,
resolves and retires workspaces, publishes from them and holds pull requests. FILE is the
absolute path of a TOML file that other users cannot write. pr-guard starts
"backend" itself.

With --backend or --config, those commands also accept --max-programs N (2 to
128, default 16) and --max-waits N (1 to 127, default 8, less than
--max-programs) once each, as two arguments. With --config they override
max_programs and max_waits from the file.

Example:
  printf '%s\n' '{"pull_request":1}' | pr-guard read status

run is for the operator and is no MCP tool. PROGRAM is an absolute path. run
starts it in the workspace and ends with its exit code, not with one of those below.

cleanup is for the operator and is no MCP tool. It removes only workspaces whose
work has landed and has no force or discard option.

All commands except help, skill, mcp, run and check-update --text (text on success, JSON on failure) write JSON to stdout. Diagnostics go to stderr.
Exit codes: 0 success, 1 MCP session failed (mcp only), 2 invalid request,
3 refused, 4 uncertain or I/O failure, 130 canceled.
`

const helpHint = `. Run "pr-guard help" for usage.`

func wantsHelp(args []string) bool {
	if len(args) == 3 && args[0] == "config" && (args[1] == "check" || args[1] == "init") {
		return args[2] == "--help" || args[2] == "-h"
	}
	if len(args) == 2 && slices.Contains([]string{"version", "skill", "install-skill", "check-update", "update", "doctor", "tools", "read", "mcp", "backend", "config", "cleanup", "run"}, args[0]) {
		return args[1] == "--help" || args[1] == "-h"
	}
	return len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h")
}

func parseDoctorProbe(args []string) (bool, string) {
	if len(args) == 1 {
		return false, ""
	}
	if len(args) == 2 && args[1] == "--probe" {
		return true, ""
	}
	if len(args) >= 2 && strings.HasPrefix(args[1], "--probe=") {
		return false, "--probe takes no value" + helpHint
	}
	if len(args) > 2 && args[1] == "--probe" && args[2] == "--probe" {
		return false, "use --probe only once" + helpHint
	}
	return false, "unexpected argument" + helpHint
}

// knownRead lets the command line reject a name before it waits for stdin.
func knownRead(op contract.Operation) bool {
	switch op {
	case contract.Status, contract.Lanes, contract.PublishRequirements,
		contract.WorkflowStatus, contract.CIStatus, contract.WaitEvent:
		return true
	}
	return false
}

// catalog is what an MCP client learns from the server.
type catalog struct {
	build     string
	protocols []string
	tools     []*mcp.Tool
}

// inspect asks the server over an in-memory connection, so the command line
// reports the definitions that MCP clients receive.
func inspect(ctx context.Context, server *mcp.Server) (catalog, error) {
	var c catalog
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		return c, err
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "pr-guard-cli", Version: "1"}, nil).Connect(ctx, ct, nil)
	if err != nil {
		return c, err
	}
	defer cs.Close()
	if info := cs.InitializeResult().ServerInfo; info != nil {
		c.build = info.Version
	}
	found, err := cs.Discover(ctx, nil)
	if err != nil {
		return c, err
	}
	c.protocols = found.SupportedVersions
	for tool, err := range cs.Tools(ctx, nil) {
		if err != nil {
			return c, err
		}
		c.tools = append(c.tools, tool)
	}
	if len(c.tools) == 0 {
		return c, errors.New("no tools")
	}
	return c, nil
}

func inspectOutcome(ctx context.Context, err error) contract.Outcome {
	switch {
	case err == nil:
		return contract.OK
	case ctx.Err() != nil:
		return contract.Canceled
	default:
		return contract.Uncertain
	}
}

// diagnosis extends the response to the read that checks the backend.
type diagnosis struct {
	contract.Response
	Build     string                      `json:"build_version"`
	Go        string                      `json:"go_version"`
	Contract  int                         `json:"contract_version"`
	Protocols []string                    `json:"mcp_protocol_versions"`
	Backend   string                      `json:"backend"`
	Note      string                      `json:"note,omitempty"`
	Checks    map[string]contract.Outcome `json:"checks"`
	Probe     *backend.ProbeReport        `json:"probe,omitempty"`
}

func doctorWithProbe(ctx context.Context, server *mcp.Server, b contract.Backend, configPath string) diagnosis {
	d := doctor(ctx, server, b, true)
	cfg, err := config.Load(configPath)
	if err != nil {
		d.Checks["forge_probe"] = contract.Refused
		if d.Outcome == contract.OK {
			d.Outcome = contract.Refused
			d.Data = nil
		}
		return d
	}
	p := backend.Probe(ctx, cfg)
	d.Probe = &p
	d.Checks["forge_probe"] = p.Outcome
	if d.Outcome == contract.OK && p.Outcome != contract.OK {
		d.Outcome = p.Outcome
		d.Data = nil
	}
	return d
}

func doctor(ctx context.Context, server *mcp.Server, backend contract.Backend, program bool) diagnosis {
	c, err := inspect(ctx, server)
	op, args := contract.Status, `{"pull_request":1}`
	if program { // It does not need to have that pull request.
		op, args = contract.Lanes, `{}`
	}
	d := diagnosis{
		Response: contract.Read(ctx, backend, contract.Version, op, []byte(args)),
		Build:    c.build, Go: runtime.Version(), Contract: contract.Version, Protocols: c.protocols,
		Backend: "unknown",
	}
	d.Checks = map[string]contract.Outcome{"mcp_server": inspectOutcome(ctx, err), "backend_read": d.Outcome}
	if backend == nil {
		d.Backend = "none"
	}
	if program {
		d.Backend = "program"
	}
	if status, ok := d.Data.(contract.CheckSummary); ok && status.Synthetic {
		d.Backend = "synthetic"
		d.Note = "The backend is synthetic. Results are example data, not a real repository or forge."
	}
	if d.Outcome == contract.OK && d.Checks["mcp_server"] != contract.OK {
		d.Outcome, d.Data = d.Checks["mcp_server"], nil
	}
	return d
}
