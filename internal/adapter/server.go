// Package adapter exposes the read-only example through MCP.
package adapter

import (
	"context"
	"runtime/debug"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	versionKey = "io.github.mikomiel/pr-guard-version"
	outcomeKey = "io.github.mikomiel/pr-guard-outcome"
)

// BuildVersion is the release that Go recorded in this program. It is the tag
// for `go install` and for a build of a tagged commit, and "dev" without a record.
func BuildVersion() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	return releaseVersion(info.Main.Version)
}

func releaseVersion(module string) string {
	if module == "" || module == "(devel)" {
		return "dev"
	}
	return strings.TrimPrefix(module, "v")
}

// NewServer creates a separate catalog for one connection. There is no live backend.
func NewServer() *mcp.Server {
	return newServer(Example)
}

func newServer(backend contract.Backend) *mcp.Server {
	return resolvedServer(func(Identity) Target {
		return Target{Version: contract.Version, Backend: backend}
	})
}

func resolvedServer(resolve Resolver) *mcp.Server {
	backend := resolve.sessions()
	s := mcp.NewServer(&mcp.Implementation{Name: "pr-guard", Version: BuildVersion()}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{},
	})
	addRead[pullInput, contract.CheckSummary](s, backend, contract.Status, "Read a synthetic PR check at a fixed commit. Not merge authorization.")
	addRead[struct{}, contract.LaneList](s, backend, contract.Lanes, "List synthetic workspaces and their PR heads.")
	addRead[pullInput, contract.RequiredChecks](s, backend, contract.PublishRequirements, "List checks required for the synthetic change. Does not publish.")
	addRead[pullInput, contract.PullState](s, backend, contract.WorkflowStatus, "Read the synthetic PR state and draft flag.")
	addRead[pullInput, contract.CheckResult](s, backend, contract.CIStatus, "Read the synthetic check result, run and attempt.")
	addRead[waitInput, contract.Event](s, backend, contract.WaitEvent, "Wait for the synthetic CI completion after a cursor or return a timeout.")
	s.AddReceivingMiddleware(inputErrors)
	return s
}

// The SDK may reject arguments before it calls a typed tool. Keep its input
// diagnostics (which can include caller data) off the wire.
func inputErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if r, ok := result.(*mcp.CallToolResult); ok && err == nil && r != nil && r.IsError && r.Meta[outcomeKey] == nil {
			return toolResult(contract.Invalid), nil
		}
		return result, err
	}
}

func toolResult(outcome contract.Outcome) *mcp.CallToolResult {
	r := &mcp.CallToolResult{Meta: mcp.Meta{outcomeKey: string(outcome)}}
	if outcome != contract.OK {
		r.IsError = true
		r.Content = []mcp.Content{&mcp.TextContent{Text: string(outcome)}}
	}
	return r
}

func addRead[In any, Out contract.Payload](s *mcp.Server, backend func(*mcp.ServerSession) contract.Backend, op contract.Operation, description string) {
	mcp.AddTool(s, &mcp.Tool{
		Name: string(op), Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		version := 1 // Calls predating explicit contract versions stay on v1.
		if raw, ok := req.Params.Meta[versionKey]; ok {
			value, _ := raw.(string)
			n, err := strconv.Atoi(value)
			if err != nil || strconv.Itoa(n) != value {
				return toolResult(contract.Invalid), zero, nil
			}
			version = n
		}
		args := req.Params.Arguments
		if op == contract.Lanes && args == nil {
			args = []byte("{}")
		}
		r := contract.Read(ctx, backend(req.Session), version, op, args)
		if r.Outcome != contract.OK {
			return toolResult(r.Outcome), zero, nil
		}
		out, ok := r.Data.(Out)
		if !ok {
			return toolResult(contract.Uncertain), zero, nil
		}
		return toolResult(contract.OK), out, nil
	})
}
