package contract

import (
	"context"
	"slices"
	"strings"
	"testing"
)

func TestClaimValidation(t *testing.T) {
	never := func(context.Context, ClaimRequest) Response {
		t.Fatal("unexpected dispatch")
		return Response{}
	}
	invalid := func(reason Reason, field string) Response {
		return Response{Version: 1, Outcome: Invalid, Reason: reason, Field: field}
	}
	for args, want := range map[string]Response{
		`{}`:                             invalid(MissingField, "handle"),
		`{"handle":""}`:                  invalid(InvalidValue, "handle"),
		`{"handle":"../other"}`:          invalid(InvalidValue, "handle"),
		`{"handle":"a","handle":"b"}`:    invalid(DuplicateField, "handle"),
		`{"handle":"a","session":"b"}`:   invalid(UnknownField, ""), // Nobody can send a label
		`{"handle":"a","principal":"b"}`: invalid(UnknownField, ""), // or a principal.
		`{"handle":"a"}{}`:               invalid(MalformedArguments, ""),
	} {
		if got := Claim(t.Context(), never, 1, []byte(args)); got != want {
			t.Errorf("%s: got %+v, want %+v", args, got, want)
		}
	}
	args := []byte(`{"handle":"work-1"}`)
	if got := Claim(t.Context(), never, 2, args); got != (Response{Version: 2, Outcome: Invalid, Reason: UnsupportedVersion}) {
		t.Error(got)
	}
	if got := Claim(t.Context(), nil, 1, args); got != (Response{Version: 1, Outcome: Refused, Reason: BackendUnavailable}) {
		t.Error(got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := Claim(ctx, never, 1, args); got != (Response{Version: 1, Outcome: Canceled}) {
		t.Error(got)
	}
	for _, op := range []Operation{OpClaim, OpRelease} {
		if got := Read(t.Context(), nil, 1, op, args); got != invalid(UnknownOperation, "") {
			t.Errorf("%s accepted as a read: %+v", op, got)
		}
	}
}

func TestClaimOnce(t *testing.T) {
	ok := Claimed{Workspace: Workspace{"sample", strings.Repeat("a", 40), "work-1"}, LeaseSeconds: 1800}
	with := func(change func(*Claimed)) Response {
		c := ok
		change(&c)
		return Response{Version: 1, Outcome: OK, Data: c}
	}
	valid := []Response{
		with(func(*Claimed) {}),
		with(func(c *Claimed) { c.LeaseSeconds, c.Unresolved, c.TakenOver = 1, true, true }),
		with(func(c *Claimed) { c.LeaseSeconds = 1<<53 - 1 }),
	}
	for _, reason := range []Reason{"backend_unavailable", "unknown_workspace", "busy", "held"} {
		valid = append(valid, Response{Version: 1, Outcome: Refused, Reason: reason})
	}
	for i, reply := range append(valid,
		with(func(c *Claimed) { c.Handle = "work-2" }),
		with(func(c *Claimed) { c.Repository = "" }),
		with(func(c *Claimed) { c.Base = "main" }),
		with(func(c *Claimed) { c.LeaseSeconds = 0 }), // Nothing was claimed.
		with(func(c *Claimed) { c.LeaseSeconds = 1 << 53 }),
		Response{Version: 1, Outcome: OK},
		Response{Version: 1, Outcome: OK, Data: Prepared{Workspace: ok.Workspace}},
		Response{Version: 1, Outcome: Uncertain, Data: ok},
		Response{Version: 1, Outcome: Refused, Reason: Held, Data: ok},
	) {
		want := Response{Version: 1, Outcome: Uncertain}
		if i < len(valid) {
			want = reply
		}
		calls := 0
		got := Claim(t.Context(), func(_ context.Context, req ClaimRequest) Response {
			calls++
			if req != (ClaimRequest{1, "work-1"}) {
				t.Fatal(req)
			}
			return reply
		}, 1, []byte(`{"handle":"work-1"}`))
		if calls != 1 || got != want {
			t.Errorf("reply %+v: got %+v after %d calls", reply, got, calls)
		}
	}
}

func TestReleaseLeases(t *testing.T) {
	refused := Response{Version: 1, Outcome: Refused, Reason: BackendUnavailable}
	for _, tc := range []struct{ reply, want Response }{
		{Response{Version: 1, Outcome: OK}, Response{Version: 1, Outcome: OK}},
		{refused, refused},
		{Response{Version: 1, Outcome: OK, Data: Claimed{}}, Response{Version: 1, Outcome: Uncertain}},
		{Response{Version: 1, Outcome: Uncertain}, Response{Version: 1, Outcome: Uncertain}},
		{Response{Version: 2, Outcome: OK}, Response{Version: 1, Outcome: Uncertain}},
	} {
		calls := 0
		got := ReleaseLeases(t.Context(), func(_ context.Context, req ReleaseLeasesRequest) Response {
			calls++
			return tc.reply
		}, 1)
		if calls != 1 || got != tc.want {
			t.Errorf("reply %+v: got %+v after %d calls", tc.reply, got, calls)
		}
	}
	if got := ReleaseLeases(t.Context(), nil, 1); got != refused {
		t.Error(got)
	}
}

// The handle is the only argument that these reasons can be about.
func TestWorkspaceReasons(t *testing.T) {
	for _, reason := range []Reason{"unknown_workspace", "not_holder", "held", "busy", "unresolved"} {
		for _, outcome := range []Outcome{Refused, Invalid, Uncertain} {
			want := Response{Version: 1, Outcome: outcome}
			if outcome == Refused {
				want.Reason = reason
			}
			got := Preview(t.Context(), func(context.Context, PreviewRequest) Response {
				return Response{Version: 1, Outcome: outcome, Reason: reason, Field: "handle"}
			}, 1, []byte(`{"handle":"work-1"}`))
			if got != want {
				t.Errorf("%s with %s: got %+v", outcome, reason, got)
			}
		}
	}
}

func TestLaneFields(t *testing.T) {
	ok := Lane{Handle: "work-1", Repository: "sample", Base: strings.Repeat("a", 40), CreatedAt: "2026-01-02T03:04:05Z", Holder: "none"}
	with := func(change func(*Lane)) Lane {
		l := ok
		change(&l)
		return l
	}
	valid := []Lane{ok,
		with(func(l *Lane) { l.Base = strings.Repeat("b", 64) }),
		with(func(l *Lane) { l.Holder, l.Unresolved = "self", true }),
		with(func(l *Lane) { l.Holder = "other" }),
		with(func(l *Lane) { l.Path = "/srv/work 1" }),
	}
	lanes := slices.Clone(valid)
	for _, base := range []string{"", "main", strings.Repeat("a", 39), strings.Repeat("A", 40)} {
		lanes = append(lanes, with(func(l *Lane) { l.Base = base }))
	}
	for _, at := range []string{"", "2026-01-02", "2026-01-02T03:04:05", "2026-01-02T03:04:05+00:00", "2026-01-02T03:04:05+01:00",
		"2026-01-02T03:04:05.5Z", "2026-02-30T03:04:05Z", "1767322800"} {
		lanes = append(lanes, with(func(l *Lane) { l.CreatedAt = at }))
	}
	for _, holder := range []string{"", "Self", "4d7a"} {
		lanes = append(lanes, with(func(l *Lane) { l.Holder = holder }))
	}
	for _, path := range []string{"/", "work-1", "/a/../work-1", "/srv/", "//srv", "/srv/\xff", "/srv/\x00"} {
		lanes = append(lanes, with(func(l *Lane) { l.Path = path }))
	}
	for i, lane := range lanes {
		want := Uncertain
		if i < len(valid) {
			want = OK
		}
		got := Read(t.Context(), func(context.Context, Request) Response {
			return Response{Version: 1, Outcome: OK, Data: LaneList{Repositories: []string{"sample"}, Lanes: []Lane{lane}}}
		}, 1, Lanes, []byte(`{}`))
		if got.Outcome != want {
			t.Errorf("%+v: got %s, want %s", lane, got.Outcome, want)
		}
	}
}
