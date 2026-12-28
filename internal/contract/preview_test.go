package contract

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
)

func report(handle string) Report {
	return Report{Workspace: Workspace{"sample", strings.Repeat("a", 40), handle},
		Snapshot: strings.Repeat("b", 64), Changes: []Change{{"R ", "new", "old"}},
		Requirements: []Requirement{{"test", "missing"}}}
}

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
			r := report(req.Handle)
			corrupt(&r)
			return Response{Version: req.Version, Outcome: OK, Data: r}
		}, 1, args)
		if got.Outcome != Uncertain || got.Data != nil {
			t.Fatal(got)
		}
	}
}

func TestPreviewInputs(t *testing.T) {
	line, text := strings.Repeat("ż", 500), strings.Repeat("ż", 4000)
	many := func(n int) (list []Input) {
		for i := range n {
			list = append(list, Input{Name: fmt.Sprintf("input-%d", i), Description: "One line."})
		}
		return list
	}
	value := func(v any) []Input { return []Input{{"risk", "One line.", true, v}} }
	for i, tc := range []struct {
		tip    string
		inputs []Input
		want   Outcome
	}{
		{"", nil, OK},
		{"absent", []Input{}, OK},
		{strings.Repeat("c", 40), many(32), OK},
		{strings.Repeat("c", 64), nil, Uncertain}, // The base has 40 digits.
		{strings.Repeat("c", 39), nil, Uncertain},
		{"main", nil, Uncertain},
		{"", many(33), Uncertain},
		{"", []Input{{"risk", line, false, nil}}, OK},
		{"", []Input{{"risk", line + "ż", false, nil}}, Uncertain},
		{"", []Input{{"risk", "", false, nil}}, Uncertain},
		{"", []Input{{"risk", "two\nlines", false, nil}}, Uncertain},
		{"", []Input{{"Risk", "One line.", false, nil}}, Uncertain},
		{"", []Input{{"", "One line.", false, nil}}, Uncertain},
		{"", []Input{{"paths", "One line.", false, nil}}, Uncertain}, // An argument of publish.
		{"", append(many(1), many(1)...), Uncertain},
		{"", value(text), OK},
		{"", value("two\nlines"), OK},
		{"", value([]string{"a", text}), OK},
		{"", value([]any{"a", "b"}), OK},
		{"", value(text + "ż"), Uncertain},
		{"", value(""), Uncertain},
		{"", value(" "), Uncertain},
		{"", value("\x1b[31mred"), Uncertain},
		{"", value([]string{}), Uncertain},
		{"", value(slices.Repeat([]string{"a"}, 32)), OK},
		{"", value(slices.Repeat([]string{"a"}, 33)), Uncertain},
		{"", value([]any{"a", 1.0}), Uncertain},
		{"", value(true), Uncertain},
		{"", value(map[string]any{"a": "b"}), Uncertain},
	} {
		got := Preview(t.Context(), func(_ context.Context, req PreviewRequest) Response {
			r := report(req.Handle)
			r.Tip, r.Inputs = tc.tip, tc.inputs
			return Response{Version: req.Version, Outcome: OK, Data: r}
		}, 1, []byte(`{"handle":"work-1"}`))
		if got.Outcome != tc.want {
			t.Errorf("case %d: got %s, want %s", i, got.Outcome, tc.want)
		}
	}
}

func TestCheckNameAndIsPathUnsafeRunes(t *testing.T) {
	if !IsCheckName(strings.Repeat("a", 500)) {
		t.Fatal("500-rune check name rejected")
	}
	if !IsCheckName(strings.Repeat("x", 226)) {
		t.Fatal("226-rune check name rejected")
	}
	bad := []string{
		"a\x1bb",
		"a\u0085b",
		"a\u202Eb",
		"a\u200Bb",
		"a\U000E0041b",
		"a\u2028b",
		"a\u2029b",
		"a\uFE0Fb",
		"a\xffb",
	}
	for _, s := range bad {
		if IsCheckName(s) {
			t.Errorf("IsCheckName accepted %q", s)
		}
		if IsPath(s) {
			t.Errorf("IsPath accepted %q", s)
		}
	}
	if IsCheckName(strings.Repeat("a", 501)) {
		t.Error("501-rune check name accepted")
	}
	if !IsName("topic/\u200B") || !IsName(strings.Repeat("a", 501)) {
		t.Error("IsName rejected valid non-check name")
	}
	if !(Kept{Kind: KeptBranch, Name: "topic/\u200B"}).valid() || !(Kept{Kind: KeptBranch, Name: strings.Repeat("a", 501)}).valid() {
		t.Error("KeptBranch rejected valid branch ref")
	}
	if !isLocation("/tmp/dir\uFE0F/work-1") {
		t.Error("isLocation rejected valid workspace path")
	}
	for _, name := range []string{"a\u200B", "a\x1bb", strings.Repeat("a", 501)} {
		gotPreview := Preview(t.Context(), func(_ context.Context, req PreviewRequest) Response {
			r := report(req.Handle)
			r.Requirements[0].Name = name
			return Response{Version: req.Version, Outcome: OK, Data: r}
		}, 1, []byte(`{"handle":"work-1"}`))
		if gotPreview.Outcome != Uncertain || gotPreview.Data != nil {
			t.Errorf("Preview accepted unsafe requirement %q: %+v", name, gotPreview)
		}
		gotReq := Read(t.Context(), func(context.Context, Request) Response {
			return Response{Version: 1, Outcome: OK, Data: RequiredChecks{
				Revision: Revision{Repository: "example", PullRequest: 1, Head: strings.Repeat("a", 40)},
				Checks:   []RequiredCheck{{Name: name}},
			}}
		}, 1, PublishRequirements, []byte(`{"repository":"example","pull_request":1}`))
		if gotReq.Outcome != Uncertain || gotReq.Data != nil {
			t.Errorf("RequiredChecks accepted unsafe check %q: %+v", name, gotReq)
		}
	}
	gotRefresh := Refresh(t.Context(), func(_ context.Context, req RefreshRequest) Response {
		return Response{Version: req.Version, Outcome: OK, Data: Refreshed{
			Repository: "example",
			Handle:     req.Handle,
			Base:       strings.Repeat("a", 40),
			Head:       strings.Repeat("b", 40),
			State:      RefreshConflicted,
			Paths:      []string{"a\u200B"},
		}}
	}, 1, []byte(`{"handle":"work-1"}`))
	if gotRefresh.Outcome != Uncertain || gotRefresh.Data != nil {
		t.Errorf("Refresh accepted unsafe path: %+v", gotRefresh)
	}
	gotResolve := Resolve(t.Context(), func(context.Context, ResolveRequest) Response {
		t.Fatal("unexpected resolve dispatch")
		return Response{}
	}, 1, []byte(`{"handle":"work-1","step":"complete","keep":["a\u200B"]}`))
	if gotResolve.Outcome != Invalid {
		t.Errorf("Resolve accepted unsafe keep path: %+v", gotResolve)
	}
}
