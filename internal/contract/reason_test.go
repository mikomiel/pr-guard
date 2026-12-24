package contract

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
)

func TestProblems(t *testing.T) {
	long := strings.Repeat("ż", 500)
	for _, tc := range []struct {
		name           string
		reported, want []ProblemEntry
	}{
		{"none", nil, nil},
		{"empty list", []ProblemEntry{}, nil},
		{"known argument", []ProblemEntry{{"base", "Not the tip."}}, []ProblemEntry{{"base", "Not the tip."}}},
		{"unknown field", []ProblemEntry{{"synthetic-marker", "Not the tip."}}, []ProblemEntry{{"", "Not the tip."}}},
		{"longest message", []ProblemEntry{{"", long}}, []ProblemEntry{{"", long}}},
		{"bad messages", []ProblemEntry{{"base", ""}, {"", " "}, {"", long + "ż"}, {"", "two\nlines"}, {"", "a\ttab"}, {"", "a\u2028b"},
			{"", "\x1b[31mred"}, {"", "bad\xff"}, {"", "kept"}}, []ProblemEntry{{"", "kept"}}},
		{"only bad messages", []ProblemEntry{{"base", ""}}, nil},
		{"too many", []ProblemEntry{{"", "1"}, {"", ""}, {"", "2"}, {"", "3"}, {"", "4"}, {"", "5"}, {"", "6"}},
			[]ProblemEntry{{"", "1"}, {"", "2"}, {"", "3"}, {"", "4"}, {"", "5"}}},
	} {
		for _, outcome := range []Outcome{Invalid, Refused, Canceled, Uncertain, OK} {
			res := Preview(t.Context(), func(context.Context, PreviewRequest) Response {
				res := Response{Version: 1, Outcome: outcome, Problems: &tc.reported}
				if outcome == OK {
					res.Data = report("work-1")
				}
				return res
			}, 1, []byte(`{"handle":"work-1"}`))
			var got, want []ProblemEntry
			if res.Problems != nil {
				got = *res.Problems
			}
			if outcome == Invalid || outcome == Refused {
				want = tc.want
			}
			raw, err := json.Marshal(res)
			if err != nil || res.Outcome != outcome || !reflect.DeepEqual(got, want) || strings.Contains(string(raw), `"problems"`) != (want != nil) {
				t.Errorf("%s, %s: got %s, %v, want %q", tc.name, outcome, raw, err, want)
			}
		}
	}
}

func TestRequirementsNotMet(t *testing.T) {
	for _, outcome := range []Outcome{Refused, Invalid} {
		res := Preview(t.Context(), func(context.Context, PreviewRequest) Response {
			return Response{Version: 1, Outcome: outcome, Reason: "requirements_not_met", Field: "handle"}
		}, 1, []byte(`{"handle":"work-1"}`))
		want := Response{Version: 1, Outcome: outcome}
		if outcome == Refused {
			want.Reason = "requirements_not_met" // It never names a field.
		}
		if res != want {
			t.Errorf("got %+v, want %+v", res, want)
		}
	}
}
