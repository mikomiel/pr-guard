package contract

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

func TestHoldArguments(t *testing.T) {
	type badValue struct {
		field string
		value any // Nil leaves the field out.
		want  Reason
	}
	target := []badValue{
		{"handle", nil, MissingField}, {"handle", "../work", InvalidValue}, {"head", nil, MissingField}, {"head", "main", InvalidValue},
		{"owner", "other", UnknownField}, {"pull_request", 1, UnknownField},
	}
	id := strings.Repeat("a", 40)
	for _, op := range []struct {
		call func([]byte) Response
		args map[string]any
		bad  []badValue
	}{
		{func(raw []byte) Response { return Hold(t.Context(), nil, 1, raw) },
			map[string]any{"handle": "work-1", "head": id}, []badValue{{"hold", 3, UnknownField},
				{"reason", "", InvalidValue}, {"reason", json.RawMessage("null"), InvalidValue}, {"reason", 3, InvalidValue},
				{"reason", "two\nlines", InvalidValue}, {"reason", " Wait.", InvalidValue}, {"reason", strings.Repeat("é", 501), InvalidValue},
				{"reason", strings.Repeat("é", 500), BackendUnavailable}}},
		{func(raw []byte) Response { return ReleaseHold(t.Context(), nil, 1, raw) },
			map[string]any{"handle": "work-1", "head": id, "hold": 3}, []badValue{{"reason", "Wait.", UnknownField}, {"hold", nil, MissingField}, {"hold", "3", InvalidValue},
				{"hold", 1.5, InvalidValue}, {"hold", 0, InvalidValue}, {"hold", 9007199254740992, InvalidValue}, {"hold", 9007199254740991, BackendUnavailable}}},
	} {
		for _, tc := range append(op.bad, target...) {
			args := maps.Clone(op.args)
			if args[tc.field] = tc.value; tc.value == nil {
				delete(args, tc.field)
			}
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			want := Response{Version: 1, Outcome: Invalid, Reason: tc.want, Field: tc.field}
			switch tc.want {
			case UnknownField:
				want.Field = ""
			case BackendUnavailable: // The value is allowed.
				want.Outcome, want.Field = Refused, ""
			}
			if got := op.call(raw); got != want {
				t.Errorf("%s: got %+v, want %+v", raw, got, want)
			}
		}
	}
}

func TestHoldReplies(t *testing.T) {
	id := strings.Repeat("a", 40)
	good, foreign := Target{"work-1", id, "sample", 7}, Target{"work-2", id, "sample", 7}
	target := `{"handle":"work-1","head":"` + id + `"`
	hold := func(reply Response) Response {
		return Hold(t.Context(), func(context.Context, HoldRequest) Response { return reply }, 1, []byte(target+`}`))
	}
	release := func(reply Response) Response {
		return ReleaseHold(t.Context(), func(context.Context, ReleaseRequest) Response { return reply }, 1, []byte(target+`,"hold":3}`))
	}
	for _, tc := range []struct {
		call          func(Response) Response
		data          Payload
		ok, uncertain bool // Whether that outcome keeps the data.
	}{
		{hold, PlacedHold{good, 3}, true, true}, {hold, PlacedHold{good, 0}, false, true}, {hold, PlacedHold{good, -1}, false, false},
		{hold, PlacedHold{good, 9007199254740991}, true, true}, {hold, PlacedHold{good, 9007199254740992}, false, false}, {hold, PlacedHold{foreign, 3}, false, false}, {hold, ReleasedHold{good, 3, RemainingNone}, false, false},
		{release, ReleasedHold{good, 3, RemainingNone}, true, true}, {release, ReleasedHold{good, 3, RemainingSelf}, true, true},
		{release, ReleasedHold{good, 3, RemainingOther}, true, true}, {release, ReleasedHold{good, 3, ""}, false, true},
		{release, ReleasedHold{good, 3, "alice"}, false, false}, {release, ReleasedHold{good, 4, RemainingNone}, false, false},
		{release, ReleasedHold{foreign, 3, RemainingNone}, false, false}, {release, PlacedHold{good, 3}, false, false},
	} {
		for outcome, keep := range map[Outcome]bool{OK: tc.ok, Uncertain: tc.uncertain} {
			want := Response{Version: 1, Outcome: Uncertain}
			if keep {
				want = Response{Version: 1, Outcome: outcome, Data: tc.data}
			}
			if got := tc.call(Response{Version: 1, Outcome: outcome, Data: tc.data}); got != want {
				t.Errorf("%s %+v: got %+v", outcome, tc.data, got)
			}
		}
	}
}
