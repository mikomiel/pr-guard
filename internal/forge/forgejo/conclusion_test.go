package forgejo

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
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

// closedCapture serves the captured entries of the closed pull request. Run 15
// is the run of the closing; it wrote the last three entries. run is the answer
// for that run, and later the list of all runs, which honours its filters.
func closedCapture(t *testing.T, code int, run, later string, requests *[]string) *Client {
	t.Helper()
	raw, err := os.ReadFile("testdata/v17-pull-closed.json")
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
	var rows []map[string]any
	for _, reply := range replies {
		if strings.Contains(reply.Request, "/statuses/") {
			var page []map[string]any
			if err := json.Unmarshal(reply.Body, &page); err != nil {
				t.Fatal(err)
			}
			rows = append(rows, page...)
		}
	}
	for _, row := range rows {
		row["creator"] = nil
	}
	slices.SortFunc(rows, func(a, b map[string]any) int { return cmp.Compare(a["id"].(float64), b["id"].(float64)) })
	list, err := json.Marshal(rows)
	if err != nil {
		t.Fatal(err)
	}
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/statuses/"+sha):
			w.Header().Set("X-Total-Count", strconv.Itoa(len(rows)))
			w.Write(list)
		case strings.HasSuffix(r.URL.Path, "/actions/runs") && r.URL.Query().Has("workflow_id"):
			query := r.URL.Query()
			*requests = append(*requests, query.Get("workflow_id")+" "+query.Get("ref")+query.Get("head_sha"))
			if query.Get("page") != "1" {
				t.Errorf("request %s", r.URL)
			}
			io.WriteString(w, filterRuns(t, later, query))
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			*requests = append(*requests, r.URL.Query().Get("run_number"))
			w.WriteHeader(code)
			io.WriteString(w, run)
		default:
			t.Errorf("request %s", r.URL)
		}
	})
}

// filterRuns leaves out the runs that Forgejo 17.0.5 does not list for query. A
// text that is not a list stays as it is.
func filterRuns(t *testing.T, list string, query url.Values) string {
	t.Helper()
	var all struct {
		Total *int             `json:"total_count,omitempty"`
		Runs  []map[string]any `json:"workflow_runs"`
	}
	if json.Unmarshal([]byte(list), &all) != nil {
		return list
	}
	n := len(all.Runs)
	all.Runs = slices.DeleteFunc(all.Runs, func(run map[string]any) bool {
		ref := run["prettyref"].(string)
		if number, pull := strings.CutPrefix(ref, "#"); pull {
			ref = "refs/pull/" + number + "/head"
		}
		return run["workflow_id"] != query.Get("workflow_id") ||
			query.Has("head_sha") && run["commit_sha"] != query.Get("head_sha") || query.Has("ref") && ref != query.Get("ref")
	})
	if all.Total != nil {
		*all.Total -= n - len(all.Runs)
	}
	body, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// Closing skips the jobs again. The skipped entries do not replace the results
// that were there.
func TestCapturedClosed(t *testing.T) {
	closingRun := `{"workflow_runs":[{"id":15,"index_in_repo":15,"workflow_id":"ci.yml","commit_sha":"` + sha +
		`","prettyref":"#1","trigger_event":"pull_request","event_payload":"{\"action\":\"closed\",\"number\":1}"}]}`
	change := func(old, new string) string {
		if !strings.Contains(closingRun, old) {
			t.Fatalf("no %s", old)
		}
		return strings.Replace(closingRun, old, new, 1)
	}
	// The list of the runs of the workflow, the newest first, as after a reopen.
	list := func(total string, runs ...string) string {
		return `{"total_count":` + total + `,"workflow_runs":[` + strings.Join(runs, ",") + `]}`
	}
	// The head of a pull request in the event is where Forgejo writes the results.
	of := func(pull, index int, workflow, commit, head, trigger, action string) string {
		return fmt.Sprintf(`{"id":%d,"index_in_repo":%d,"workflow_id":%q,"commit_sha":%q,"prettyref":"#%d",`+
			`"trigger_event":%q,"event_payload":"{\"action\":\"%s\",\"pull_request\":{\"head\":{\"sha\":\"%s\"}}}"}`,
			index, index, workflow, commit, pull, trigger, action, head)
	}
	run := func(index int, workflow, commit, trigger, action string) string {
		return of(1, index, workflow, commit, commit, trigger, action)
	}
	other := strings.Repeat("b", 40)
	both := []string{"15", "ci.yml refs/pull/1/head", "ci.yml " + sha}
	closedRun := run(15, "ci.yml", sha, "pull_request", "closed")
	for name, test := range map[string]struct {
		later   string
		ignored bool
	}{
		"reopened later":        {list("2", run(19, "ci.yml", sha, "pull_request", "reopened"), closedRun), false},
		"target later":          {list("2", run(19, "ci.yml", sha, "pull_request_target", "synchronized"), closedRun), false},
		"reopened, then closed": {list("3", run(20, "ci.yml", sha, "pull_request", "closed"), run(19, "ci.yml", sha, "pull_request", "reopened"), closedRun), false},
		"closed again":          {list("2", run(19, "ci.yml", sha, "pull_request", "closed"), closedRun), true},
		"reopened before":       {list("2", closedRun, run(14, "ci.yml", sha, "pull_request", "reopened")), true},
		"a later push":          {list("2", run(19, "ci.yml", sha, "push", ""), closedRun), true},
		"another workflow":      {list("2", run(21, "a.yml", sha, "pull_request", "opened"), closedRun), true},
		"another head":          {list("2", run(20, "ci.yml", other, "pull_request", "opened"), closedRun), true},
		// The run of a target has another commit, but its result is of this head.
		"target, other commit": {list("2", of(1, 19, "ci.yml", other, sha, "pull_request_target", "reopened"), closedRun), false},
		"head not known":       {list("2", of(1, 19, "ci.yml", other, "", "pull_request_target", "reopened"), closedRun), false},
		"another pull request": {list("2", of(2, 19, "ci.yml", sha, sha, "pull_request", "opened"), closedRun), false},
		"no closing run":       {list("0"), false},
		"the page ends above":  {list("2", run(19, "ci.yml", sha, "pull_request", "closed")), false},
		"no total":             {`{"workflow_runs":[` + closedRun + `]}`, false},
		"not a list":           {`[]`, false},
	} {
		var requests []string
		entries, err := closedCapture(t, http.StatusOK, closingRun, test.later, &requests).Statuses(t.Context(), "example/widget", sha)
		if err != nil {
			t.Fatal(err)
		}
		at := slices.IndexFunc(entries, func(e forge.Status) bool { return e.Name == "CI / pass (pull_request)" && e.Conclusion == success })
		kept := checks.Newest(entries)["CI / pass (pull_request)"]
		if (kept.Conclusion == success) != test.ignored || test.ignored != (at >= 0 && entries[at].ID == kept.ID) ||
			test.ignored && !slices.Equal(requests, both) || len(requests) > len(both) {
			t.Errorf("%s: %+v, requests %v", name, kept, requests)
		}
	}
	for name, test := range map[string]struct {
		code    int
		run     string
		ignored bool
	}{
		"closing":                 {http.StatusOK, closingRun, true},
		"closing, target":         {http.StatusOK, change(`"pull_request","event_payload"`, `"pull_request_target","event_payload"`), true},
		"target, another commit":  {http.StatusOK, strings.Replace(change(`"pull_request","event_payload"`, `"pull_request_target","event_payload"`), sha, other, 1), true},
		"another commit":          {http.StatusOK, change(sha, other), false},
		"another action":          {http.StatusOK, change(`\"closed`, `\"reopened`), false},
		"another event":           {http.StatusOK, change(`"pull_request","event_payload"`, `"push","event_payload"`), false},
		"a branch":                {http.StatusOK, change(`"#1"`, `"main"`), false},
		"payload not valid":       {http.StatusOK, change(`"{\"action`, `"\"action`), false},
		"no run":                  {http.StatusOK, `{"workflow_runs":[]}`, false},
		"another run number":      {http.StatusOK, change(`"index_in_repo":15`, `"index_in_repo":16`), false},
		"the run is not readable": {http.StatusBadGateway, closingRun, false},
	} {
		var requests []string
		entries, err := closedCapture(t, test.code, test.run, strings.Replace(test.run, "{", `{"total_count":1,`, 1), &requests).Statuses(t.Context(), "example/widget", sha)
		if err != nil {
			t.Fatal(err)
		}
		results := map[string]string{"after-fail": skipped, "fail": skipped, "pass": skipped, "skip": skipped, "slow": skipped}
		summary := failure
		if test.ignored {
			results["fail"], results["pass"], results["slow"] = failure, success, success
		}
		var want []contract.Check
		for _, job := range []string{"after-fail", "fail", "pass", "skip", "slow"} {
			want = append(want, contract.Check{Name: "CI / " + job + " (pull_request)", Conclusion: results[job]})
		}
		want = append(want,
			contract.Check{Name: "Dup / lint (pull_request)", Conclusion: failure},
			contract.Check{Name: "Lint / lint (pull_request)", Conclusion: success})
		t.Run(name, func(t *testing.T) {
			expect(t, entries, summary, want...)
			// Only the run of the closing is read, and only once: the other
			// skipped entries have no finished result below.
			want := []string{"15"}
			if test.ignored {
				want = both
			}
			if !slices.Equal(requests, want) {
				t.Errorf("runs read: %v", requests)
			}
		})
	}
}

// A server that ignores the filters of the list changes no answer.
func TestClosingFiltersIgnored(t *testing.T) {
	run := func(index int, workflow, head, action string) string {
		return fmt.Sprintf(`{"id":%[1]d,"index_in_repo":%[1]d,"workflow_id":%[2]q,"commit_sha":%[3]q,"prettyref":"#1",`+
			`"trigger_event":"pull_request","event_payload":"{\"action\":\"%[4]s\",\"pull_request\":{\"head\":{\"sha\":\"%[3]s\"}}}"}`,
			index, workflow, head, action)
	}
	closing := run(2, "ci.yml", sha, "closed")
	others := run(4, "a.yml", sha, "opened") + "," + run(3, "ci.yml", strings.Repeat("b", 40), "opened")
	for list, want := range map[string]string{
		others + "," + closing: success,
		others:                 skipped, // The page ends above the closing run.
	} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.Contains(r.URL.Path, "/statuses/"):
				w.Header().Set("X-Total-Count", "2")
				io.WriteString(w, `[{"id":1,"context":"a","status":"success","description":"","target_url":"","creator":null},`+
					`{"id":2,"context":"a","status":"skipped","description":"","target_url":"/o/r/actions/runs/2/jobs/0","creator":null}]`)
			case r.URL.Query().Has("run_number"):
				io.WriteString(w, `{"workflow_runs":[`+closing+`]}`)
			default:
				io.WriteString(w, `{"total_count":3,"workflow_runs":[`+list+`]}`)
			}
		})
		got, err := c.Statuses(t.Context(), "o/r", sha)
		if err != nil || checks.Newest(got)["a"].Conclusion != want {
			t.Errorf("want %s: %+v %v", want, got, err)
		}
	}
}

// A skipped entry without a link, or a result below that is not finished, is the
// newest result without a request.
func TestSkippedNotIgnored(t *testing.T) {
	entry := func(id int, state, link, creator string) string {
		return fmt.Sprintf(`{"id":%d,"context":"a","status":"%s","description":"","target_url":"%s","creator":%s}`,
			id, state, link, creator)
	}
	const link = "/o/r/actions/runs/3/jobs/0"
	for name, list := range map[string][2]string{
		"another program":  {entry(1, "success", "", "null"), entry(2, "skipped", link, `{"id":3}`)},
		"other repository": {entry(1, "success", "", "null"), entry(2, "skipped", "/o/x/actions/runs/3/jobs/0", "null")},
		"pending below":    {entry(1, "pending", "", "null"), entry(2, "skipped", link, "null")},
		"unknown below":    {entry(1, "blocked", "", "null"), entry(2, "skipped", link, "null")},
		"skipped only":     {entry(1, "skipped", link, "null"), entry(2, "skipped", link, "null")},
	} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if !strings.Contains(r.URL.Path, "/statuses/") {
				t.Errorf("%s: request %s", name, r.URL)
			}
			w.Header().Set("X-Total-Count", "2")
			io.WriteString(w, "["+list[0]+","+list[1]+"]")
		})
		got, err := c.Statuses(t.Context(), "o/r", sha)
		if err != nil || len(got) != 2 {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}

// closingForge serves the entries of the names, states and run numbers, and a
// closing run for each number. code answers the read of a run or of the list.
func closingForge(t *testing.T, code map[string]int, entries ...[2]string) *Client {
	t.Helper()
	var rows []string
	for i, e := range entries {
		rows = append(rows, fmt.Sprintf(`{"id":%d,"context":"a","status":%q,"description":"","target_url":"/o/r/actions/runs/%s/jobs/0","creator":null}`,
			i+1, e[0], e[1]))
	}
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if strings.Contains(r.URL.Path, "/statuses/") {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(rows)))
			io.WriteString(w, "["+strings.Join(rows, ",")+"]")
			return
		}
		read := "run"
		if query.Has("workflow_id") {
			read = "list"
		}
		if code[read] != 0 {
			w.WriteHeader(code[read])
			return
		}
		number := cmp.Or(query.Get("run_number"), "2")
		fmt.Fprintf(w, `{"total_count":1,"workflow_runs":[{"id":%[1]s,"index_in_repo":%[1]s,"workflow_id":"ci.yml",`+
			`"commit_sha":%q,"prettyref":"#1","trigger_event":"pull_request","event_payload":"{\"action\":\"closed\"}"}]}`, number, sha)
	})
}

// A job that needs another one is blocked by the closing run before that run
// skips it. The pending entry does not hide the result below.
func TestClosingBlockedJob(t *testing.T) {
	for _, result := range []string{success, failure} {
		c := closingForge(t, nil, [2]string{result, "1"}, [2]string{"pending", "2"}, [2]string{"skipped", "2"})
		got, err := c.Statuses(t.Context(), "o/r", sha)
		if err != nil || len(got) != 1 || got[0].Conclusion != result {
			t.Errorf("%s: %+v %v", result, got, err)
		}
	}
}

// The result of a run that cannot be read counts, and says that it was not read,
// except for rate limits and permission errors, which Statuses returns.
func TestClosingNotRead(t *testing.T) {
	for name, test := range map[string]struct {
		code    map[string]int
		want    error
		wantErr bool
	}{
		"run":        {map[string]int{"run": http.StatusBadGateway}, forge.ErrUnavailable, false},
		"list":       {map[string]int{"list": http.StatusBadGateway}, forge.ErrUnavailable, false},
		"rate limit": {map[string]int{"run": http.StatusTooManyRequests}, forge.ErrRateLimited, true},
		"forbidden":  {map[string]int{"run": http.StatusForbidden}, forge.ErrNotPermitted, true},
		"no runs":    {map[string]int{"run": http.StatusNotFound}, nil, false},
	} {
		c := closingForge(t, test.code, [2]string{"success", "1"}, [2]string{"skipped", "2"})
		got, err := c.Statuses(t.Context(), "o/r", sha)
		if test.wantErr {
			check(t, err, test.want)
			if got != nil {
				t.Fatalf("%s: %+v", name, got)
			}
			continue
		}
		if err != nil || len(got) != 2 || got[1].Conclusion != skipped {
			t.Fatalf("%s: %+v %v", name, got, err)
		}
		check(t, got[1].Unread, test.want)
	}
}

// A rate limit or forbidden error while checking closing runs stops without
// reading further runs and returns the error from Statuses.
func TestClosingStopsAfterRateLimit(t *testing.T) {
	for _, tc := range []struct {
		code int
		want error
	}{
		{http.StatusTooManyRequests, forge.ErrRateLimited},
		{http.StatusForbidden, forge.ErrNotPermitted},
	} {
		var requested []string
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.URL.Path, "/statuses/") {
				w.Header().Set("X-Total-Count", "4")
				io.WriteString(w, `[{"id":1,"context":"a","status":"success","description":"","target_url":"","creator":null},`+
					`{"id":2,"context":"a","status":"skipped","description":"","target_url":"/o/r/actions/runs/2/jobs/0","creator":null},`+
					`{"id":3,"context":"b","status":"success","description":"","target_url":"","creator":null},`+
					`{"id":4,"context":"b","status":"skipped","description":"","target_url":"/o/r/actions/runs/3/jobs/0","creator":null}]`)
				return
			}
			requested = append(requested, r.URL.Query().Get("run_number"))
			w.WriteHeader(tc.code)
		})
		got, err := c.Statuses(t.Context(), "o/r", sha)
		check(t, err, tc.want)
		if got != nil || len(requested) != 1 {
			t.Errorf("HTTP %d: got %+v, requested runs %v", tc.code, got, requested)
		}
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
