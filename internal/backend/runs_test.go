//go:build unix

package backend

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/checks"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

// fakeJob is one job of the one run of a fake, and the entry that it wrote.
type fakeJob struct {
	name, entry, status string // entry is the state of the commit status
	log                 string
	logCode             int
	ran                 bool
}

// runForge is a Forgejo with one run of the pull request. It records the logs
// that are read. runCode is the answer of the run list; 0 is no answer.
func runForge(t *testing.T, runCode int, required []string, jobs ...fakeJob) (*config.Config, *[]string) {
	t.Helper()
	read := new([]string)
	var statuses, list []map[string]any
	for i, job := range jobs {
		statuses = append(statuses, map[string]any{"id": i + 1, "context": "CI / " + job.name + " (pull_request)",
			"status": job.entry, "description": "", "creator": nil,
			"target_url": "/owner/name/actions/runs/3/jobs/" + strconv.Itoa(i)})
		task := 0
		if job.ran {
			task = i + 1
		}
		list = append(list, map[string]any{"id": i + 1, "run_id": 41, "attempt": 2, "name": job.name,
			"task_id": task, "status": job.status})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/owner/name/")
		switch {
		case path == "pulls/7":
			io.WriteString(w, pull)
		case path == "statuses/"+head:
			w.Header().Set("X-Total-Count", strconv.Itoa(len(statuses)))
			json.NewEncoder(w).Encode(statuses)
		case path == "actions/runs" && runCode == 0:
			<-r.Context().Done()
		case path == "actions/runs":
			w.WriteHeader(runCode)
			fmt.Fprintf(w, `{"workflow_runs":[{"id":41,"index_in_repo":3,"commit_sha":%q,"prettyref":"#7"}]}`, head)
		case path == "actions/runs/41/jobs":
			json.NewEncoder(w).Encode(list)
		default:
			var id int
			if _, err := fmt.Sscanf(path, "actions/jobs/%d/logs", &id); err != nil || id < 1 || id > len(jobs) {
				w.WriteHeader(http.StatusTeapot)
				return
			}
			*read = append(*read, jobs[id-1].name)
			if code := jobs[id-1].logCode; code != 0 {
				w.WriteHeader(code)
			}
			io.WriteString(w, jobs[id-1].log)
		}
	}))
	t.Cleanup(server.Close)
	names := []string{}
	if required == nil { // The file needs one name.
		required = []string{"absent"}
	}
	for _, name := range required {
		names = append(names, strconv.Quote("CI / "+name+" (pull_request)"))
	}
	cfg, _ := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, strings.Join(names, ","), 1))
	return cfg, read
}

// checksOf returns the checks by the name of their job.
func checksOf(t *testing.T, cfg *config.Config) map[string]contract.Check {
	t.Helper()
	return checksOfCtx(t, t.Context(), cfg)
}

func checksOfCtx(t *testing.T, ctx context.Context, cfg *config.Config) map[string]contract.Check {
	t.Helper()
	var res struct {
		Outcome string             `json:"outcome"`
		Data    contract.CheckList `json:"data"`
	}
	out := askCtx(t, ctx, cfg, "ci_status", `{"pull_request":7}`)
	if json.Unmarshal([]byte(out), &res) != nil || res.Outcome != string(contract.OK) {
		t.Fatal(out)
	}
	checks := map[string]contract.Check{}
	for _, check := range res.Data.Checks {
		name := strings.TrimSuffix(strings.TrimPrefix(check.Name, "CI / "), " (pull_request)")
		check.Name = ""
		checks[name] = check
	}
	return checks
}

func failedJob(name, log string) fakeJob {
	return fakeJob{name: name, entry: "failure", status: "failure", log: log, ran: true}
}

func TestRunsAndExcerpts(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x\n", 40000) // More than redact.Text takes.
	denied := failedJob("denied", `{"message":"synthetic-server-text"}`)
	denied.logCode = http.StatusNotFound
	neverRan := failedJob("never ran", "no")
	neverRan.ran = false
	cfg, read := runForge(t, http.StatusOK, nil,
		// The secret begins long before the part that is shown.
		failedJob("secret", "-----BEGIN PRIVATE KEY-----\n"+long+"-----END PRIVATE KEY-----\ntoken "+marker+"\n\x1b[31mfailed\x1b[0m\r\n"),
		failedJob("long", long+"the end\n"),
		failedJob("huge", strings.Repeat("x", 1<<20+1)),
		denied, neverRan,
		fakeJob{name: "passed", entry: "success", status: "success", log: "no", ran: true},
		fakeJob{name: "runs again", entry: "failure", status: "running", log: "no", ran: true},
	)
	got := checksOf(t, cfg)
	run := func(conclusion, excerpt string) contract.Check {
		return contract.Check{Conclusion: conclusion, RunID: 41, Attempt: 2, Excerpt: excerpt}
	}
	for name, want := range map[string]contract.Check{
		"secret":     run("failure", "[removed]\ntoken [removed]\nfailed"),
		"huge":       run("failure", ""),
		"denied":     run("failure", ""),
		"never ran":  run("failure", ""),
		"passed":     run("success", ""),
		"runs again": {Conclusion: "failure"},
	} {
		if got[name] != want {
			t.Errorf("%s: %+v", name, got[name])
		}
	}
	excerpt := got["long"].Excerpt
	if len(excerpt) != 4000 || !strings.HasPrefix(excerpt, "[cut] ") || !strings.HasSuffix(excerpt, "x\nthe end") {
		t.Errorf("%d %.40q", len(excerpt), excerpt)
	}
	if want := "denied huge long secret"; strings.Join(sorted(*read), " ") != want {
		t.Errorf("logs read: %q", *read)
	}
}

func sorted(names []string) []string {
	slices.Sort(names)
	return names
}

func TestExcerptOrder(t *testing.T) {
	t.Parallel()
	canceled := func(name string) fakeJob {
		return fakeJob{name: name, entry: "canceled", status: "cancelled", log: name, ran: true}
	}
	cfg, read := runForge(t, http.StatusOK, []string{"y", "z"},
		canceled("a"), failedJob("b", "b"), failedJob("c", "c"), failedJob("d", "d"), failedJob("e", "e"),
		canceled("y"), failedJob("z", "z"))
	got := checksOf(t, cfg)
	if want := "z y b c d"; strings.Join(*read, " ") != want {
		t.Errorf("logs read: %q", *read)
	}
	if got["y"].Excerpt != "y" || got["e"].Excerpt != "" || got["a"].Excerpt != "" || got["a"].RunID != 41 {
		t.Errorf("%+v", got)
	}
}

// Both names are shown as "a?".
func TestSameShownName(t *testing.T) {
	t.Parallel()
	cfg, read := runForge(t, http.StatusOK, nil, failedJob("a?", "log"), failedJob("a\uFFFD", "log"))
	if got := checksOf(t, cfg)["a?"]; got != (contract.Check{Conclusion: "failure"}) || len(*read) != 0 {
		t.Errorf("%+v %q", got, *read)
	}
}

func TestCanceledJobAttemptMatching(t *testing.T) {
	t.Parallel()
	for _, attempt := range []int{1, 2} {
		t.Run("attempt-"+strconv.Itoa(attempt), func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/owner/name/")
				switch path {
				case "pulls/7":
					io.WriteString(w, pull)
				case "statuses/" + head:
					w.Header().Set("X-Total-Count", "1")
					json.NewEncoder(w).Encode([]map[string]any{{
						"id": 1, "context": "CI / check (pull_request)", "status": "failure",
						"description": "Cancelled", "creator": nil, "target_url": "/owner/name/actions/runs/3/jobs/0",
					}})
				case "actions/runs":
					fmt.Fprintf(w, `{"workflow_runs":[{"id":41,"index_in_repo":3,"commit_sha":%q,"prettyref":"#7"}]}`, head)
				case "actions/runs/41/jobs":
					json.NewEncoder(w).Encode([]map[string]any{{
						"id": 1, "run_id": 41, "attempt": attempt, "name": "check", "task_id": 1, "status": "cancelled",
					}})
				case "actions/jobs/1/logs":
					io.WriteString(w, "canceled output\n")
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			cfg, _ := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"CI / check (pull_request)"`, 1))
			got := checksOf(t, cfg)["check"]
			want := contract.Check{Conclusion: "failure"}
			if attempt == 1 {
				want = contract.Check{Conclusion: "failure", RunID: 41, Attempt: 1, Excerpt: "canceled output"}
			}
			if got != want {
				t.Errorf("attempt %d: got %+v, want %+v", attempt, got, want)
			}
		})
	}
}

type fakeJobReader struct {
	forge.Reader
	jobs map[int64]forge.Job
	read []string
}

func (r *fakeJobReader) Jobs(context.Context, string, int64, string) func(forge.Status) (forge.Job, bool, error) {
	return func(s forge.Status) (forge.Job, bool, error) {
		j, ok := r.jobs[s.ID]
		return j, ok, nil
	}
}

func (r *fakeJobReader) Log(_ context.Context, _ string, j forge.Job, _ int) (string, error) {
	r.read = append(r.read, strconv.FormatInt(j.Run, 10))
	return "log-" + strconv.FormatInt(j.Run, 10), nil
}

func TestAddRunsInvisibleCollisionAndRawRequired(t *testing.T) {
	t.Parallel()
	// Collision across "a?", zero-width, and bidi names leaves none proven,
	// while clean "a" remains distinct and keeps its run and excerpt.
	entries := []forge.Status{
		{ID: 1, Name: "a?", Conclusion: contract.ConclusionFailure},
		{ID: 2, Name: "a\u200B", Conclusion: contract.ConclusionFailure},
		{ID: 3, Name: "a\u202E", Conclusion: contract.ConclusionFailure},
		{ID: 4, Name: "a", Conclusion: contract.ConclusionFailure},
	}
	list, _ := checks.Decide(entries, nil)
	reader := &fakeJobReader{jobs: map[int64]forge.Job{
		1: {Run: 1, Attempt: 1, Conclusion: contract.ConclusionFailure, Ran: true},
		2: {Run: 2, Attempt: 1, Conclusion: contract.ConclusionFailure, Ran: true},
		3: {Run: 3, Attempt: 1, Conclusion: contract.ConclusionFailure, Ran: true},
		4: {Run: 4, Attempt: 1, Conclusion: contract.ConclusionFailure, Ran: true},
	}}
	addRuns(t.Context(), reader, config.Repository{Repository: "o/r"}, contract.Revision{PullRequest: 1, Head: head}, entries, list, "")
	cleanFound := false
	for _, c := range list {
		if c.Name == "a" {
			cleanFound = true
			if c.RunID != 4 || c.Attempt != 1 || c.Excerpt != "log-4" {
				t.Fatalf("clean check lost run/excerpt: %+v", c)
			}
			continue
		}
		if c.RunID != 0 || c.Excerpt != "" {
			t.Fatalf("ambiguous check got run/excerpt: %+v", c)
		}
	}
	if !cleanFound || !slices.Equal(reader.read, []string{"4"}) {
		t.Fatalf("unexpected cleanFound=%v logs read: %v", cleanFound, reader.read)
	}

	// Non-colliding raw required name prioritizes its excerpt over non-required checks.
	rawReq := "req\u200B"
	entries = []forge.Status{{ID: 10, Name: rawReq, Conclusion: contract.ConclusionFailure}}
	jobs := map[int64]forge.Job{10: {Run: 10, Attempt: 1, Conclusion: contract.ConclusionFailure, Ran: true}}
	for i := int64(1); i <= 5; i++ {
		name := "other-" + strconv.FormatInt(i, 10)
		entries = append(entries, forge.Status{ID: i, Name: name, Conclusion: contract.ConclusionFailure})
		jobs[i] = forge.Job{Run: i, Attempt: 1, Conclusion: contract.ConclusionFailure, Ran: true}
	}
	list, _ = checks.Decide(entries, []string{rawReq})
	reader = &fakeJobReader{jobs: jobs}
	addRuns(t.Context(), reader, config.Repository{Repository: "o/r", RequiredChecks: []string{rawReq}},
		contract.Revision{PullRequest: 1, Head: head}, entries, list, "")
	if len(reader.read) != 5 || reader.read[0] != "10" {
		t.Fatalf("raw required check not prioritized: %v", reader.read)
	}

	// Missing required check "a?" colliding with a shown invisible status leaves neither proven.
	entries = []forge.Status{{ID: 7, Name: "a\u200B", Conclusion: contract.ConclusionPending}}
	list, _ = checks.Decide(entries, []string{"a?"})
	if len(list) != 2 || list[0].Name != "a?" || list[1].Name != "a?" {
		t.Fatalf("expected colliding synthetic and real checks, got %+v", list)
	}
	reader = &fakeJobReader{jobs: map[int64]forge.Job{
		7: {Run: 7, Attempt: 1, Conclusion: contract.ConclusionPending},
	}}
	addRuns(t.Context(), reader, config.Repository{Repository: "o/r", RequiredChecks: []string{"a?"}},
		contract.Revision{PullRequest: 1, Head: head}, entries, list, "")
	for _, c := range list {
		if c.RunID != 0 || c.Attempt != 0 {
			t.Fatalf("synthetic collision check got run/attempt: %+v", c)
		}
	}
}

// Without the runs, the conclusions stay.
func TestRunsNotRead(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{runLimit: 200 * time.Millisecond})
	for _, code := range []int{0, http.StatusForbidden, http.StatusInternalServerError} {
		cfg, _ := runForge(t, code, nil, failedJob("a", "log"))
		start := time.Now()
		if got := checksOfCtx(t, ctx, cfg)["a"]; got != (contract.Check{Conclusion: "failure"}) {
			t.Errorf("%d: %+v", code, got)
		}
		// Much less than the limit of one request of a driver.
		if took := time.Since(start); took > 10*time.Second {
			t.Errorf("%d: %v", code, took)
		}
	}
}

type stubJobReader struct {
	stubPullReader
	jobCalls []string
	logCalls []int64
	jobErr   map[string]error
	logErr   map[int64]error
}

func (s *stubJobReader) Jobs(context.Context, string, int64, string) func(forge.Status) (forge.Job, bool, error) {
	return func(entry forge.Status) (forge.Job, bool, error) {
		s.jobCalls = append(s.jobCalls, entry.Name)
		if err := s.jobErr[entry.Name]; err != nil {
			return forge.Job{}, false, err
		}
		return forge.Job{ID: entry.ID, Run: 40 + entry.ID, Attempt: 1, Conclusion: entry.Conclusion, Ran: true}, true, nil
	}
}

func (s *stubJobReader) Log(_ context.Context, _ string, job forge.Job, _ int) (string, error) {
	s.logCalls = append(s.logCalls, job.ID)
	if err := s.logErr[job.ID]; err != nil {
		return "", err
	}
	return "ok", nil
}

func TestAddRunsStopsOnRateLimit(t *testing.T) {
	t.Parallel()
	repo := config.Repository{Alias: "sample", Repository: "owner/name"}
	rev := contract.Revision{Repository: "sample", PullRequest: 7, Head: head}
	entries := []forge.Status{
		{ID: 1, Name: "a", Conclusion: contract.ConclusionFailure},
		{ID: 2, Name: "b", Conclusion: contract.ConclusionFailure},
	}
	for _, stop := range []struct {
		name string
		err  error
	}{
		{"rate_limited", forge.ErrRateLimited},
		{"not_permitted", forge.ErrNotPermitted},
	} {
		t.Run("jobs/"+stop.name, func(t *testing.T) {
			reader := &stubJobReader{jobErr: map[string]error{"a": stop.err}}
			list := []contract.Check{{Name: "a", Conclusion: contract.ConclusionFailure}, {Name: "b", Conclusion: contract.ConclusionFailure}}
			addRuns(t.Context(), reader, repo, rev, entries, list, "")
			if !slices.Equal(reader.jobCalls, []string{"a"}) || len(reader.logCalls) != 0 {
				t.Errorf("jobs=%v logs=%v", reader.jobCalls, reader.logCalls)
			}
		})
		t.Run("logs/"+stop.name, func(t *testing.T) {
			reader := &stubJobReader{logErr: map[int64]error{1: stop.err}}
			list := []contract.Check{{Name: "a", Conclusion: contract.ConclusionFailure}, {Name: "b", Conclusion: contract.ConclusionFailure}}
			addRuns(t.Context(), reader, repo, rev, entries, list, "")
			if !slices.Equal(reader.jobCalls, []string{"a", "b"}) || !slices.Equal(reader.logCalls, []int64{1}) {
				t.Errorf("jobs=%v logs=%v", reader.jobCalls, reader.logCalls)
			}
		})
	}
	t.Run("unavailable continues", func(t *testing.T) {
		reader := &stubJobReader{jobErr: map[string]error{"a": forge.ErrUnavailable}}
		list := []contract.Check{{Name: "a", Conclusion: contract.ConclusionFailure}, {Name: "b", Conclusion: contract.ConclusionFailure}}
		addRuns(t.Context(), reader, repo, rev, entries, list, "")
		if !slices.Equal(reader.jobCalls, []string{"a", "b"}) || !slices.Equal(reader.logCalls, []int64{2}) {
			t.Errorf("jobs=%v logs=%v", reader.jobCalls, reader.logCalls)
		}
	})
}
