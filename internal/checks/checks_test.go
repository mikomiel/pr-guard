package checks

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os"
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

// captured returns the status lists of a fixture, by the note of their request.
func captured(t *testing.T, file string) map[string][]forge.Status {
	t.Helper()
	raw, err := os.ReadFile("../forge/forgejo/testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var replies []struct {
		Request string         `json:"request"`
		Body    jsontext.Value `json:"body"`
	}
	if err := json.Unmarshal(raw, &replies); err != nil {
		t.Fatal(err)
	}
	lists := map[string][]forge.Status{}
	for _, reply := range replies {
		if !strings.Contains(reply.Request, "/statuses/") {
			continue
		}
		var rows []struct {
			ID          int64  `json:"id"`
			Context     string `json:"context"`
			Status      string `json:"status"`
			Description string `json:"description"`
		}
		if err := json.Unmarshal(reply.Body, &rows); err != nil {
			t.Fatal(err)
		}
		_, note, _ := strings.Cut(reply.Request, " (")
		for _, row := range rows {
			lists[note] = append(lists[note], forge.Status{ID: row.ID, Name: row.Context, State: row.Status, Description: row.Description})
		}
	}
	return lists
}

// expect requires every name in want, in the order of their names.
func expect(t *testing.T, entries []forge.Status, summary string, want ...contract.Check) {
	t.Helper()
	var required []string
	for _, check := range want {
		required = append(required, check.Name)
	}
	list, got := Decide(entries, required)
	if !reflect.DeepEqual(list, want) || got != summary {
		t.Errorf("%s %+v, want %s %+v", got, list, summary, want)
	}
}

func job(name, conclusion string) contract.Check {
	return contract.Check{Name: "Case / " + name + " (pull_request)", Conclusion: conclusion}
}

// The measured cases have the same results on both versions.
func TestCapturedCases(t *testing.T) {
	lost := []contract.Check{job("after-hang", pending), job("hang", failure)}
	cases := map[string]struct {
		summary string
		checks  []contract.Check
	}{
		"queued, no runner yet)":  {pending, []contract.Check{job("queued", pending)}},
		"running)":                {pending, []contract.Check{job("running", pending)}},
		"second waits for first)": {pending, []contract.Check{job("first", pending), job("second", pending)}},
		"passed)":                 {success, []contract.Check{job("passed", success)}},
		"failed)":                 {failure, []contract.Check{job("failed", failure)}},
		"skipped)":                {skipped, []contract.Check{job("skipped", skipped)}},
		"after another program posts success with the name of the failed job)": {success, []contract.Check{job("failed", success)}},
		"old head after a newer push)":                                         {canceled, []contract.Check{job("canceled", canceled)}},
		"before the rerun)":                                                    {failure, []contract.Check{job("rerun", failure)}},
		"after a rerun by web page)":                                           {success, []contract.Check{job("rerun", success)}},
		"after a rerun by API)":                                                {success, []contract.Check{job("rerun", success)}},
		"fork pull request, waits for approval)":                               {pending, []contract.Check{job("approval", pending)}},
		"runner killed)":                                                       {failure, lost},
		"90 seconds after the runner came back)":                               {failure, lost},
	}
	for _, file := range []string{"v15-cases.json", "v17-cases.json"} {
		lists := captured(t, file)
		if len(lists) != 13 {
			t.Errorf("%s: %d cases", file, len(lists))
		}
		for note, entries := range lists {
			t.Run(file+" "+note, func(t *testing.T) {
				expect(t, entries, cases[note].summary, cases[note].checks...)
			})
		}
	}
}

// Closing skips the jobs again. 15.0 says success for them, 17.0 says skipped.
func TestCapturedClosed(t *testing.T) {
	for _, file := range []string{"v15-pull-closed.json", "v17-pull-closed.json"} {
		var entries []forge.Status
		for _, page := range captured(t, file) {
			entries = append(entries, page...)
		}
		var want []contract.Check
		for _, name := range []string{"CI / after-fail", "CI / fail", "CI / pass", "CI / skip", "CI / slow"} {
			want = append(want, contract.Check{Name: name + " (pull_request)", Conclusion: skipped})
		}
		want = append(want,
			contract.Check{Name: "Dup / lint (pull_request)", Conclusion: failure},
			contract.Check{Name: "Lint / lint (pull_request)", Conclusion: success})
		expect(t, entries, failure, want...)
	}
}

// The rerun of an older run wrote the newest entry. The capture is in the
// default order of the server, which is not the order of the IDs.
func TestCapturedOlderRun(t *testing.T) {
	lists := captured(t, "v17-rerun-older-run.json")
	if len(lists) != 1 {
		t.Fatalf("%d lists", len(lists))
	}
	for _, entries := range lists {
		last := slices.IndexFunc(entries, func(entry forge.Status) bool { return entry.ID == 51 })
		if last < 0 {
			t.Fatal("no entry 51")
		}
		// Both runs end in failure. Only a changed result shows that the entry of
		// the older run, and not the newer run, counts.
		for _, want := range []string{failure, success} {
			entries[last].State = want
			for range 2 {
				expect(t, entries, want, contract.Check{Name: "CI / fail (pull_request)", Conclusion: want})
				slices.Reverse(entries)
			}
		}
	}
}

// A name that the contract refuses must not make the whole reply unusable.
func TestShownName(t *testing.T) {
	list, _ := Decide([]forge.Status{
		{ID: 1, Name: "", State: "success"},
		{ID: 2, Name: "x\uFFFD", State: "failure"},
		{ID: 3, Name: "y\xff", State: "pending"},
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

func TestState(t *testing.T) {
	for _, test := range []struct{ state, description, want string }{
		{"success", "", success},
		{"success", "Has been skipped", skipped},
		{"failure", "Has been skipped", skipped},
		{"pending", "Has been skipped", skipped},
		{"success", "has been skipped", success},
		{"success", "Has been skipped.", success},
		{"pending", "", pending},
		{"skipped", "", skipped},
		{"canceled", "", canceled},
		{"cancelled", "", canceled},
		{"failure", "Has been cancelled", canceled},
		{"failure", "Has been cancelled ", failure},
		{"success", "Has been cancelled", success},
		{"error", "Has been cancelled", failure},
		{"failure", "", failure},
		{"error", "", failure},
		{"warning", "", failure},
		{"blocked", "", failure},
		{"neutral", "", failure},
		{"", "", failure},
		{"SUCCESS", "", failure},
		{"other", "", failure},
	} {
		for _, fromUser := range []bool{false, true} {
			entry := forge.Status{ID: 1, Name: "a", State: test.state, Description: test.description, FromUser: fromUser}
			expect(t, []forge.Status{entry}, test.want, contract.Check{Name: "a", Conclusion: test.want})
		}
	}
}

func TestSummary(t *testing.T) {
	all := []string{success, pending, skipped, canceled, failure} // each wins over those before it
	for i, first := range all {
		for j, second := range all {
			entries := []forge.Status{{ID: 1, Name: "a", State: first}, {ID: 2, Name: "b", State: second}}
			if _, got := Decide(entries, []string{"a", "b"}); got != all[max(i, j)] {
				t.Errorf("%s and %s: %s", first, second, got)
			}
		}
	}
}

func TestRequired(t *testing.T) {
	entries := []forge.Status{
		{ID: 3, Name: "a", State: "success"},
		{ID: 1, Name: "a", State: "failure"},
		{ID: 4, Name: "A", State: "failure"},
		{ID: 5, Name: "other", State: "pending"},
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
