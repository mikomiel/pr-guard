package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func connect(t *testing.T, server *mcp.Server) (context.Context, *mcp.ClientSession) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)
	ct, st := mcp.NewInMemoryTransports()
	ss, err := server.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	c := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, nil)
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return ctx, cs
}

// otherBackend answers every read with public contract types only.
func otherBackend(_ context.Context, r contract.Request) contract.Response {
	run := contract.Run{Revision: contract.Revision{PullRequest: r.PullRequest, Head: "abc"}, RunID: 7, Attempt: 2}
	data := map[contract.Operation]contract.Payload{
		contract.Status:              contract.CheckSummary{Revision: run.Revision, Check: "failure"},
		contract.Lanes:               contract.LaneList{Lanes: []contract.Lane{{Lane: "other", PullRequest: 3, Head: "abc"}}},
		contract.PublishRequirements: contract.RequiredChecks{Revision: run.Revision, Checks: []string{"lint"}},
		contract.WorkflowStatus:      contract.PullState{Revision: run.Revision, State: "closed", Draft: true},
		contract.CIStatus:            contract.CheckResult{Run: run, Check: "lint", Conclusion: "failure"},
		contract.WaitEvent:           contract.Event{Run: run, Cursor: 1, Event: "timeout"},
	}
	return contract.Response{Version: r.Version, Outcome: contract.OK, Data: data[r.Operation]}
}

func TestReadParity(t *testing.T) {
	for _, backend := range []contract.Backend{Example, otherBackend, nil} {
		ctx, cs := connect(t, newServer(backend))
		for _, op := range []contract.Operation{contract.Lanes, contract.Status, contract.PublishRequirements,
			contract.WorkflowStatus, contract.CIStatus, contract.WaitEvent} {
			args := `{"pull_request":1}`
			switch op {
			case contract.Lanes:
				args = `{}`
			case contract.WaitEvent:
				args = `{"pull_request":1,"after":0,"timeout_ms":100}`
			}
			// The CLI consumes the versioned response directly. MCP unwraps its data.
			cli := contract.Read(ctx, backend, 1, op, []byte(args))
			want := contract.OK
			if backend == nil {
				want = contract.Refused
			}
			r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: string(op), Arguments: json.RawMessage(args), Meta: mcp.Meta{versionKey: "1"}})
			if err != nil {
				t.Fatal(err)
			}
			b, err := json.Marshal(cli.Data)
			if err != nil {
				t.Fatal(err)
			}
			var data any
			d := json.NewDecoder(bytes.NewReader(b))
			d.UseNumber()
			if err := d.Decode(&data); err != nil {
				t.Fatal(err)
			}
			if cli.Version != 1 || cli.Outcome != want || r.Meta[outcomeKey] != string(want) ||
				r.IsError != (want != contract.OK) || !reflect.DeepEqual(data, r.StructuredContent) {
				t.Errorf("%s: CLI %+v, MCP %+v", op, cli, r)
			}
		}
	}
}

func TestMalformedMCP(t *testing.T) {
	var calls atomic.Int32
	ctx, cs := connect(t, newServer(func(ctx context.Context, r contract.Request) contract.Response {
		calls.Add(1)
		return Example(ctx, r)
	}))
	for _, tc := range []struct {
		version any
		args    string
		reason  string
	}{
		{"2", `{"pull_request":1}`, "unsupported_version"},
		{nil, `{"pull_request":1}`, "unsupported_version"},
		{"1", `{"pull_request":1,"pull_request":1}`, "duplicate_field (pull_request)"},
		{"1", `{"pull_request":1,"extra":true}`, "unknown_field"},
	} {
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: json.RawMessage(tc.args), Meta: mcp.Meta{versionKey: tc.version}})
		if err != nil {
			t.Fatal(err)
		}
		if !r.IsError || r.StructuredContent != nil || r.Meta[outcomeKey] != string(contract.Invalid) ||
			len(r.Content) != 1 || r.Content[0].(*mcp.TextContent).Text != string(contract.Invalid)+": "+tc.reason ||
			calls.Load() != 0 {
			t.Fatalf("invalid input %+v: %+v, calls=%d", tc, r, calls.Load())
		}
	}
}
