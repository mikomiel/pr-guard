package contract

import (
	"context"
	"encoding/json"
	"maps"
	"testing"
)

// accepted requires the arguments to be one JSON object with exactly these fields.
func accepted[T int | string](t *testing.T, args []byte, want map[string]T) {
	t.Helper()
	var got map[string]*T
	same := func(a *T, b T) bool { return a != nil && *a == b }
	if err := json.Unmarshal(args, &got); err != nil || !maps.EqualFunc(got, want, same) {
		t.Fatalf("accepted %q as %v: %v", args, want, err)
	}
}

// dispatched requires an invalid outcome exactly when the backend was not called.
func dispatched(t *testing.T, calls int, res Response) bool {
	t.Helper()
	if calls > 1 || (calls == 0) != (res.Outcome == Invalid) || res.Version != Version || res.Data != nil {
		t.Fatalf("%d calls returned %+v", calls, res)
	}
	return calls == 1
}

func FuzzRead(f *testing.F) {
	f.Add("lanes", []byte(`{}`))
	f.Add("status", []byte(`{"pull_request":1}`))
	f.Add("status", []byte(`{"pull_request":1,"pull\u005frequest":2}`))
	f.Add("wait_event", []byte(`{"timeout_ms":30000,"pull_request":2,"after":1}`))
	f.Add("wait_event", []byte(`{"pull_request":1,"after":null,"timeout_ms":1}`))
	f.Add("wait_event", []byte(`{"pull_request":1,"after":2,"timeout_ms":1}`))
	f.Add("ci_status", []byte(`{"pull_request":1} {}`))
	f.Fuzz(func(t *testing.T, op string, args []byte) {
		calls := 0
		var req Request
		res := Read(t.Context(), func(_ context.Context, r Request) Response {
			calls++
			req = r
			return Response{Version: Version, Outcome: Refused}
		}, Version, Operation(op), args)
		if !dispatched(t, calls, res) {
			return
		}
		want := map[string]int{}
		switch req.Operation {
		case Lanes:
		case WaitEvent:
			want["after"], want["timeout_ms"] = req.After, req.TimeoutMS
			if req.After < 0 || req.After > 1 || req.TimeoutMS < 1 || req.TimeoutMS > 30000 {
				t.Fatalf("out of range: %+v", req)
			}
			fallthrough
		case Status, PublishRequirements, WorkflowStatus, CIStatus:
			want["pull_request"] = req.PullRequest
			if req.PullRequest < 1 {
				t.Fatalf("out of range: %+v", req)
			}
		default:
			t.Fatalf("unknown operation reached the backend: %+v", req)
		}
		accepted(t, args, want)
	})
}

func FuzzWorkspace(f *testing.F) {
	f.Add([]byte(`{"repository":"example","base":"1111111111111111111111111111111111111111"}`))
	f.Add([]byte(`{"handle":"workspace-1"}`))
	f.Add([]byte(`{"handle":"workspace-1","handle":"workspace-2"}`))
	f.Add([]byte(`{"handle":null}`))
	f.Fuzz(func(t *testing.T, args []byte) {
		refused := Response{Version: Version, Outcome: Refused}
		calls := 0
		var prepare PrepareRequest
		res := Prepare(t.Context(), func(_ context.Context, r PrepareRequest) Response {
			calls++
			prepare = r
			return refused
		}, Version, args)
		if dispatched(t, calls, res) {
			if !alias.MatchString(prepare.Repository) || !fullID.MatchString(prepare.Base) {
				t.Fatalf("unchecked value: %+v", prepare)
			}
			accepted(t, args, map[string]string{"repository": prepare.Repository, "base": prepare.Base})
		}

		calls = 0
		var preview PreviewRequest
		res = Preview(t.Context(), func(_ context.Context, r PreviewRequest) Response {
			calls++
			preview = r
			return refused
		}, Version, args)
		if dispatched(t, calls, res) {
			if !alias.MatchString(preview.Handle) {
				t.Fatalf("unchecked value: %+v", preview)
			}
			accepted(t, args, map[string]string{"handle": preview.Handle})
		}
	})
}
