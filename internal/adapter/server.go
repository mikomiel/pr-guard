// Package adapter exposes the read-only example through MCP.
package adapter

import (
	"context"
	"errors"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type statusInput struct {
	PullRequest int `json:"pull_request" jsonschema:"Positive pull request number. The example contains only PR 1."`
}

type observation struct {
	Synthetic   bool   `json:"synthetic"`
	PullRequest int    `json:"pull_request"`
	Head        string `json:"head"`
	Check       string `json:"check"`
}

// NewServer creates a separate catalog for one connection. There is no live backend.
func NewServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "pr-guard", Version: "dev"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{},
	})
	mcp.AddTool(s, &mcp.Tool{
		Name:        "status",
		Description: "Read a synthetic PR check at a fixed commit. Not merge authorization.",
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, status)
	return s
}

func status(ctx context.Context, _ *mcp.CallToolRequest, in statusInput) (*mcp.CallToolResult, observation, error) {
	if err := ctx.Err(); err != nil {
		return nil, observation{}, err
	}
	if in.PullRequest < 1 {
		return nil, observation{}, errors.New("pull_request must be positive")
	}
	if in.PullRequest != 1 {
		return nil, observation{}, errors.New("pull request not found in example")
	}
	return nil, observation{
		Synthetic:   true,
		PullRequest: 1,
		Head:        "0123456789abcdef0123456789abcdef01234567",
		Check:       "success",
	}, nil
}
