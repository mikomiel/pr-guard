package forgejo

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/checks"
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
	raw, err := os.ReadFile("testdata/" + file)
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
			conclusion, _ := conclude(row.Status, row.Description)
			lists[note] = append(lists[note], forge.Status{ID: row.ID, Name: row.Context, Conclusion: conclusion})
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
	list, got := checks.Decide(entries, required)
	if !reflect.DeepEqual(list, want) || got != summary {
		t.Errorf("%s %+v, want %s %+v", got, list, summary, want)
	}
}

func job(name, conclusion string) contract.Check {
	return contract.Check{Name: "Case / " + name + " (pull_request)", Conclusion: conclusion}
}

// The results of the measured cases.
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
	lists := captured(t, "v17-cases.json")
	if len(lists) != 13 {
		t.Errorf("%d cases", len(lists))
	}
	for note, entries := range lists {
		t.Run(note, func(t *testing.T) {
			expect(t, entries, cases[note].summary, cases[note].checks...)
		})
	}
}

// Closing skips the jobs again.
func TestCapturedClosed(t *testing.T) {
	var entries []forge.Status
	for _, page := range captured(t, "v17-pull-closed.json") {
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
			entries[last].Conclusion = want
			for range 2 {
				expect(t, entries, want, contract.Check{Name: "CI / fail (pull_request)", Conclusion: want})
				slices.Reverse(entries)
			}
		}
	}
}

// The client gives each entry the conclusion of its state and description.
func TestConclusion(t *testing.T) {
	var body string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "1")
		io.WriteString(w, body)
	})
	for _, test := range []struct{ state, description, want string }{
		{"success", "", success},
		{"pending", "", pending},
		{"skipped", "", skipped},
		{"skipped", "Has been skipped", skipped},
		{"success", "Has been skipped", success}, // only the state says skipped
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
		body = "[" + strings.NewReplacer(`"status":"success"`, fmt.Sprintf(`"status":%q`, test.state),
			`"description":""`, fmt.Sprintf(`"description":%q`, test.description)).Replace(row) + "]"
		got, err := c.Statuses(t.Context(), "o/r", sha)
		unknown := slices.Contains([]string{"blocked", "neutral", "", "SUCCESS", "other"}, test.state)
		if err != nil || len(got) != 1 || got[0].Conclusion != test.want || got[0].Unknown != unknown {
			t.Errorf("%q %q: %+v, %v", test.state, test.description, got, err)
		}
	}
}
