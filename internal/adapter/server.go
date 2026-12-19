// Package adapter exposes the read-only example through MCP.
package adapter

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// NewServer creates a separate catalog for one connection. There is no live backend.
func NewServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "pr-guard", Version: "dev"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{},
	})
	addRead(s, "status", "Read a synthetic PR check at a fixed commit. Not merge authorization.", status)
	addRead(s, "lanes", "List synthetic workspaces and their PR heads.", lanes)
	addRead(s, "publish_requirements", "List checks required for the synthetic change. Does not publish.", requirements)
	addRead(s, "workflow_status", "Read the synthetic PR state and draft flag.", workflow)
	addRead(s, "ci_status", "Read the synthetic check result, run and attempt.", ci)
	addRead(s, "wait_event", "Wait for the synthetic CI completion after a cursor or return a timeout.", waitEvent)
	return s
}

func addRead[In, Out any](s *mcp.Server, name, description string, read func(context.Context, In) (Out, error)) {
	mcp.AddTool(s, &mcp.Tool{
		Name: name, Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		out, err := read(ctx, in)
		return nil, out, err
	})
}
