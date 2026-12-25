package contract

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

func TestRetireArguments(t *testing.T) {
	snapshot := strings.Repeat("c", 64)
	type result struct {
		reason Reason // Empty if the backend gets the request.
		field  string
	}
	for args, want := range map[string]result{
		`{"handle":"work-1"}`:                              {},
		`{"handle":"work-1","discard":"` + snapshot + `"}`: {},
		`{}`:                                 {MissingField, "handle"},
		`{"handle":"../work"}`:               {InvalidValue, "handle"},
		`{"handle":"work-1","discard":""}`:   {InvalidValue, "discard"},
		`{"handle":"work-1","discard":null}`: {InvalidValue, "discard"},
		`{"handle":"work-1","discard":true}`: {InvalidValue, "discard"},
		`{"handle":"work-1","discard":"` + snapshot[24:] + `"}`:             {InvalidValue, "discard"}, // A commit ID.
		`{"handle":"work-1","discard":"` + strings.ToUpper(snapshot) + `"}`: {InvalidValue, "discard"},
		`{"handle":"work-1","path":"/srv/work-1"}`:                          {UnknownField, ""},
	} {
		var sent []RetireRequest
		got := Retire(t.Context(), func(_ context.Context, r RetireRequest) Response {
			sent = append(sent, r)
			return Response{Version: 1, Outcome: Refused, Reason: LocalChanges}
		}, 1, []byte(args))
		if want.reason != "" {
			if len(sent) != 0 || got != (Response{Version: 1, Outcome: Invalid, Reason: want.reason, Field: want.field}) {
				t.Errorf("%s: sent %+v, got %+v", args, sent, got)
			}
			continue
		}
		req := RetireRequest{Version: 1, Handle: "work-1"}
		if strings.Contains(args, "discard") {
			req.Discard = snapshot
		}
		if len(sent) != 1 || sent[0] != req {
			t.Errorf("%s: sent %+v", args, sent)
		}
	}
}

func TestRetireReplies(t *testing.T) {
	id := strings.Repeat("a", 40)
	kept := func(list ...Kept) Retired { return Retired{"sample", "work-1", append([]Kept{}, list...)} }
	// Clients compare the kinds, so the test spells them out.
	valid := []Payload{kept(), kept(Kept{"branch", "task/fix-parser"}, Kept{"commit", id}, Kept{"archive", "Task-fix_1.20260101T000000Z"}),
		kept(Kept{"branch", "refs/kept/work-1"}, Kept{"branch", "zażółć"}, Kept{"commit", strings.Repeat("b", 64)}),
		kept(Kept{"commit", id}, Kept{"archive", id}, Kept{"archive", strings.Repeat("a", 255)})}
	invalid := []Payload{nil, Claimed{}, Retired{"sample", "work-1", nil}, Retired{"sample", "work-2", []Kept{}}, Retired{"/srv/sample", "work-1", []Kept{}},
		kept(Kept{"commit", id}, Kept{"commit", id}), kept(Kept{"", "main"}), kept(Kept{"path", "main"})}
	for kind, names := range map[string][]string{
		"branch": {"", "/srv/work-1", "../work-1", "./work-1", "work//1", "work/", "a b", "a\n", "a\x7f", "a~1", "a^", "a:b", "a?", "a*", "a[1]", `C\work`,
			"a..b", "a@{1}", "@", "-d", ".git", "a/.git", "a.lock", "a.lock/b", "a.", "\xff", "\ufffd"},
		"commit":  {"", "main", id[1:], strings.ToUpper(id), "/srv/" + id},
		"archive": {"", "/srv/kept", "kept/1", "..", ".hidden", "-1", "a b", "a\n", strings.Repeat("a", 256)},
	} {
		for _, name := range names {
			invalid = append(invalid, kept(Kept{kind, name}))
		}
	}
	retire := func(reply Response) Response {
		return Retire(t.Context(), func(context.Context, RetireRequest) Response { return reply }, 1, []byte(`{"handle":"work-1"}`))
	}
	for i, data := range append(valid, invalid...) {
		for _, outcome := range []Outcome{OK, Uncertain} {
			want := Response{Version: 1, Outcome: Uncertain}
			if i < len(valid) {
				want = Response{Version: 1, Outcome: outcome, Data: data}
			}
			if got := retire(Response{Version: 1, Outcome: outcome, Data: data}); !reflect.DeepEqual(got, want) {
				t.Errorf("%s %+v: got %+v", outcome, data, got)
			}
		}
	}
	for _, want := range []Response{{Reason: "local_changes"}, {Reason: "pull_request_open"}, {Reason: "stale_revision", Field: "discard"}} {
		want.Version, want.Outcome = 1, Refused
		if got := retire(want); got != want {
			t.Errorf("got %+v, want %+v", got, want)
		}
	}
}
