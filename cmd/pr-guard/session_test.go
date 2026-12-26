package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type schema struct {
	Type       string                     `json:"type"`
	Properties map[string]json.RawMessage `json:"properties"`
	Required   []string                   `json:"required"`
}

// Signal when the real wait handler selects on Done, after argument validation.
type observedWait struct {
	context.Context
	once sync.Once
}

func (w *observedWait) Done() <-chan struct{} {
	w.once.Do(func() { fmt.Fprintln(os.Stderr, "waiting") })
	return w.Context.Done()
}

// Test-only instrumentation. The control messages never enter protocol output.
func runObserved() {
	s := adapter.NewServer()
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if call, ok := req.(*mcp.CallToolRequest); ok && call.Params.Name == "wait_event" {
				ctx = &observedWait{Context: ctx}
				defer func() {
					switch {
					case errors.Is(context.Cause(ctx), io.EOF):
						fmt.Fprintln(os.Stderr, "disconnected")
					case errors.Is(context.Cause(ctx), context.Canceled):
						fmt.Fprintln(os.Stderr, "cancelled")
					}
				}()
			}
			result, err := next(ctx, method, req)
			if method == "tools/list" && err == nil {
				// Change the catalog only after taking the client's snapshot.
				mcp.AddTool(s, &mcp.Tool{Name: "optional_read"},
					func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
						return nil, struct{}{}, nil
					})
			}
			return result, err
		}
	})
	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

type peer struct {
	t            *testing.T
	modern       bool
	in           io.WriteCloser
	out, signals *bufio.Scanner
}

func startPeer(t *testing.T, command string, modern bool) *peer {
	t.Helper()
	if modern {
		return startPeerRevision(t, command, "2026-07-28")
	}
	return startPeerRevision(t, command, "2025-06-18")
}

func startPeerRevision(t *testing.T, command, revision string) *peer {
	t.Helper()
	modern := revision == "2026-07-28"
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	cmd := exec.CommandContext(ctx, os.Args[0], command)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var signals *bufio.Scanner
	if command == "observed" {
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		signals = bufio.NewScanner(stderr)
	} else {
		cmd.Stderr = os.Stderr
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		if err := cmd.Wait(); err != nil {
			t.Error(err)
		}
	})
	p := &peer{t, modern, in, bufio.NewScanner(out), signals}
	if modern {
		p.send(1, "server/discover", nil)
		if r := p.read(1, ""); !slices.Contains(r.Result.Versions, revision) {
			t.Fatalf("discover: %+v", r)
		}
		p.send(2, "subscriptions/listen", map[string]any{"notifications": map[string]bool{"toolsListChanged": true}})
		p.read(0, "notifications/subscriptions/acknowledged")
	} else {
		p.send(1, "initialize", map[string]any{
			"protocolVersion": revision, "capabilities": map[string]any{},
			"clientInfo": map[string]string{"name": "example", "version": "1"},
		})
		if r := p.read(1, ""); r.Result.Protocol != revision {
			t.Fatalf("initialize: %+v", r)
		}
		p.send(0, "notifications/initialized", nil)
	}
	return p
}

func (p *peer) send(id int, method string, params map[string]any) {
	p.t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	if p.modern {
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]string{"name": "example", "version": "1"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
	}
	msg := map[string]any{"jsonrpc": "2.0", "method": method, "params": params}
	if id != 0 {
		msg["id"] = id
	}
	if err := json.NewEncoder(p.in).Encode(msg); err != nil {
		p.t.Fatal(err)
	}
}

func (p *peer) frame() response {
	p.t.Helper()
	var r response
	if !p.out.Scan() || json.Unmarshal(p.out.Bytes(), &r) != nil || r.Error != nil {
		p.t.Fatalf("unexpected frame %q (%v)", p.out.Text(), p.out.Err())
	}
	return r
}

func (p *peer) read(id int, method string) response {
	p.t.Helper()
	r := p.frame()
	if r.ID != id || r.Method != method {
		p.t.Fatalf("want id %d method %q, got %q", id, method, p.out.Text())
	}
	return r
}

func (p *peer) signal(want string) {
	p.t.Helper()
	if !p.signals.Scan() || p.signals.Text() != want {
		p.t.Fatalf("want %q, got %q (%v)", want, p.signals.Text(), p.signals.Err())
	}
}

func (p *peer) check(id int, name string) {
	p.t.Helper()
	tc := cases[name]
	p.send(id, "tools/call", map[string]any{"name": name, "arguments": json.RawMessage(tc.args)})
	var want map[string]any
	if err := json.Unmarshal([]byte(tc.want), &want); err != nil {
		p.t.Fatal(err)
	}
	if r := p.read(id, "").Result; r.IsError || !reflect.DeepEqual(r.Data, want) {
		p.t.Fatalf("%s: got %+v, want %s", name, r, tc.want)
	}
}

func (p *peer) startWait(id int) {
	p.t.Helper()
	p.send(id, "tools/call", map[string]any{
		"name": "wait_event", "arguments": map[string]int{"pull_request": 1, "after": 1, "timeout_ms": 30000},
	})
	p.signal("waiting")
}

func TestInitializeRevisions(t *testing.T) {
	for _, revision := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25"} {
		t.Run(revision, func(t *testing.T) {
			p := startPeerRevision(t, "mcp", revision)
			p.send(2, "tools/list", nil)
			tools := p.read(2, "").Result.Tools
			if len(tools) != len(cases) {
				t.Fatalf("unexpected catalog: %+v", tools)
			}
			seen := map[string]bool{}
			for _, tool := range tools {
				if _, ok := cases[tool.Name]; !ok || seen[tool.Name] {
					t.Fatalf("unexpected tool: %s", tool.Name)
				}
				seen[tool.Name] = true
			}
			p.check(3, "status")
		})
	}
}

func TestSessionIsolation(t *testing.T) {
	legacy, modern := startPeer(t, "observed", false), startPeer(t, "observed", true)
	schemas := map[string][2]schema{}
	for _, p := range []*peer{legacy, modern} {
		p.send(3, "tools/list", nil)
		// Ignore a real change notification, regardless of which frame arrives first.
		list, notice := p.frame(), p.frame()
		if list.ID == 0 {
			list, notice = notice, list
		}
		tools := list.Result.Tools
		if list.ID != 3 || notice.ID != 0 || notice.Method != "notifications/tools/list_changed" || len(tools) != len(cases) {
			t.Fatalf("unexpected catalog or change: %+v, %+v", list, notice)
		}
		seen := map[string]bool{}
		for i, tool := range tools {
			tc, ok := cases[tool.Name]
			if !ok || seen[tool.Name] {
				t.Fatalf("unexpected tool: %s", tool.Name)
			}
			seen[tool.Name] = true
			pair := [2]schema{tool.Input, tool.Output}
			if p.modern && !reflect.DeepEqual(schemas[tool.Name], pair) {
				t.Fatalf("schemas differ for %s", tool.Name)
			}
			schemas[tool.Name] = pair
			for j, raw := range []string{tc.args, tc.want} {
				var fields map[string]any
				if err := json.Unmarshal([]byte(raw), &fields); err != nil {
					t.Fatal(err)
				}
				s := pair[j]
				if j == 0 { // Every read accepts an optional repository.
					if slices.Contains(s.Required, "repository") {
						t.Fatalf("%s: repository is required", tool.Name)
					}
					fields["repository"] = nil
					s.Required = append(slices.Clone(s.Required), "repository")
					if tool.Name == "wait_event" { // The example's case does not use until.
						if slices.Contains(s.Required, "until") {
							t.Fatal("wait_event: until is required")
						}
						fields["until"] = nil
						s.Required = append(s.Required, "until")
					}
				} else if tool.Name == "wait_event" { // A timeout has no run.
					s.Required = append(slices.Clone(s.Required), "run", "attempt")
				} else if tool.Name == "workflow_status" { // The example leaves these out.
					for _, name := range []string{"next_step", "findings"} {
						if slices.Contains(s.Required, name) {
							t.Fatalf("workflow_status: %s is required", name)
						}
						fields[name] = nil
						s.Required = append(slices.Clone(s.Required), name)
					}
				}
				if s.Type != "object" || len(s.Properties) != len(fields) {
					t.Fatalf("%s: unexpected schema %+v", tool.Name, s)
				}
				for k := range fields {
					if s.Properties[k] == nil || !slices.Contains(s.Required, k) {
						t.Fatalf("%s: missing required property %s", tool.Name, k)
					}
				}
			}
			p.check(4+i, tool.Name)
		}
	}
	// The stateless path must also reject execution settings and malformed inputs.
	for i, bad := range []string{`{"pull_request":"1"}`, `{"pull_request":1,"command":"example"}`, `{"pull_request":1,"program":"example"}`, `{"pull_request":1,"env":{}}`} {
		modern.send(20+i, "tools/call", map[string]any{"name": "status", "arguments": json.RawMessage(bad)})
		if r := modern.read(20+i, "").Result; !r.IsError || r.Data != nil {
			t.Fatalf("accepted invalid request %s", bad)
		}
	}
	legacy.startWait(10)
	modern.startWait(10)
	legacy.send(0, "notifications/cancelled", map[string]any{"requestId": 10})
	legacy.signal("cancelled")
	if r := legacy.read(10, "").Result; !r.IsError || r.Data != nil {
		t.Fatalf("cancelled wait returned an observation: %+v", r)
	}
	legacy.startWait(11)
	modern.check(11, "ci_status")
	if err := legacy.in.Close(); err != nil {
		t.Fatal(err)
	}
	legacy.signal("disconnected")
	modern.check(12, "status")
	modern.send(0, "notifications/cancelled", map[string]any{"requestId": 10})
	modern.signal("cancelled")
	// No response is due for the cancelled modern call.
	modern.check(13, "wait_event")
}
