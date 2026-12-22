// Package adapter exposes the read-only example through MCP.
package adapter

import (
	"context"
	"strconv"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	versionKey = "io.github.mikomiel/pr-guard-version"
	outcomeKey = "io.github.mikomiel/pr-guard-outcome"
	reasonKey  = "io.github.mikomiel/pr-guard-reason"
	fieldKey   = "io.github.mikomiel/pr-guard-field"
)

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
	s := mcp.NewServer(&mcp.Implementation{Name: "pr-guard", Version: "dev"}, &mcp.ServerOptions{
		Capabilities: &mcp.ServerCapabilities{},
	})
	addRead[pullInput, contract.CheckSummary](s, backend, contract.Status, "Read a synthetic PR check at a fixed commit. Not merge authorization.")
	addRead[lanesInput, contract.LaneList](s, backend, contract.Lanes, "List synthetic workspaces and their PR heads.")
	addRead[pullInput, contract.RequiredChecks](s, backend, contract.PublishRequirements, "List checks required for the synthetic change. Does not publish.")
	addRead[pullInput, contract.PullState](s, backend, contract.WorkflowStatus, "Read the synthetic PR state and draft flag.")
	addRead[pullInput, contract.CheckResult](s, backend, contract.CIStatus, "Read the synthetic check result, run and attempt.")
	addRead[waitInput, contract.Event](s, backend, contract.WaitEvent, "Wait for the synthetic CI completion after a cursor or return a timeout.")
	s.AddReceivingMiddleware(inputErrors)
	return s
}

// The SDK rejects some arguments before it calls a typed tool, but it reports an
// error from the tool itself in the same way. Only the contract can say that a
// request was invalid and never reached a backend. Otherwise the tool may have
// acted. Never pass on the SDK's text, which can include caller data.
func inputErrors(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		result, err := next(ctx, method, req)
		if r, ok := result.(*mcp.CallToolResult); ok && err == nil && r != nil && r.IsError && r.Meta[outcomeKey] == nil {
			if call, ok := req.(*mcp.CallToolRequest); ok {
				res := read(ctx, nil, call)
				if res.Outcome == contract.Invalid && res.Reason != contract.UnknownOperation {
					return toolResult(res), nil
				}
			}
			return toolResult(contract.Response{Outcome: contract.Uncertain}), nil
		}
		return result, err
	}
}

// toolResult repeats the reason in the text because clients often show a model
// only the content of a failed call.
func toolResult(res contract.Response) *mcp.CallToolResult {
	r := &mcp.CallToolResult{Meta: mcp.Meta{outcomeKey: string(res.Outcome)}}
	if res.Outcome == contract.OK {
		return r
	}
	text := string(res.Outcome)
	if res.Reason != "" {
		r.Meta[reasonKey] = string(res.Reason)
		text += ": " + string(res.Reason)
	}
	if res.Field != "" {
		r.Meta[fieldKey] = res.Field
		text += " (" + res.Field + ")"
	}
	r.IsError = true
	r.Content = []mcp.Content{&mcp.TextContent{Text: text}}
	return r
}

// read applies the contract to a raw tool call.
func read(ctx context.Context, backend contract.Backend, req *mcp.CallToolRequest) contract.Response {
	version := contract.Version // Calls predating explicit contract versions stay on v1.
	if raw, ok := req.Params.Meta[versionKey]; ok {
		value, _ := raw.(string)
		n, err := strconv.Atoi(value)
		if err != nil || strconv.Itoa(n) != value {
			return contract.Response{Outcome: contract.Invalid, Reason: contract.UnsupportedVersion}
		}
		version = n
	}
	op, args := contract.Operation(req.Params.Name), req.Params.Arguments
	if op == contract.Lanes && args == nil {
		args = []byte("{}")
	}
	return contract.Read(ctx, backend, version, op, args)
}

func addRead[In any, Out contract.Payload](s *mcp.Server, backend func(*mcp.ServerSession) contract.Backend, op contract.Operation, description string) {
	mcp.AddTool(s, &mcp.Tool{
		Name: string(op), Description: description,
		Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, OpenWorldHint: new(false)},
	}, func(ctx context.Context, req *mcp.CallToolRequest, _ In) (*mcp.CallToolResult, Out, error) {
		var zero Out
		r := read(ctx, backend(req.Session), req)
		if r.Outcome != contract.OK {
			return toolResult(r), zero, nil
		}
		out, ok := r.Data.(Out)
		if !ok {
			return toolResult(contract.Response{Outcome: contract.Uncertain}), zero, nil
		}
		return toolResult(r), out, nil
	})
}
