package main

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const usage = `pr-guard serves synthetic pull request reads. It never contacts a forge.

Usage:
  pr-guard help                        Show this text (also --help, -h)
  pr-guard version                     Print the program and contract versions
  pr-guard doctor                      Check the MCP server and the backend
  pr-guard tools                       List the available reads and their schemas
  pr-guard read [--version N] NAME     Run one read with JSON arguments from stdin
  pr-guard mcp                         Serve MCP over stdio

Example:
  printf '%s\n' '{"pull_request":1}' | pr-guard read status

All commands except help and mcp write JSON to stdout. Diagnostics go to stderr.
Exit codes: 0 success, 1 MCP session failed (mcp only), 2 invalid request,
3 refused, 4 uncertain or I/O failure, 130 canceled.
`

const helpHint = `. Run "pr-guard help" for usage.`

func wantsHelp(args []string) bool {
	if len(args) == 2 && (args[0] == "read" || args[0] == "doctor") {
		return args[1] == "--help" || args[1] == "-h"
	}
	return len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h")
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

// diagnosis extends the status response that doctor has always returned.
type diagnosis struct {
	contract.Response
	Build     string                      `json:"build_version"`
	Go        string                      `json:"go_version"`
	Contract  int                         `json:"contract_version"`
	Protocols []string                    `json:"mcp_protocol_versions"`
	Backend   string                      `json:"backend"`
	Note      string                      `json:"note,omitempty"`
	Checks    map[string]contract.Outcome `json:"checks"`
}

func doctor(ctx context.Context, server *mcp.Server, backend contract.Backend) diagnosis {
	c, err := inspect(ctx, server)
	d := diagnosis{
		Response: contract.Read(ctx, backend, contract.Version, contract.Status, []byte(`{"pull_request":1}`)),
		Build:    c.build, Go: runtime.Version(), Contract: contract.Version, Protocols: c.protocols,
		Backend: "unknown",
	}
	d.Checks = map[string]contract.Outcome{"mcp_server": inspectOutcome(ctx, err), "backend_read": d.Outcome}
	if backend == nil {
		d.Backend = "none"
	}
	var data struct {
		Synthetic bool `json:"synthetic"`
	}
	if raw, err := json.Marshal(d.Data); err == nil && json.Unmarshal(raw, &data) == nil && data.Synthetic {
		d.Backend = "synthetic"
		d.Note = "The backend is synthetic. Results are example data, not a real repository or forge."
	}
	if d.Outcome == contract.OK && d.Checks["mcp_server"] != contract.OK {
		d.Outcome, d.Data = d.Checks["mcp_server"], nil
	}
	return d
}
