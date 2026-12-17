// Command pr-guard serves one read-only, synthetic MCP session over stdio.
package main

import (
	"context"
	"fmt"
	"os"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func main() {
	if len(os.Args) != 2 || os.Args[1] != "mcp" {
		fmt.Fprintln(os.Stderr, "usage: pr-guard mcp")
		os.Exit(2)
	}
	if err := adapter.NewServer().Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, "MCP session failed")
		os.Exit(1)
	}
}
