package adapter

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestBackendReplacementAfterLostReply(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	s := NewServer()
	var effects, replacements atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	mcp.AddTool(s, &mcp.Tool{Name: "status"}, func(ctx context.Context, _ *mcp.CallToolRequest, _ pullInput) (*mcp.CallToolResult, contract.CheckSummary, error) {
		// The counted effect precedes loss of the backend's reply.
		if effects.Add(1) == 1 {
			close(started)
		}
		select {
		case <-release:
			return nil, contract.CheckSummary{}, errors.New("backend reply lost")
		case <-ctx.Done():
			return nil, contract.CheckSummary{}, ctx.Err()
		}
	})

	ct, st := mcp.NewInMemoryTransports()
	ss, err := s.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	c := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil)
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func() (*mcp.CallToolResult, error) {
		return cs.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: map[string]int{"pull_request": 1}})
	}
	type reply struct {
		result *mcp.CallToolResult
		err    error
	}
	done := make(chan reply, 1)
	go func() { r, err := call(); done <- reply{r, err} }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	mcp.AddTool(s, &mcp.Tool{Name: "status"}, func(ctx context.Context, _ *mcp.CallToolRequest, in pullInput) (*mcp.CallToolResult, contract.CheckSummary, error) {
		replacements.Add(1)
		out, err := status(ctx, in)
		return nil, out, err
	})
	close(release)
	got := <-done
	if got.err != nil || got.result == nil || !got.result.IsError || got.result.StructuredContent != nil {
		t.Fatalf("lost reply returned %+v, %v", got.result, got.err)
	}
	if effects.Load() != 1 || replacements.Load() != 0 {
		t.Fatalf("automatic retry: old=%d new=%d", effects.Load(), replacements.Load())
	}
	r, err := call()
	if err != nil || r == nil || r.IsError || r.StructuredContent == nil {
		t.Fatalf("explicit new read returned %+v, %v", r, err)
	}
	if effects.Load() != 1 || replacements.Load() != 1 {
		t.Fatalf("unexpected effects: old=%d new=%d", effects.Load(), replacements.Load())
	}
}
