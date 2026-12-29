package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func connect(t *testing.T, server *mcp.Server) (context.Context, *mcp.ClientSession) {
	t.Helper()
	// Tests start real programs. A slow machine with the race detector needs more than 5 s.
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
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

// otherHead is a full commit ID with the other object format.
var otherHead = strings.Repeat("ab", 32)

// otherBackend serves the named repositories with public contract types only. It
// accepts every cursor and wait that the contract allows.
func otherBackend(repositories ...string) contract.Backend {
	return func(_ context.Context, r contract.Request) contract.Response {
		res := contract.Response{Version: r.Version, Outcome: contract.OK}
		if r.Repository != "" && !slices.Contains(repositories, r.Repository) {
			res.Outcome, res.Reason, res.Field = contract.Refused, contract.NotFound, "repository"
			return res
		}
		if r.Operation == contract.Lanes {
			list := contract.LaneList{Repositories: []string{}, Lanes: []contract.Lane{}}
			for _, name := range repositories {
				if r.Repository == "" || r.Repository == name {
					list.Repositories = append(list.Repositories, name)
					list.Lanes = append(list.Lanes, contract.Lane{Handle: "work-" + name, Repository: name, Base: otherHead,
						CreatedAt: "2026-01-02T03:04:05Z", Holder: "other", Unresolved: true})
				}
			}
			res.Data = list
			return res
		}
		if r.Repository == "" {
			if len(repositories) != 1 {
				res.Outcome, res.Reason, res.Field = contract.Invalid, contract.MissingField, "repository"
				return res
			}
			r.Repository = repositories[0]
		}
		rev := contract.Revision{Repository: r.Repository, PullRequest: r.PullRequest, Head: otherHead}
		res.Data = map[contract.Operation]contract.Payload{
			contract.Status:              contract.CheckSummary{Revision: rev, Conclusion: "failure"},
			contract.PublishRequirements: contract.RequiredChecks{Revision: rev, Checks: []contract.RequiredCheck{{Name: "lint"}}},
			contract.WorkflowStatus:      contract.PullState{Revision: rev, State: "closed", Draft: true, Findings: []contract.Finding{}},
			contract.CIStatus:            contract.CheckList{Revision: rev, Checks: []contract.Check{{Name: "lint", RunID: 7, Attempt: 2, Conclusion: "failure"}, {Name: "legacy", Conclusion: "pending"}}},
			contract.WaitEvent:           contract.Event{Revision: rev, RunID: 7, Attempt: 2, Cursor: r.After + 1, Event: "ci_completed"},
		}[r.Operation]
		if r.Until == "settled" {
			res.Data = contract.Event{Revision: rev, Cursor: r.After, Event: "settled"}
		}
		return res
	}
}

// A read can omit the repository only if there is no choice, and a backend can
// accept more than the example does.
func TestRepositoriesAndLimits(t *testing.T) {
	one, two := otherBackend("alpha"), otherBackend("alpha", "beta")
	for _, tc := range []struct {
		backend          contract.Backend
		name, args, want string
	}{
		{Example, "status", `{"pull_request":1}`, `"repository":"example"`},
		{Example, "status", `{"pull_request":1,"repository":"example"}`, `"repository":"example"`},
		{Example, "status", `{"pull_request":1,"repository":"alpha"}`, "refused: not_found (repository)"},
		{Example, "status", `{"pull_request":2,"repository":"example"}`, "refused: not_found (pull_request)"},
		{Example, "lanes", `{"repository":"alpha"}`, "refused: not_found (repository)"},
		{Example, "wait_event", `{"pull_request":1,"after":2,"timeout_ms":1}`, "refused: unknown_cursor (after). " + refusedHints[contract.UnknownCursor]},
		{Example, "wait_event", `{"pull_request":1,"after":0,"timeout_ms":30001}`, "invalid_request: invalid_value (timeout_ms)"},
		{Example, "wait_event", `{"pull_request":1,"after":0,"timeout_ms":1,"until":"settled"}`, `"cursor":0,"event":"timeout",`},
		{one, "wait_event", `{"pull_request":1,"after":3,"timeout_ms":7200000,"until":"settled"}`, `"cursor":3,"event":"settled",`},
		{one, "status", `{"pull_request":1}`, `"repository":"alpha"`},
		{two, "status", `{"pull_request":1}`, "invalid_request: missing_field (repository)"},
		{two, "status", `{"pull_request":1,"repository":"beta"}`, `"repository":"beta"`},
		{two, "status", `{"pull_request":1,"repository":"gamma"}`, "refused: not_found (repository)"},
		{two, "lanes", `{"repository":"beta"}`, `{"lanes":[{"base":"` + otherHead + `","created_at":"2026-01-02T03:04:05Z","handle":"work-beta","holder":"other","repository":"beta","unresolved":true}],"repositories":["beta"],"synthetic":false}`},
		{two, "lanes", `{}`, `"repository":"alpha","unresolved":true},{"base":"` + otherHead + `","created_at":"2026-01-02T03:04:05Z","handle":"work-beta","holder":"other","repository":"beta","unresolved":true}],"repositories":["alpha","beta"]`},
		{one, "ci_status", `{"pull_request":1}`, `{"checks":[{"attempt":2,"conclusion":"failure","name":"lint","run":7},{"conclusion":"pending","name":"legacy"}],`},
		{one, "workflow_status", `{"pull_request":1}`, `"findings":[],`}, // Not the same as absent.
		{Example, "workflow_status", `{"pull_request":1}`, `{"draft":false,"head":"` + exampleHead + `","pull_request":1,"repository":"example","state":"open","synthetic":true}`},
		{one, "wait_event", `{"pull_request":1,"after":9007199254740990,"timeout_ms":600000}`, `"cursor":9007199254740991,`},
	} {
		ctx, cs := connect(t, newServer(tc.backend))
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: json.RawMessage(tc.args)})
		if err != nil {
			t.Fatal(err)
		}
		got := r.Content[0].(*mcp.TextContent).Text
		if !r.IsError {
			raw, err := json.Marshal(r.StructuredContent)
			if err != nil {
				t.Fatal(err)
			}
			got = string(raw)
		}
		if !strings.Contains(got, tc.want) || r.IsError != !strings.Contains(tc.want, `"`) {
			t.Errorf("%s %s: got %s, want %s", tc.name, tc.args, got, tc.want)
		}
	}
}

// describe states what a client may expect from a Go type. A change in the types
// or in the SDK must not silently change the published output schemas.
func describe(t reflect.Type) map[string]any {
	switch t.Kind() {
	case reflect.Struct:
		properties, required := map[string]any{}, []any{}
		for _, f := range reflect.VisibleFields(t) {
			if f.Anonymous {
				continue
			}
			name, option, _ := strings.Cut(f.Tag.Get("json"), ",")
			properties[name] = describe(f.Type)
			if text := f.Tag.Get("jsonschema"); text != "" && keepDescription(text) {
				properties[name].(map[string]any)["description"] = text
			}
			if option == "" {
				required = append(required, name)
			}
		}
		return map[string]any{"type": "object", "properties": properties, "required": required}
	case reflect.Slice:
		return map[string]any{"type": "array", "items": describe(t.Elem())}
	case reflect.Int, reflect.Int64:
		return map[string]any{"type": "integer"}
	case reflect.Bool:
		return map[string]any{"type": "boolean"}
	default:
		return map[string]any{"type": t.Kind().String()}
	}
}

type inputConstraints struct {
	Minimum *float64
	Maximum *float64
	Enum    []string
}

func readInputConstraints() map[string]map[string]inputConstraints {
	pull := inputConstraints{Minimum: new(1.0), Maximum: new(9007199254740991.0)}
	want := map[string]map[string]inputConstraints{}
	for _, name := range []string{"status", "publish_requirements", "workflow_status", "ci_status"} {
		want[name] = map[string]inputConstraints{"pull_request": pull}
	}
	want["lanes"] = map[string]inputConstraints{
		"holder": {Enum: []string{"self", "other", "none"}},
	}
	want["wait_event"] = map[string]inputConstraints{
		"pull_request": pull,
		"after":        {Minimum: new(0.0), Maximum: new(9007199254740991.0)},
		"timeout_ms":   {Minimum: new(1.0), Maximum: new(7200000.0)},
		"until":        {Enum: []string{"settled"}},
	}
	return want
}

func checkInputConstraints(t *testing.T, server *mcp.Server, want map[string]map[string]inputConstraints) {
	t.Helper()
	ctx, cs := connect(t, server)
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]map[string]inputConstraints{}
	for _, tool := range list.Tools {
		b, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]inputConstraints
		}
		if err := json.Unmarshal(b, &schema); err != nil {
			t.Fatal(err)
		}
		for field, bounds := range schema.Properties {
			if bounds.Minimum == nil && bounds.Maximum == nil && len(bounds.Enum) == 0 {
				continue
			}
			if got[tool.Name] == nil {
				got[tool.Name] = map[string]inputConstraints{}
			}
			got[tool.Name][field] = bounds
		}
	}
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		t.Errorf("published input constraints\n%s\nwant\n%s", gotJSON, wantJSON)
	}
}

func TestInputSchemas(t *testing.T) {
	checkInputConstraints(t, NewServer(), readInputConstraints())
}

func TestOutputSchemas(t *testing.T) {
	ctx, cs := connect(t, NewServer())
	list, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]any{}
	for _, tool := range list.Tools {
		got[tool.Name] = tool.OutputSchema
	}
	want := map[string]any{}
	for _, data := range []contract.Payload{contract.LaneList{}, contract.CheckSummary{}, contract.RequiredChecks{},
		contract.PullState{}, contract.CheckList{}, contract.Event{}} {
		want[string(data.Operation())] = describe(reflect.TypeOf(data))
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("published output schemas\n%v\nwant\n%v", got, want)
	}
}

// The SDK would turn a null list into a protocol error, which has no outcome.
func TestNullListIsUncertain(t *testing.T) {
	rev := contract.Revision{Repository: "alpha", PullRequest: 1, Head: otherHead}
	for _, data := range []contract.Payload{contract.LaneList{Repositories: []string{"alpha"}},
		contract.RequiredChecks{Revision: rev}, contract.CheckList{Revision: rev}} {
		args := `{"pull_request":1}`
		if data.Operation() == contract.Lanes {
			args = `{}`
		}
		ctx, cs := connect(t, newServer(func(_ context.Context, r contract.Request) contract.Response {
			return contract.Response{Version: r.Version, Outcome: contract.OK, Data: data}
		}))
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: string(data.Operation()), Arguments: json.RawMessage(args)})
		if err != nil || !r.IsError || r.Meta[outcomeKey] != string(contract.Uncertain) {
			t.Errorf("%s: got %+v, %v", data.Operation(), r, err)
		}
	}
}

func TestReadParity(t *testing.T) {
	for _, backend := range []contract.Backend{Example, otherBackend("alpha"), nil} {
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
