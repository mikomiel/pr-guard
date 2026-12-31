package github

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

// commit returns the answers about one commit with these rows.
func commit(checkRuns, statuses, workflows []string) map[string][]answer {
	list := func(key string, rows []string) []answer {
		return one(fmt.Sprintf(`{"sha":"%s","total_count":%d,"%s":[%s]}`, head, len(rows), key, strings.Join(rows, ",")))
	}
	return map[string][]answer{
		suites: one(`{"total_count":3}`),
		jobs:   list("check_runs", checkRuns),
		status: list("statuses", statuses),
		runs:   list("workflow_runs", workflows),
	}
}

func job(id int, name, state, conclusion string, suite int) string {
	return fmt.Sprintf(`{"id":%d,"name":%q,"head_sha":"%s","status":%q,"conclusion":%q,"check_suite":{"id":%d}}`,
		id, name, head, state, conclusion, suite)
}

func commitState(id int, name, state string) string {
	return fmt.Sprintf(`{"id":%d,"context":%q,"state":%q}`, id, name, state)
}

// run is run id of workflow 1, in the check suite id, started in minute id.
func run(id int, state, conclusion string) string {
	return fmt.Sprintf(`{"id":%d,"name":"flow","head_sha":"%s","head_branch":"topic","event":"push","status":%q,"conclusion":%q,`+
		`"run_attempt":1,"run_started_at":"2026-01-01T00:%02d:00Z","workflow_id":1,"check_suite_id":%d,"head_repository":{"id":1}}`, id, head, state, conclusion, id, id)
}

func results(t *testing.T, client *Client) string {
	t.Helper()
	entries, err := client.Statuses(t.Context(), repo, head)
	if err != nil {
		t.Fatal(err)
	}
	var all []string
	for i, entry := range entries {
		if entry.ID != int64(i)+1 {
			t.Errorf("ID %d of entry %d", entry.ID, i)
		}
		all = append(all, entry.Name+"="+entry.Conclusion)
	}
	return strings.Join(all, " ")
}

// The reduced replies of one commit of a public repository.
func TestStatusesOfGitHub(t *testing.T) {
	client := serve(t, map[string][]answer{
		suites: one(`{"total_count":7}`),
		jobs:   one(file(t, "check-runs.json")),
		status: one(file(t, "status.json")),
		runs:   one(file(t, "runs.json")),
	})
	got := strings.Split(results(t, client), "=success ")
	want := []string{"Analyze (actions)", "Analyze (go)", "Analyze (python)", "CodeQL", "checks", "dependency-review",
		"fuzz", "macos", "public-content", "relay", "review=pending shared-scan / public-content", "vulnerabilities=success"}
	if !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}

func TestStatuses(t *testing.T) {
	for name, test := range map[string]struct {
		jobs, statuses, runs []string
		want                 string
	}{
		"a failed status beats a newer check run": {
			jobs: []string{job(900, "a", "completed", "success", 9)}, statuses: []string{commitState(1, "a", "error")}, want: "a=failure"},
		"a failed check run beats a status": {
			jobs: []string{job(1, "a", "completed", "failure", 9)}, statuses: []string{commitState(900, "a", "success")}, want: "a=failure"},
		"two workflows with one job name": {
			jobs: []string{job(1, "a", "completed", "failure", 9), job(2, "a", "completed", "success", 8)}, want: "a=failure"},
		"pending beats success": {
			jobs: []string{job(1, "a", "completed", "success", 9), job(2, "a", "queued", "", 8)}, want: "a=pending"},
		"canceled beats pending": {
			jobs: []string{job(1, "a", "completed", "cancelled", 9), job(2, "a", "queued", "", 8)}, want: "a=canceled"},
		"success beats skipped": {
			jobs: []string{job(1, "a", "completed", "success", 9), job(2, "a", "completed", "skipped", 8)}, want: "a=success"},
		"a new pending run hides an old success": {
			jobs: []string{job(1, "a", "completed", "success", 1)},
			runs: []string{run(1, "completed", "success"), run(2, "queued", "")}, want: "flow=pending"},
		"an old failure does not stay": {
			jobs: []string{job(1, "a", "completed", "failure", 1), job(2, "a", "completed", "success", 2)},
			runs: []string{run(1, "completed", "failure"), run(2, "completed", "success")}, want: "a=success"},
		"a run that is tried again is later": {
			jobs: []string{job(1, "a", "completed", "success", 2), job(2, "a", "completed", "failure", 1)},
			runs: []string{strings.Replace(run(1, "completed", "failure"), "00:01:00", "00:09:00", 1), run(2, "completed", "success")},
			want: "a=failure"},
		"a skipped run replaces nothing": {
			jobs: []string{job(1, "a", "completed", "failure", 1), job(2, "a", "completed", "skipped", 2)},
			runs: []string{run(1, "completed", "failure"), run(2, "completed", "skipped")}, want: "a=failure"},
		"a skipped run without jobs replaces nothing": {
			jobs: []string{job(1, "a", "completed", "failure", 1)},
			runs: []string{run(1, "completed", "failure"), run(2, "completed", "skipped")}, want: "a=failure"},
		"another event, workflow or branch replaces nothing": {
			jobs: []string{job(1, "a", "completed", "failure", 1)},
			runs: []string{run(1, "completed", "failure"),
				strings.Replace(run(2, "completed", "success"), `"push"`, `"pull_request"`, 1),
				strings.Replace(run(3, "completed", "success"), `"workflow_id":1`, `"workflow_id":2`, 1),
				strings.Replace(run(4, "completed", "success"), `"topic"`, `"other"`, 1)},
			want: "a=failure"},
		"a job that the later run skips keeps its failure": {
			jobs: []string{job(1, "a", "completed", "failure", 1), job(2, "a", "completed", "skipped", 2), job(3, "b", "completed", "success", 2)},
			runs: []string{run(1, "completed", "failure"), run(2, "completed", "success")}, want: "a=failure b=success"},
		"a job that the later run skips keeps its success": {
			jobs: []string{job(1, "a", "completed", "success", 1), job(2, "a", "completed", "skipped", 2)},
			runs: []string{run(1, "completed", "success"), run(2, "completed", "success")}, want: "a=success"},
		"the newest run of a job that was not skipped": {
			jobs: []string{job(1, "a", "completed", "failure", 1), job(2, "a", "completed", "success", 2), job(3, "a", "completed", "skipped", 3)},
			runs: []string{run(1, "completed", "failure"), run(2, "completed", "success"), run(3, "completed", "success")}, want: "a=success"},
		"another head repository replaces nothing": {
			jobs: []string{job(1, "a", "completed", "failure", 1), job(2, "a", "completed", "success", 2)},
			runs: []string{run(1, "completed", "failure"), strings.Replace(run(2, "completed", "success"), `{"id":1}`, `{"id":2}`, 1)},
			want: "a=failure"},
		"a deleted head repository replaces nothing": {
			jobs: []string{job(1, "a", "completed", "failure", 1), job(2, "a", "completed", "success", 2)},
			runs: []string{strings.Replace(run(1, "completed", "failure"), `{"id":1}`, "null", 1),
				strings.Replace(run(2, "completed", "success"), `{"id":1}`, "null", 1)},
			want: "a=failure"},
		"an attempt that runs": {
			jobs: []string{job(1, "a", "completed", "success", 1), job(2, "b", "completed", "failure", 1)},
			runs: []string{strings.Replace(run(1, "in_progress", ""), `"run_attempt":1`, `"run_attempt":2`, 1)},
			want: "a=pending b=pending"},
		"a first attempt that runs": {
			jobs: []string{job(1, "a", "completed", "success", 1)},
			runs: []string{run(1, "in_progress", "")}, want: "a=success flow=pending"},
		"a failed run that no job shows": {
			jobs: []string{job(1, "a", "completed", "success", 1)},
			runs: []string{run(1, "completed", "startup_failure")}, want: "a=success flow=failure"},
		"a run never adds a success": {
			runs: []string{run(1, "completed", "success"), strings.Replace(run(2, "completed", "skipped"), `"push"`, `"pull_request"`, 1)}},
		"a manual run does not count": {
			jobs: []string{job(1, "a", "completed", "success", 1)},
			runs: []string{strings.Replace(run(1, "completed", "success"), `"push"`, `"workflow_dispatch"`, 1)}},
		"a manual success does not hide a queued run": {
			jobs: []string{job(1, "a", "completed", "success", 1)},
			runs: []string{strings.Replace(run(1, "completed", "success"), `"push"`, `"workflow_dispatch"`, 1),
				strings.Replace(run(2, "queued", ""), `"push"`, `"pull_request"`, 1)},
			want: "flow=pending"},
		"a failed scheduled run without a job does not count": {
			runs: []string{strings.Replace(run(1, "completed", "failure"), `"push"`, `"schedule"`, 1)}},
		"a run that GitHub sets up counts": {
			jobs: []string{job(1, "a", "completed", "success", 1)},
			runs: []string{strings.Replace(run(1, "completed", "success"), `"push"`, `"dynamic"`, 1)}, want: "a=success"},
	} {
		if got := results(t, serve(t, commit(test.jobs, test.statuses, test.runs))); got != test.want {
			t.Errorf("%s: %q, want %q", name, got, test.want)
		}
	}
}

// Only a check run or a workflow run says that it has not started.
func TestQueued(t *testing.T) {
	queued, going := job(1, "a", "queued", "", 9), job(2, "a", "in_progress", "", 8)
	for name, test := range map[string]struct {
		jobs, statuses, runs []string
		want                 bool
	}{
		"queued":             {jobs: []string{queued}, want: true},
		"requested":          {jobs: []string{job(1, "a", "requested", "", 9)}, want: true},
		"pending":            {jobs: []string{job(1, "a", "pending", "", 9)}, want: true},
		"in progress":        {jobs: []string{going}},
		"one of two runs":    {jobs: []string{queued, going}},
		"in the other order": {jobs: []string{job(1, "a", "in_progress", "", 9), job(2, "a", "queued", "", 8)}},
		"a commit status":    {statuses: []string{commitState(1, "a", "pending")}},
		"both":               {jobs: []string{queued}, statuses: []string{commitState(1, "a", "pending")}},
		"a queued run":       {runs: []string{run(1, "queued", "")}, want: true},
		"failed and queued":  {jobs: []string{job(1, "a", "completed", "failure", 9), job(2, "a", "queued", "", 8)}},
	} {
		entries, err := serve(t, commit(test.jobs, test.statuses, test.runs)).Statuses(t.Context(), repo, head)
		if err != nil || len(entries) != 1 || entries[0].Queued != test.want {
			t.Errorf("%s: %+v %v", name, entries, err)
		}
	}
}

// A state without a rule, or one that waits for a person, is not known.
func TestConclude(t *testing.T) {
	for in, want := range map[[2]string]string{
		{"queued", ""}: "pending", {"in_progress", ""}: "pending", {"waiting", ""}: "pending?",
		{"requested", ""}: "pending", {"pending", ""}: "pending", {"later", "success"}: "failure?", {"", ""}: "failure?",
		{"completed", "success"}: "success", {"completed", "failure"}: "failure", {"completed", "timed_out"}: "failure",
		{"completed", "startup_failure"}: "failure", {"completed", "neutral"}: "skipped", {"completed", "skipped"}: "skipped",
		{"completed", "cancelled"}: "canceled", {"completed", "stale"}: "canceled", {"completed", "action_required"}: "pending?",
		{"completed", ""}: "failure?", {"completed", "later"}: "failure?",
	} {
		if got := marked(conclude(in[0], in[1])); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
	for in, want := range map[string]string{"success": "success", "pending": "pending", "failure": "failure",
		"error": "failure", "expected": "failure?", "": "failure?"} {
		if got := marked(concludeState(in)); got != want {
			t.Errorf("%q: %s", in, got)
		}
	}
}

func marked(conclusion string, known bool) string {
	if !known {
		return conclusion + "?"
	}
	return conclusion
}

// The next step needs more than the conclusion: what is not known, and what
// still runs behind a worse result of the same name.
func TestStatusFacts(t *testing.T) {
	const act = "action_required"
	for name, test := range map[string]struct {
		jobs, statuses []string
		want           forge.Status
	}{
		"a person must act": {jobs: []string{job(1, "a", "completed", act, 9)},
			want: forge.Status{Conclusion: "pending", Unknown: true}},
		"and one runs": {jobs: []string{job(1, "a", "completed", act, 9), job(2, "a", "queued", "", 8)},
			want: forge.Status{Conclusion: "pending", Queued: true}},
		"in the other order": {jobs: []string{job(1, "a", "queued", "", 9), job(2, "a", "completed", act, 8)},
			want: forge.Status{Conclusion: "pending", Queued: true}},
		"a known failure counts": {jobs: []string{job(1, "a", "completed", "later", 9), job(2, "a", "completed", "failure", 8)},
			want: forge.Status{Conclusion: "failure"}},
		"an unknown status": {statuses: []string{commitState(1, "a", "expected")},
			want: forge.Status{Conclusion: "failure", Unknown: true}},
		"canceled, one runs": {jobs: []string{job(1, "a", "completed", "cancelled", 9)}, statuses: []string{commitState(1, "a", "pending")},
			want: forge.Status{Conclusion: "canceled", Running: true}},
		"unknown, one runs": {jobs: []string{job(1, "a", "queued", "", 9)}, statuses: []string{commitState(1, "a", "expected")},
			want: forge.Status{Conclusion: "failure", Unknown: true, Running: true}},
	} {
		entries, err := serve(t, commit(test.jobs, test.statuses, nil)).Statuses(t.Context(), repo, head)
		test.want.ID, test.want.Name = 1, "a"
		if err != nil || len(entries) != 1 || entries[0] != test.want {
			t.Errorf("%s: %+v, %v", name, entries, err)
		}
	}
}

// A run that waits for the approval of a deployment does not run, on a later
// attempt either. An unfinished job keeps its own state.
func TestStatusWaitingRun(t *testing.T) {
	waits := func(link string) forge.Status {
		return forge.Status{ID: 1, Name: "a", Conclusion: "pending", Link: link, Unknown: true}
	}
	for name, test := range map[string]struct {
		job, attempt, conclusion string
		want                     forge.Status
	}{
		"first attempt":       {"waiting", "1", "", waits("actions/runs/1/attempts/1/jobs/1")},
		"tried again":         {"waiting", "2", "", waits("actions/runs/1/attempts/2/jobs/1")},
		"an old job":          {"completed", "2", "success", waits("")},
		"a job that runs yet": {"in_progress", "2", "", forge.Status{ID: 1, Name: "a", Conclusion: "pending", Link: "actions/runs/1/attempts/2/jobs/1"}},
	} {
		later := strings.Replace(run(1, "waiting", ""), `"run_attempt":1`, `"run_attempt":`+test.attempt, 1)
		entries, err := serve(t, commit([]string{job(1, "a", test.job, test.conclusion, 1)}, nil, []string{later})).Statuses(t.Context(), repo, head)
		if err != nil || len(entries) != 1 || entries[0] != test.want {
			t.Errorf("%s: %+v, %v", name, entries, err)
		}
	}
}

// page is the answer to the request for page n of a list with this total.
func page(n, total int, ids ...int) answer {
	var rows []string
	for _, id := range ids {
		rows = append(rows, job(id, fmt.Sprint("job ", id), "completed", "success", 9))
	}
	return answer{page: fmt.Sprint(n), body: fmt.Sprintf(`{"total_count":%d,"check_runs":[%s]}`, total, strings.Join(rows, ","))}
}

func TestPages(t *testing.T) {
	const both = "job 1=success job 2=success"
	for name, pages := range map[string][]answer{
		"another total":     {page(1, 3, 9), page(2, 2, 8), page(1, 2, 2, 1)},
		"a row twice":       {page(1, 2, 9), page(2, 2, 9), page(1, 2, 2, 1)},
		"an early end":      {page(1, 2, 2), page(2, 2), page(1, 2, 2, 1)},
		"more than a total": {page(1, 1, 2, 1), page(1, 2, 2, 1)},
	} {
		answers := commit(nil, nil, nil)
		answers[jobs] = pages
		if got := results(t, serve(t, answers)); got != both {
			t.Errorf("%s: %q", name, got)
		}
	}
	answers := commit(nil, nil, nil)
	answers[jobs] = []answer{page(1, 2)}
	if _, err := serve(t, answers).Statuses(t.Context(), repo, head); !errors.Is(err, forge.ErrUnavailable) {
		t.Errorf("a list that keeps changing: %v", err)
	}
}

func TestStatusesArguments(t *testing.T) {
	client := serve(t, nil)
	for _, bad := range [][2]string{{"owner", head}, {"owner/..", head}, {"o.o/name", head}, {repo, "main"}} {
		if _, err := client.Statuses(t.Context(), bad[0], bad[1]); err == nil || errors.Is(err, forge.ErrNotFound) {
			t.Errorf("%q was sent: %v", bad, err)
		}
	}
}

// Every list is read whole, or the answer is an error: never a shorter list.
func TestStatusesErrors(t *testing.T) {
	good := func() map[string][]answer {
		return commit([]string{job(1, "a", "completed", "success", 1)}, []string{commitState(1, "b", "success")},
			[]string{run(1, "completed", "success")})
	}
	for _, path := range []string{suites, jobs, status, runs} {
		answers := good()
		// A token that cannot read one of the lists.
		answers[path] = []answer{{code: 403}}
		if entries, err := serve(t, answers).Statuses(t.Context(), repo, head); !errors.Is(err, forge.ErrNotPermitted) || entries != nil {
			t.Errorf("%s: %v, %v", path, entries, err)
		}
	}
	change := func(path, old, new string) map[string][]answer {
		answers := good()
		body := strings.Replace(answers[path][0].body, old, new, 1)
		if body == answers[path][0].body {
			t.Fatalf("%s has no %s", path, old)
		}
		answers[path] = one(body)
		return answers
	}
	const other = "fedcba9876543210fedcba9876543210fedcba98"
	for name, answers := range map[string]map[string][]answer{
		"no suite total":        change(suites, "total_count", "other"),
		"too many suites":       change(suites, "3", "1000"),
		"no total":              change(jobs, "total_count", "other"),
		"negative total":        change(jobs, `"total_count":1`, `"total_count":-1`),
		"too many rows":         change(jobs, `"total_count":1`, `"total_count":10001`),
		"no list":               change(jobs, "check_runs", "other"),
		"a null list":           change(status, `[{"id":1,"context":"b","state":"success"}]`, "null"),
		"a check run of no ID":  change(jobs, `"id":1,`, ""),
		"a check run unnamed":   change(jobs, `"name":"a",`, ""),
		"a check run elsewhere": change(jobs, `"head_sha":"`+head, `"head_sha":"`+other),
		"statuses elsewhere":    change(status, head, other),
		"a status unnamed":      change(status, `"context":"b",`, ""),
		"a run elsewhere":       change(runs, `"head_sha":"`+head, `"head_sha":"`+other),
		"a run of no workflow":  change(runs, `"workflow_id":1`, `"workflow_id":0`),
		"a run of no suite":     change(runs, `"check_suite_id":1`, `"check_suite_id":0`),
		"a run of no attempt":   change(runs, `"run_attempt":1`, `"run_attempt":0`),
		"a run of no start":     change(runs, "run_started_at", "other"),
	} {
		if entries, err := serve(t, answers).Statuses(t.Context(), repo, head); !errors.Is(err, forge.ErrInvalid) || entries != nil {
			t.Errorf("%s: %v, %v", name, entries, err)
		} else if errors.Is(err, forge.ErrTooLarge) != (name == "too many rows") {
			t.Errorf("%s: too large: %v", name, err)
		}
	}
}
