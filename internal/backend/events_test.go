//go:build unix

package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/secret"
)

// fakeRun is a run of one commit. Its jobs have one letter as their name.
type fakeRun struct {
	commit, ref string
	// action is that of the event of the run.
	action string
	jobs   []*fakeAttempt
}

type fakeAttempt struct {
	name, status string
	attempt      int
}

// fakeEntry is one status that a job of a run wrote. Its ID is its position,
// from 1.
type fakeEntry struct {
	run, job int
	state    string
}

func (f *waitForge) addRun(number int, names ...string) {
	run := &fakeRun{commit: f.head, ref: "#7"}
	for _, name := range names {
		run.jobs = append(run.jobs, &fakeAttempt{name: name, status: "waiting"})
	}
	if f.runs == nil {
		f.runs, f.entries = map[int]*fakeRun{}, map[string][]fakeEntry{}
	}
	f.runs[number] = run
}

// start begins the next attempt of a job.
func (f *waitForge) start(number, job int) {
	run := f.runs[number]
	run.jobs[job].attempt++
	run.jobs[job].status = "running"
	f.entries[run.commit] = append(f.entries[run.commit], fakeEntry{number, job, "pending"})
}

func (f *waitForge) end(number, job int, state string) {
	run := f.runs[number]
	run.jobs[job].status = state
	f.entries[run.commit] = append(f.entries[run.commit], fakeEntry{number, job, state})
}

func (f *waitForge) rows(entries []fakeEntry) []map[string]any {
	var rows []map[string]any
	for i, e := range entries {
		rows = append(rows, map[string]any{"id": i + 1, "context": "CI / " + f.runs[e.run].jobs[e.job].name + " (pull_request)",
			"status": e.state, "description": "", "creator": nil,
			"target_url": fmt.Sprintf("/owner/name/actions/runs/%d/jobs/%d", e.run, e.job)})
	}
	return rows
}

// listRuns answers the runs that match every filter, the newest first.
func (f *waitForge) listRuns(w http.ResponseWriter, query url.Values) {
	rows := []map[string]any{}
	for _, number := range slices.Backward(slices.Sorted(maps.Keys(f.runs))) {
		run := f.runs[number]
		row := map[string]any{"id": 40 + number, "index_in_repo": number, "workflow_id": "ci.yml", "commit_sha": run.commit,
			"prettyref": run.ref, "trigger_event": "pull_request",
			"event_payload": fmt.Sprintf(`{"action":%q,"pull_request":{"head":{"sha":%q}}}`, run.action, run.commit)}
		matches := true
		for filter, value := range map[string]string{"run_number": strconv.Itoa(number), "workflow_id": "ci.yml",
			"head_sha": run.commit, "ref": "refs/pull/" + strings.TrimPrefix(run.ref, "#") + "/head"} {
			matches = matches && (!query.Has(filter) || query.Get(filter) == value)
		}
		if matches {
			rows = append(rows, row)
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"total_count": len(rows), "workflow_runs": rows})
}

// serveRuns answers the lists of runs and the jobs of one. The ID of a run is its
// number and 40.
func (f *waitForge) serveRuns(w http.ResponseWriter, r *http.Request, path string) {
	if path == "actions/runs" {
		f.listRuns(w, r.URL.Query())
		return
	}
	var id int
	if _, err := fmt.Sscanf(path, "actions/runs/%d/jobs", &id); err != nil || f.runs[id-40] == nil {
		w.WriteHeader(http.StatusTeapot)
		return
	}
	var jobs []map[string]any
	for i, job := range f.runs[id-40].jobs {
		jobs = append(jobs, map[string]any{"id": id*10 + i, "run_id": id, "attempt": max(job.attempt, 1),
			"name": job.name, "task_id": 1, "status": job.status})
	}
	json.NewEncoder(w).Encode(jobs)
}

// next waits once after the cursor.
func next(t *testing.T, cfg *config.Config, after int64, timeoutMS int) (contract.Event, string) {
	t.Helper()
	out := waited(t, cfg, fmt.Sprintf(`"after":%d,"timeout_ms":%d`, after, timeoutMS))
	var res struct {
		Data contract.Event `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal(out)
	}
	return res.Data, out
}

// wantEvent waits once and expects the attempt of a run.
func wantEvent(t *testing.T, cfg *config.Config, after int64, run, attempt int64) int64 {
	t.Helper()
	got, out := next(t, cfg, after, 10000)
	if got.Event != contract.EventCompleted || got.RunID != run || got.Attempt != attempt || got.Cursor <= after {
		t.Fatalf("after %d: got %s, want run %d attempt %d", after, out, run, attempt)
	}
	return got.Cursor
}

func wantTimeout(t *testing.T, cfg *config.Config, after int64) {
	t.Helper()
	if got, out := next(t, cfg, after, 10); got.Event != contract.EventTimeout || got.Cursor != after {
		t.Fatalf("after %d: got %s, want a timeout", after, out)
	}
}

// Two runs end out of order, a job is run again and the head changes. Each wait
// is a new process with only the cursor.
func TestWaitForCompletions(t *testing.T) {
	shortPolls(t, time.Millisecond)
	f, cfg := newWaitForge(t, nil)
	change := func(edit func()) {
		f.Lock()
		defer f.Unlock()
		edit()
	}
	change(func() {
		f.addRun(1, "a", "b")
		f.addRun(2, "c")
		f.start(1, 0)
		f.start(1, 1)
		f.start(2, 0)
	})
	wantTimeout(t, cfg, 0)

	change(func() { f.end(2, 0, "success") }) // The later run ends first.
	c := wantEvent(t, cfg, 0, 42, 1)
	change(func() { f.end(1, 0, "failure") })
	a := wantEvent(t, cfg, c, 41, 1) // It ended late.
	if again := wantEvent(t, cfg, c, 41, 1); again != a || wantEvent(t, cfg, 0, 42, 1) != c {
		t.Errorf("a repeated wait gives another cursor")
	}
	wantTimeout(t, cfg, a)

	// A rerun on the same commit: the old attempt is not current any more.
	change(func() { f.start(1, 0) })
	if got := wantEvent(t, cfg, 0, 42, 1); got != c {
		t.Error(got)
	}
	wantTimeout(t, cfg, c)
	change(func() { f.end(1, 0, "success") })
	second := wantEvent(t, cfg, a, 41, 2)

	// The job runs again, and its entry is not written yet.
	change(func() { f.runs[1].jobs[0].status, f.runs[1].jobs[0].attempt = "running", 3 })
	wantTimeout(t, cfg, c)

	change(func() {
		f.head = nextHead
		f.addRun(3, "a")
		f.start(3, 0)
		f.end(3, 0, "cancelled")
		f.entries[nextHead][1].state = "failure" // Forgejo writes it like this.
		f.runs[3].jobs[0].status = "failure"
	})
	if _, out := next(t, cfg, second, 10000); out != badCursor {
		t.Errorf("a cursor of the old head: %s", out)
	}
	third := wantEvent(t, cfg, 0, 43, 1)
	wantTimeout(t, cfg, third)
	for _, foreign := range []int64{1, third + 1<<entryBits, cursorMark("owner/name", 8, nextHead) + 1,
		cursorMark("owner/other", 7, nextHead) + 1, 1<<53 - 1} {
		if _, out := next(t, cfg, foreign, 10); out != badCursor {
			t.Errorf("%d: %s", foreign, out)
		}
	}
	if cursorMark("Owner/Name", 7, nextHead) != cursorMark("owner/name", 7, nextHead) {
		t.Error("the case of a repository name changes the cursor")
	}
}

// Until the closing run is read, its skipped result is no event and does not
// end a wait until settled: the result below can take its place.
func TestWaitClosingNotRead(t *testing.T) {
	shortPolls(t, time.Millisecond)
	const name = "CI / a (pull_request)"
	closed := func(t *testing.T, code int) (*waitForge, *config.Config) {
		f, _ := newWaitForge(t, nil)
		f.addRun(1, "a")
		f.start(1, 0)
		f.end(1, 0, "success")
		f.addRun(2, "a")
		f.runs[2].action = "closed"
		f.end(2, 0, "skipped")
		var failed atomic.Bool // Only the first read of a run fails.
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("run_number") && !failed.Swap(true) {
				w.WriteHeader(code)
				return
			}
			f.serve(w, r)
		}))
		t.Cleanup(server.Close)
		cfg, _ := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"`+name+`"`, 1))
		return f, cfg
	}
	f, cfg := closed(t, http.StatusBadGateway)
	wantEvent(t, cfg, 0, 41, 1)
	if f.n != 2 {
		t.Errorf("%d reads of the pull request", f.n)
	}
	f, cfg = closed(t, http.StatusBadGateway)
	if got := waited(t, cfg, settle); got != eventReply(head, "settled", 0) || f.n != 2 {
		t.Errorf("%s after %d reads", got, f.n)
	}
	_, cfg = closed(t, http.StatusTooManyRequests)
	if got := waited(t, cfg, settle); got != refused {
		t.Error(got)
	}
	// A single read has no step then, and the next one has.
	_, cfg = closed(t, http.StatusBadGateway)
	if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); !strings.Contains(got, `"outcome":"ok"`) || strings.Contains(got, `"next_step"`) {
		t.Error(got)
	}
	if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); !strings.Contains(got, `"next_step":"ask_maintainer"`) {
		t.Error(got)
	}
}

// No step ends a wait while the closing run of a required check is not read, also
// a step that another fact already decides.
func TestWaitClosingNotReadSteps(t *testing.T) {
	shortPolls(t, time.Millisecond)
	for step, change := range map[string]func(*waitForge){
		contract.NextFixChecks: func(f *waitForge) { f.end(1, 1, "failure") },
		contract.NextAddressReview: func(f *waitForge) {
			f.reviews = []map[string]any{{"id": 1, "state": "REQUEST_CHANGES", "commit_id": head, "dismissed": false,
				"body": "", "comments_count": 0, "user": map[string]any{"id": 3}}}
		},
	} {
		f, cfg := newWaitForge(t, nil)
		cfg.Repositories[0].RequiredChecks = []string{"CI / a (pull_request)", "CI / b (pull_request)"}
		f.addRun(1, "a", "b")
		f.end(1, 0, "success")
		f.end(1, 1, "success")
		f.addRun(2, "a")
		f.runs[2].action = "closed"
		f.end(2, 0, "skipped")
		change(f)
		f.code["actions/runs"] = http.StatusBadGateway
		// The unread run can hide a failure, which comes before the review.
		stays := step == contract.NextFixChecks
		if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); !strings.Contains(got, `"outcome":"ok"`) ||
			strings.Contains(got, `"next_step":"`+step+`"`) != stays || strings.Contains(got, `"next_step"`) != stays {
			t.Errorf("%s: %s", step, got)
		}
		if got := waited(t, cfg, shortly); got != eventReply(head, "timeout", 0) {
			t.Errorf("%s, not read: %s", step, got)
		}
		f.code = nil
		if got := waited(t, cfg, settle); got != eventReply(head, "settled", 0) {
			t.Errorf("%s, read: %s", step, got)
		}
	}
}

// A head that moves during a wait ends a wait with a cursor, and a wait without
// one goes on.
func TestWaitHeadMoves(t *testing.T) {
	shortPolls(t, time.Millisecond)
	moved := false
	f, cfg := newWaitForge(t, func(f *waitForge, n int) {
		if n == 3 && !moved {
			moved = true
			f.head = nextHead
			f.addRun(2, "a")
			f.start(2, 0)
			f.end(2, 0, "success")
		}
	})
	f.addRun(1, "a")
	f.start(1, 0)
	f.end(1, 0, "success")
	first := wantEvent(t, cfg, 0, 41, 1)
	f.Lock()
	f.n = 0
	f.Unlock()
	if _, out := next(t, cfg, first, 10000); out != badCursor {
		t.Errorf("with a cursor: %s", out)
	}
	f.Lock()
	f.n, moved, f.head = 0, false, head
	f.entries[head] = f.entries[head][:1] // It runs again.
	f.entries[nextHead] = nil
	f.runs[1].jobs[0].status = "running"
	f.Unlock()
	wantEvent(t, cfg, 0, 42, 1)
}

func TestWaitResultsNotRead(t *testing.T) {
	shortPolls(t, time.Millisecond)
	twoEnded := func(next func(*waitForge, int)) (*waitForge, *config.Config) {
		f, cfg := newWaitForge(t, next)
		for run := 1; run <= 2; run++ {
			f.addRun(run, []string{"a", "b"}[run-1])
			f.start(run, 0)
			f.end(run, 0, "success")
		}
		return f, cfg
	}

	// The later result is not given before the earlier one can be read.
	for _, failed := range []struct {
		suffix string
		code   int
	}{
		{"actions/runs/41/jobs", http.StatusBadGateway},
		// The run was just listed, so this does not say that it has no job.
		{"actions/runs/41/jobs", http.StatusNotFound},
		{"statuses/" + head, http.StatusBadGateway},
	} {
		suffix, code := failed.suffix, failed.code
		f, cfg := twoEnded(answers(suffix, code))
		if _, out := next(t, cfg, 0, 20); out != refused {
			t.Errorf("%s: %s", suffix, out)
		}
		f.next = func(f *waitForge, n int) {
			f.code = map[string]int{}
			if n%3 != 0 {
				f.code[suffix] = code
			}
		}
		wantEvent(t, cfg, 0, 41, 1)
	}

	// A run of another pull request, and an entry of another program, give no
	// event and hold up none.
	f, cfg := twoEnded(nil)
	f.runs[1].ref = "#8"
	wantEvent(t, cfg, 0, 42, 1)
}

// A wait reads runs only up to the one of its event, and none after a rate limit.
func TestWaitRunRequests(t *testing.T) {
	shortPolls(t, time.Millisecond)
	f, cfg := newWaitForge(t, nil)
	for run := 1; run <= 3; run++ {
		f.addRun(run, []string{"a", "b", "c"}[run-1])
		f.start(run, 0)
		f.end(run, 0, "success")
	}
	reads := func(want int) {
		t.Helper()
		f.Lock()
		defer f.Unlock()
		if f.runReads != want {
			t.Errorf("%d reads of runs, want %d", f.runReads, want)
		}
		f.runReads = 0
		f.code = map[string]int{"actions/runs": http.StatusTooManyRequests}
	}
	wantEvent(t, cfg, 0, 41, 1)
	reads(2) // The list and the jobs of one run.
	if _, out := next(t, cfg, 0, 10000); out != refused {
		t.Error(out)
	}
	reads(1)
}

// statusReader is a Reader that cannot say which job wrote an entry, as the one
// of GitHub.
type statusReader struct{ forge.Reader }

func TestWaitWithoutJobs(t *testing.T) {
	for _, test := range []struct {
		args waitArguments
		want contract.Response
	}{
		{waitArguments{PullRequest: 7}, unavailable},
		{waitArguments{PullRequest: 7, After: 1, Until: contract.UntilSettled}, unknownCursor},
	} {
		got := await(t.Context(), &config.Config{Forge: &config.Forge{}}, statusReader{}, config.Repository{}, secret.Token{}, test.args, time.Now())
		if got != test.want {
			t.Errorf("%+v: %+v", test.args, got)
		}
	}
	if !strings.Contains(badCursor, string(unknownCursor.Reason)) {
		t.Error(badCursor)
	}
}

// A later run replaces the result of an earlier one of the same name, which is
// then not reported, although it has the lower ID.
func TestWaitReplacedResult(t *testing.T) {
	f, cfg := newWaitForge(t, nil)
	for run, state := range map[int]string{1: "failure", 2: "success"} {
		f.addRun(run, "a")
		f.runs[run].jobs[0].attempt, f.runs[run].jobs[0].status = 1, state
	}
	f.entries[head] = []fakeEntry{{1, 0, "failure"}, {2, 0, "success"}}
	wantEvent(t, cfg, 0, 42, 1)
}

func readCIStatus(t *testing.T, cfg *config.Config) []contract.Check {
	t.Helper()
	var res struct {
		Outcome string             `json:"outcome"`
		Data    contract.CheckList `json:"data"`
	}
	out := ask(t, cfg, "ci_status", `{"pull_request":7}`)
	if err := json.Unmarshal([]byte(out), &res); err != nil || res.Outcome != string(contract.OK) {
		t.Fatal(out)
	}
	return res.Data.Checks
}

func TestWaitShownNameCollision(t *testing.T) {
	shortPolls(t, time.Millisecond)
	t.Run("colliding statuses skip to unique check", func(t *testing.T) {
		f, cfg := newWaitForge(t, nil)
		f.addRun(1, "a?")
		f.start(1, 0)
		f.end(1, 0, "failure")
		f.addRun(2, "a\u200B")
		f.start(2, 0)
		f.end(2, 0, "success")
		wantTimeout(t, cfg, 0)

		f.addRun(3, "b")
		f.start(3, 0)
		f.end(3, 0, "success")
		wantEvent(t, cfg, 0, 43, 1)

		var sawA, sawB int
		for _, c := range readCIStatus(t, cfg) {
			switch c.Name {
			case "CI / a? (pull_request)":
				sawA++
				if c.RunID != 0 || c.Attempt != 0 {
					t.Errorf("colliding check got run/attempt: %+v", c)
				}
			case "CI / b (pull_request)":
				sawB++
				if c.RunID != 43 || c.Attempt != 1 {
					t.Errorf("unique check lost run/attempt: %+v", c)
				}
			}
		}
		if sawA != 2 || sawB != 1 {
			t.Errorf("sawA=%d sawB=%d", sawA, sawB)
		}
	})

	t.Run("missing required check colliding with shown name", func(t *testing.T) {
		f, cfg := newWaitForge(t, nil)
		cfg.Repositories[0].RequiredChecks = []string{"CI / a? (pull_request)"}
		f.addRun(1, "a\u200B")
		f.start(1, 0)
		f.end(1, 0, "success")

		wantTimeout(t, cfg, 0)
		got := readCIStatus(t, cfg)
		if len(got) != 2 {
			t.Fatalf("expected 2 colliding checks, got %+v", got)
		}
		for _, c := range got {
			if c.Name != "CI / a? (pull_request)" || c.RunID != 0 || c.Attempt != 0 {
				t.Errorf("colliding required check got run/attempt: %+v", c)
			}
		}
	})
}

type mixedJobReader struct {
	forge.Reader
	calls atomic.Int32
}

func (m *mixedJobReader) Pull(context.Context, string, int64) (forge.Pull, error) {
	return forge.Pull{Number: 7, State: contract.StateOpen, Head: head, Base: "main", Conflict: forge.ConflictNone, Changed: time.Now().Add(-time.Minute)}, nil
}

func (m *mixedJobReader) Reviews(context.Context, string, int64) ([]forge.Review, error) {
	return nil, nil
}

func (m *mixedJobReader) Statuses(context.Context, string, string) ([]forge.Status, error) {
	m.calls.Add(1)
	return []forge.Status{
		{ID: 1, Name: "a", Conclusion: contract.ConclusionPending},
		{ID: 2, Name: "b", Conclusion: contract.ConclusionPending},
	}, nil
}

func (m *mixedJobReader) Jobs(context.Context, string, int64, string) func(forge.Status) (forge.Job, bool, error) {
	return func(s forge.Status) (forge.Job, bool, error) {
		if s.ID == 1 {
			return forge.Job{}, false, forge.ErrUnavailable
		}
		return forge.Job{}, false, forge.ErrTooLarge
	}
}

func (m *mixedJobReader) Log(context.Context, string, forge.Job, int) (string, error) {
	return "", nil
}

func TestWaitMixedLateJobErrors(t *testing.T) {
	shortPolls(t, time.Millisecond)
	r := &mixedJobReader{}
	repo := config.Repository{Repository: "owner/name", RequiredChecks: []string{"a", "b"}, StartLimit: time.Second}
	got := await(t.Context(), &config.Config{Forge: &config.Forge{}}, r, repo, secret.Token{}, waitArguments{PullRequest: 7, Until: contract.UntilSettled, TimeoutMS: 10000}, time.Now().Add(10*time.Second))
	if got != unavailable || r.calls.Load() != 1 {
		t.Fatalf("got %+v after %d calls, want unavailable after 1", got, r.calls.Load())
	}
}
