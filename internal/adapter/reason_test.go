package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The SDK reports a tool's own error like rejected arguments. A tool that has
// already acted must not be reported as an invalid request, and an invalid read
// must not reach a tool that replaces it.
func TestErrorAfterEffect(t *testing.T) {
	for _, tc := range []struct {
		name, args string
		meta       mcp.Meta
		effects    int
		want       string
	}{
		{"status", `{"pull_request":1}`, nil, 1, "uncertain"}, // Replaces a read.
		{"status", `{"pull_request":0}`, nil, 0, "invalid_request: invalid_value (pull_request)"},
		{"status", `{"pull_request":1}`, mcp.Meta{versionKey: "2"}, 0, "invalid_request: unsupported_version"},
		{"synthetic_write", `{"pull_request":1}`, nil, 1, "uncertain"},
		{"synthetic_write", `{"pull_request":0}`, nil, 1, "uncertain"}, // Invalid only for a read, as are these versions.
		{"synthetic_write", `{"pull_request":1}`, mcp.Meta{versionKey: "2"}, 1, "uncertain"},
		{"synthetic_write", `{"pull_request":1}`, mcp.Meta{versionKey: "v1"}, 1, "uncertain"},
		{"synthetic_write", `{"pull_request":1}`, mcp.Meta{versionKey: 1}, 1, "uncertain"},
	} {
		s := NewServer()
		effects := 0
		mcp.AddTool(s, &mcp.Tool{Name: tc.name}, func(context.Context, *mcp.CallToolRequest, pullInput) (*mcp.CallToolResult, contract.CheckSummary, error) {
			effects++
			return nil, contract.CheckSummary{}, errors.New("synthetic-marker")
		})
		ctx, cs := connect(t, s)
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: json.RawMessage(tc.args), Meta: tc.meta})
		if err != nil {
			t.Fatal(err)
		}
		if text := r.Content[0].(*mcp.TextContent).Text; effects != tc.effects || !r.IsError || text != tc.want || r.Meta[outcomeKey] != strings.Split(tc.want, ":")[0] {
			t.Errorf("%+v: %d effects, outcome %v, text %q", tc, effects, r.Meta[outcomeKey], text)
		}
	}
}

// MCP must return the contract's reason even when the SDK rejects the call first.
func TestReasonParity(t *testing.T) {
	const secret = "synthetic-marker"
	backends := map[string]contract.Backend{"example": Example, "none": nil}
	type parityCase struct {
		backend, name, version, args string
		want                         string
	}
	cases := []parityCase{
		{"example", "status", "2", `{"pull_request":1}`, "invalid_request: unsupported_version"},
		{"example", "status", "2", `{}`, "invalid_request: unsupported_version"},
		{"example", "status", "1", `{}`, "invalid_request: missing_field (pull_request)"},
		{"example", "status", "1", `{"pull_request":1,"` + secret + `":1}`, "invalid_request: unknown_field"},
		{"example", "status", "1", `{"pull_request":1,"pull_request":1}`, "invalid_request: duplicate_field (pull_request)"},
		{"example", "status", "1", `{"pull_request":"` + secret + `"}`, "invalid_request: invalid_value (pull_request)"},
		{"example", "status", "1", `{"pull_request":0}`, "invalid_request: invalid_value (pull_request)"},
		{"example", "wait_event", "1", `{"pull_request":1,"after":0,"timeout_ms":0}`, "invalid_request: invalid_value (timeout_ms)"},
		{"example", "status", "1", `{"pull_request":9007199254740992}`, "invalid_request: invalid_value (pull_request)"},
		{"example", "wait_event", "1", `{"pull_request":1,"after":-1,"timeout_ms":1}`, "invalid_request: invalid_value (after)"},
		{"example", "wait_event", "1", `{"pull_request":1,"after":9007199254740992,"timeout_ms":1}`, "invalid_request: invalid_value (after)"},
		{"example", "wait_event", "1", `{"pull_request":1,"after":0,"timeout_ms":7200001}`, "invalid_request: invalid_value (timeout_ms)"},
		{"example", "wait_event", "1", `{"pull_request":1,"after":0,"timeout_ms":1,"until":"other"}`, "invalid_request: invalid_value (until)"},
		{"example", "wait_event", "1", `{"pull_request":1,"after":0,"timeout_ms":1,"until":""}`, "invalid_request: invalid_value (until)"},
		{"example", "lanes", "1", `{"pull_request":1}`, "invalid_request: unknown_field"},
		{"example", "status", "1", `{"pull_request":2}`, "refused: not_found (pull_request)"},
		{"none", "status", "1", `{"pull_request":1}`, "refused: backend_unavailable"},
	}
	// The SDK rejects this for every read, so the check must cover each one.
	for _, op := range []contract.Operation{contract.Lanes, contract.Status, contract.PublishRequirements,
		contract.WorkflowStatus, contract.CIStatus, contract.WaitEvent} {
		cases = append(cases, parityCase{"example", string(op), "1", `{"` + secret + `":1}`, "invalid_request: unknown_field"})
	}
	for _, tc := range cases {
		version := 1
		if tc.version == "2" {
			version = 2
		}
		direct := contract.Read(t.Context(), backends[tc.backend], version, contract.Operation(tc.name), []byte(tc.args))
		ctx, cs := connect(t, newServer(backends[tc.backend]))
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: json.RawMessage(tc.args), Meta: mcp.Meta{versionKey: tc.version}})
		if err != nil {
			t.Fatal(err)
		}
		field, _ := r.Meta[fieldKey].(string)
		text := r.Content[0].(*mcp.TextContent).Text
		if text != tc.want || r.Meta[outcomeKey] != string(direct.Outcome) || r.Meta[reasonKey] != string(direct.Reason) || field != direct.Field {
			t.Errorf("%s %s: text %q, meta %v, direct %+v", tc.name, tc.args, text, r.Meta, direct)
		}
		if raw, err := json.Marshal(r); err != nil || strings.Contains(string(raw), secret) {
			t.Errorf("%s: result repeats caller data: %s, %v", tc.name, raw, err)
		}
	}
}
