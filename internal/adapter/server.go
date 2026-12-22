// Package adapter exposes the read-only example through MCP.
package adapter

import (
	"context"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	versionKey = "io.github.mikomiel/pr-guard-version"
	outcomeKey = "io.github.mikomiel/pr-guard-outcome"
	reasonKey  = "io.github.mikomiel/pr-guard-reason"
	fieldKey   = "io.github.mikomiel/pr-guard-field"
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
	reads := []string{
		addRead[pullInput, contract.CheckSummary](s, backend, contract.Status, "Read the overall synthetic check conclusion at a fixed commit. Not merge authorization."),
		addRead[lanesInput, contract.LaneList](s, backend, contract.Lanes, "List the visible repositories and the synthetic workspaces with their PR heads."),
		addRead[pullInput, contract.RequiredChecks](s, backend, contract.PublishRequirements, "List checks required for the synthetic change. Does not publish."),
		addRead[pullInput, contract.PullState](s, backend, contract.WorkflowStatus, "Read the synthetic PR state and draft flag."),
		addRead[pullInput, contract.CheckList](s, backend, contract.CIStatus, "Read every synthetic check with its conclusion, run and attempt."),
		addRead[waitInput, contract.Event](s, backend, contract.WaitEvent, "Wait for the synthetic CI completion after a cursor or return a timeout."),
	}
	s.AddReceivingMiddleware(inputErrors(reads))
	return s
}

// inputErrors asks the contract about a registered read before the SDK does. The
// SDK reports rejected arguments like an error from the tool itself, so after
// the call an error without an outcome can only be uncertain: the tool may have
// acted. A new write tool must validate its arguments itself to report them as
// invalid.
//
// The SDK's text can include caller data, so it never enters a tool result.
func inputErrors(reads []string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok && slices.Contains(reads, call.Params.Name) {
				if res := read(ctx, nil, call); res.Outcome == contract.Invalid {
					return toolResult(res), nil
				}
			}
			result, err := next(ctx, method, req)
			if r, ok := result.(*mcp.CallToolResult); ok && err == nil && r != nil && r.IsError && r.Meta[outcomeKey] == nil {
				return toolResult(contract.Response{Outcome: contract.Uncertain}), nil
			}
			return result, err
		}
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
	args := req.Params.Arguments
	if args == nil { // The protocol lets a client leave them out.
		args = []byte("{}")
	}
	return contract.Read(ctx, backend, version, contract.Operation(req.Params.Name), args)
}

// outputSchema describes Out as the SDK does, with two changes. Lists are never
// null, because the contract rejects a null list. Objects can have more fields,
// so that a client with an older schema accepts a result from a newer version.
func outputSchema[Out any]() *jsonschema.Schema {
	s, err := jsonschema.For[Out](nil)
	if err != nil {
		panic(err) // The types are fixed, so this is a programming error.
	}
	s.AdditionalProperties = nil
	for _, p := range s.Properties {
		if slices.Equal(p.Types, []string{"null", "array"}) {
			p.Type, p.Types = "array", nil
			p.Items.AdditionalProperties = nil
		}
	}
	return s
}

// addRead returns the name under which it registered the read.
func addRead[In any, Out contract.Payload](s *mcp.Server, backend func(*mcp.ServerSession) contract.Backend, op contract.Operation, description string) string {
	mcp.AddTool(s, &mcp.Tool{
		Name: string(op), Description: description, OutputSchema: outputSchema[Out](),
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
	return string(op)
}
