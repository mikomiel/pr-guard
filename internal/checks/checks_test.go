package checks

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	pending  = contract.ConclusionPending
	success  = contract.ConclusionSuccess
	failure  = contract.ConclusionFailure
	canceled = contract.ConclusionCanceled
	skipped  = contract.ConclusionSkipped
)

// A name that the contract refuses must not make the whole reply unusable.
func TestShownName(t *testing.T) {
	list, _ := Decide([]forge.Status{
		{ID: 1, Name: "", Conclusion: success},
		{ID: 2, Name: "x\uFFFD", Conclusion: failure},
		{ID: 3, Name: "y\xff", Conclusion: pending},
	}, nil)
	want := []contract.Check{{Name: "?", Conclusion: success}, {Name: "x?", Conclusion: failure}, {Name: "y?", Conclusion: pending}}
	if !reflect.DeepEqual(list, want) {
		t.Errorf("%+v", list)
	}
	data := contract.CheckList{Revision: contract.Revision{Repository: "example", PullRequest: 1, Head: strings.Repeat("a", 40)}, Checks: list}
	res := contract.Read(t.Context(), func(context.Context, contract.Request) contract.Response {
		return contract.Response{Version: contract.Version, Outcome: contract.OK, Data: data}
	}, contract.Version, contract.CIStatus, []byte(`{"repository":"example","pull_request":1}`))
	if res.Outcome != contract.OK {
		t.Error(res.Outcome)
	}
}

func TestSummary(t *testing.T) {
	all := []string{success, pending, skipped, canceled, failure} // each wins over those before it
	for i, first := range all {
		for j, second := range all {
			entries := []forge.Status{{ID: 1, Name: "a", Conclusion: first}, {ID: 2, Name: "b", Conclusion: second}}
			if _, got := Decide(entries, []string{"a", "b"}); got != all[max(i, j)] {
				t.Errorf("%s and %s: %s", first, second, got)
			}
		}
	}
}

func TestUnknownConclusion(t *testing.T) {
	for _, conclusion := range []string{"", "passed"} {
		if _, got := Decide([]forge.Status{{ID: 1, Name: "a", Conclusion: conclusion}}, []string{"a"}); got != failure {
			t.Errorf("%q: %s", conclusion, got)
		}
	}
}

func TestRequired(t *testing.T) {
	entries := []forge.Status{
		{ID: 3, Name: "a", Conclusion: success},
		{ID: 1, Name: "a", Conclusion: failure},
		{ID: 4, Name: "A", Conclusion: failure},
		{ID: 5, Name: "other", Conclusion: pending},
	}
	others := []contract.Check{{Name: "A", Conclusion: failure}, {Name: "a", Conclusion: success}}
	other := contract.Check{Name: "other", Conclusion: pending}
	for _, test := range []struct {
		required []string
		summary  string
		list     []contract.Check
	}{
		// Other entries, also with another case of the name, change nothing.
		{[]string{"a"}, success, append(slices.Clone(others), other)},
		{[]string{"a", "a"}, success, append(slices.Clone(others), other)},
		{[]string{"a", "b"}, pending, append(slices.Clone(others), contract.Check{Name: "b", Conclusion: pending}, other)},
		{[]string{"a "}, pending, []contract.Check{others[0], others[1], {Name: "a ", Conclusion: pending}, other}},
		{nil, pending, append(slices.Clone(others), other)},
	} {
		list, summary := Decide(entries, test.required)
		if summary != test.summary || !reflect.DeepEqual(list, test.list) {
			t.Errorf("%q: %s %+v", test.required, summary, list)
		}
	}
	// Without a required name, a passed entry is not success. The empty list
	// is not null in a reply.
	if _, summary := Decide(entries[:1], nil); summary != pending {
		t.Error(summary)
	}
	if list, summary := Decide(nil, nil); list == nil || len(list) != 0 || summary != pending {
		t.Errorf("%s %#v", summary, list)
	}
}

func TestShownSanitizesAndKeepsRawMatching(t *testing.T) {
	if got := Shown("\x1b[31m\u0085a\u202E\u200B\U000E0041\uFE0F\u2028b"); got != "[31mab" {
		t.Fatalf("got %q", got)
	}
	if got := Shown("\u200B\u202E\U000E0041\x1b"); got != "?" {
		t.Fatalf("all invisible: got %q", got)
	}
	if got := Shown(strings.Repeat("ż", 501)); got != strings.Repeat("ż", 500) {
		t.Fatalf("len %d", len([]rune(got)))
	}
	raw := "a\u200B"
	list, summary := Decide([]forge.Status{{ID: 1, Name: raw, Conclusion: success}}, []string{raw})
	if summary != success || !reflect.DeepEqual(list, []contract.Check{{Name: "a", Conclusion: success}}) {
		t.Fatalf("%s %+v", summary, list)
	}
	_, summary = Decide([]forge.Status{{ID: 1, Name: "a", Conclusion: success}}, []string{raw})
	if summary != pending {
		t.Fatalf("stripped name must not satisfy raw required check: %s", summary)
	}
}
