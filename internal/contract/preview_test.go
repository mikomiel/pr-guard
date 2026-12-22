package contract

import (
	"context"
	"strings"
	"testing"
)

func TestPreviewValidation(t *testing.T) {
	never := func(context.Context, PreviewRequest) Response {
		t.Fatal("unexpected dispatch")
		return Response{}
	}
	args := []byte(`{"handle":"work-1"}`)
	for _, bad := range []string{`{}`, `{"handle":"../other"}`, `{"handle":"a","handle":"b"}`,
		`{"handle":"a","owner":"b"}`, `{"handle":"a","snapshot":"old"}`, `{"handle":"a","publish":true}`} {
		if got := Preview(t.Context(), never, 1, []byte(bad)); got.Outcome != Invalid {
			t.Fatal(got)
		}
	}
	if got := Preview(t.Context(), never, 2, args); got.Outcome != Invalid || got.Version != 2 {
		t.Fatal(got)
	}
	if got := Preview(t.Context(), nil, 1, args); got.Outcome != Refused {
		t.Fatal(got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := Preview(ctx, never, 1, args); got.Outcome != Canceled {
		t.Fatal(got)
	}
	for _, corrupt := range []func(*Report){
		func(r *Report) { r.Handle = "other" },
		func(r *Report) { r.Snapshot = "" },
		func(r *Report) { r.Base = "main" },
		func(r *Report) { r.Changes = nil },
		func(r *Report) { r.Changes[0].From = "" },
		func(r *Report) { r.Changes[0].Path = "../old" },
		func(r *Report) { r.Requirements = nil },
		func(r *Report) { r.Requirements[0].Evidence = "" },
		func(r *Report) { r.Requirements[0].Name = "" },
		func(r *Report) { r.Requirements[0].Name = "te\ufffdst" },
		func(r *Report) { r.Requirements = append(r.Requirements, r.Requirements[0]) },
		func(r *Report) { r.Changes[0].Status = " M" },
		func(r *Report) { r.Changes[0].Status = "RR" },
	} {
		got := Preview(t.Context(), func(_ context.Context, req PreviewRequest) Response {
			r := Report{Workspace: Workspace{"sample", strings.Repeat("a", 40), req.Handle},
				Snapshot: strings.Repeat("b", 64), Changes: []Change{{"R ", "new", "old"}},
				Requirements: []Requirement{{"test", "missing"}}}
			corrupt(&r)
			return Response{Version: req.Version, Outcome: OK, Data: r}
		}, 1, args)
		if got.Outcome != Uncertain || got.Data != nil {
			t.Fatal(got)
		}
	}
}
