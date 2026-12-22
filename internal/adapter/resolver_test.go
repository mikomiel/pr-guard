package adapter

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestUpgradeDuringWait(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	t.Cleanup(cancel)
	started, release := make(chan struct{}), make(chan struct{})
	var waits, reads, lists atomic.Int32
	// The commit in a result shows which backend answered.
	headA, headB := strings.Repeat("a", 40), strings.Repeat("b", 40)
	target := func(head string) *Target {
		return &Target{Version: 1, Backend: func(ctx context.Context, r contract.Request) contract.Response {
			reads.Add(1)
			if r.Operation == contract.WaitEvent {
				if waits.Add(1) != 1 || r.After != 1 || r.TimeoutMS != 30000 {
					return contract.Response{Version: 1, Outcome: contract.Uncertain}
				}
				close(started)
				select {
				case <-ctx.Done():
					return contract.Response{Version: 1, Outcome: contract.Canceled}
				case <-release:
					rev, _ := (pullInput{PullRequest: r.PullRequest}).resolve(ctx)
					rev.Head = head
					return contract.Response{Version: 1, Outcome: contract.OK, Data: contract.Event{Revision: rev, RunID: 2, Attempt: 1, Cursor: 2, Event: contract.EventCompleted}}
				}
			}
			res := Example(ctx, r)
			if out, ok := res.Data.(contract.CheckSummary); ok {
				out.Head = head
				res.Data = out
			}
			return res
		}}
	}
	a, b := target(headA), target(headB)
	var current atomic.Pointer[Target]
	current.Store(a)
	selected := make(chan Identity, 16)
	s := resolvedServer(func(id Identity) Target { selected <- id; return *current.Load() })
	s.AddReceivingMiddleware(func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if method == "tools/list" {
				lists.Add(1)
			}
			return next(ctx, method, req)
		}
	})
	// Both clients claim the same name. The old client observes a change but
	// deliberately keeps the catalog it read at startup.
	changed := make(chan struct{}, 1)
	dial := func(protocol string, opts *mcp.ClientOptions) *mcp.ClientSession {
		ct, st := mcp.NewInMemoryTransports()
		ss, err := s.Connect(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ss.Close() })
		c := mcp.NewClient(&mcp.Implementation{Name: "example", Version: "1"}, opts)
		cs, err := c.Connect(ctx, ct, &mcp.ClientSessionOptions{ProtocolVersion: protocol})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		if cs.InitializeResult().ProtocolVersion != protocol {
			t.Fatalf("unexpected negotiation for %s", protocol)
		}
		catalog, err := cs.ListTools(ctx, nil)
		if err != nil || len(catalog.Tools) != 6 {
			t.Fatalf("catalog: %v, %v", catalog, err)
		}
		return cs
	}
	old := dial("2025-06-18", &mcp.ClientOptions{ToolListChangedHandler: func(context.Context, *mcp.ToolListChangedRequest) { changed <- struct{}{} }})
	modern := dial("2026-07-28", nil)
	identity := func() Identity {
		select {
		case id := <-selected:
			return id
		case <-ctx.Done():
			t.Fatal("request did not resolve a target")
			return Identity{}
		}
	}
	check := func(cs *mcp.ClientSession, want string) Identity {
		t.Helper()
		meta := mcp.Meta{"example/identity": "shared"}
		if cs == modern {
			meta[versionKey] = "1"
		}
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: map[string]int{"pull_request": 1}, Meta: meta})
		if err != nil || r.IsError || r.Meta[outcomeKey] != "ok" ||
			r.StructuredContent.(map[string]any)["head"] != want {
			t.Fatalf("want %s, got %+v, %v", want, r, err)
		}
		for key := range r.Meta {
			if key != outcomeKey && key != mcp.MetaKeyServerInfo {
				t.Fatalf("unexpected result metadata %q", key)
			}
		}
		return identity()
	}
	first, second := check(old, headA), check(modern, headA)
	if first == second || first == (Identity{}) || second == (Identity{}) {
		t.Fatal("missing or shared connection identity")
	}

	type reply struct {
		result *mcp.CallToolResult
		err    error
	}
	done := make(chan reply, 1)
	go func() {
		r, err := old.CallTool(ctx, &mcp.CallToolParams{Name: "wait_event", Arguments: map[string]int{"pull_request": 1, "after": 1, "timeout_ms": 30000}})
		done <- reply{r, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("wait did not start")
	}
	if identity() != first {
		t.Fatal("wait changed identity")
	}

	current.Store(b)
	mcp.AddTool(s, &mcp.Tool{Name: "optional_read"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, struct{}, error) {
		return nil, struct{}{}, nil
	})
	select {
	case <-changed:
	case <-ctx.Done():
		t.Fatal("missing catalog change")
	}
	if check(old, headB) != first || check(modern, headB) != second {
		t.Fatal("identity changed on upgrade")
	}
	current.Store(a)
	if check(old, headA) != first || check(modern, headA) != second {
		t.Fatal("identity changed on rollback")
	}
	select {
	case <-done:
		t.Fatal("in-flight wait finished before release")
	default:
	}
	close(release)
	var got reply
	select {
	case got = <-done:
	case <-ctx.Done():
		t.Fatal("original wait did not return")
	}
	if got.err != nil || got.result.IsError || got.result.StructuredContent.(map[string]any)["head"] != headA {
		t.Fatalf("wait moved to another backend: %+v, %v", got.result, got.err)
	}
	if waits.Load() != 1 || reads.Load() != 7 || len(selected) != 0 || lists.Load() != 2 {
		t.Fatalf("waits=%d reads=%d extra resolutions=%d lists=%d", waits.Load(), reads.Load(), len(selected), lists.Load())
	}
}

func TestIncompatibleBeforeEffect(t *testing.T) {
	effects := 0
	target := Target{Version: 2, Backend: func(_ context.Context, r contract.Request) contract.Response {
		effects++
		return contract.Response{Version: r.Version, Outcome: contract.Uncertain}
	}}
	resolve := Resolver(func(Identity) Target { return target })
	req := contract.Request{Operation: "synthetic_mutation", Version: 1}
	got := resolve.dispatch(t.Context(), Identity{1}, req)
	if got.Version != 1 || got.Outcome != contract.Refused || effects != 0 {
		t.Fatalf("incompatible target: %+v, effects=%d", got, effects)
	}
	// The same counter must detect a real dispatch on a compatible read.
	target.Version = 1
	req.Operation, req.PullRequest = contract.Status, 1
	got = resolve.dispatch(t.Context(), Identity{1}, req)
	if got.Outcome != contract.Uncertain || effects != 1 {
		t.Fatalf("compatible target: %+v, effects=%d", got, effects)
	}
}

func TestResolutionFailures(t *testing.T) {
	var calls atomic.Int32
	ctx, cs := connect(t, resolvedServer(func(Identity) Target {
		switch calls.Add(1) {
		case 1:
			return Target{Version: 1}
		case 2:
			return Target{Version: 2, Backend: Example}
		case 3:
			return Target{Version: 1, Backend: func(context.Context, contract.Request) contract.Response {
				return contract.Response{Version: 1, Outcome: contract.Canceled}
			}}
		default:
			return Target{Version: 1, Backend: func(context.Context, contract.Request) contract.Response {
				return contract.Response{Version: 2, Outcome: contract.OK}
			}}
		}
	}))
	for i, want := range []contract.Outcome{contract.Invalid, contract.Refused, contract.Refused, contract.Canceled, contract.Uncertain} {
		version := "1"
		if i == 0 {
			version = "2"
		}
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "status", Arguments: json.RawMessage(`{"pull_request":1}`), Meta: mcp.Meta{versionKey: version}})
		if err != nil || !r.IsError || r.Meta[outcomeKey] != string(want) || r.StructuredContent != nil || calls.Load() != int32(i) {
			t.Fatalf("want %s, got %+v, %v, resolutions=%d", want, r, err, calls.Load())
		}
	}
}

func TestConcurrentFirstCalls(t *testing.T) {
	const n = 12
	ids := make(chan Identity, n)
	ctx, cs := connect(t, resolvedServer(func(id Identity) Target {
		ids <- id
		return Target{Version: 1, Backend: Example}
	}))
	start := make(chan struct{})
	done := make(chan bool, n)
	for range n {
		go func() {
			<-start
			r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "lanes", Arguments: struct{}{}})
			done <- err == nil && !r.IsError
		}()
	}
	close(start)
	for range n {
		select {
		case ok := <-done:
			if !ok {
				t.Fatal("concurrent read failed")
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	if len(ids) != n {
		t.Fatalf("resolved %d times", len(ids))
	}
	first := <-ids
	for range n - 1 {
		if <-ids != first {
			t.Fatal("one connection acquired multiple identities")
		}
	}
}
