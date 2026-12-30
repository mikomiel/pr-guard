package forgejo

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

const (
	runList = `{"total_count":1,"workflow_runs":[{"id":41,"index_in_repo":3,"commit_sha":"` + sha +
		`","prettyref":"#7","trigger_event":"pull_request"}]}`
	jobList = `[{"id":5,"run_id":41,"attempt":1,"name":"lint","task_id":8,"status":"success"},` +
		`{"id":6,"run_id":41,"attempt":2,"name":"test","task_id":9,"status":"failure"}]`
)

func jobsOf(t *testing.T, runs, jobs string, entry forge.Status) map[int64]forge.Job {
	t.Helper()
	found, _ := lookUp(t, jobsClient(t, runs, jobs, new(int)), entry)
	return found
}

// lookUp asks for the job of each entry.
func lookUp(t *testing.T, c *Client, entries ...forge.Status) (map[int64]forge.Job, map[int64]error) {
	t.Helper()
	jobOf := c.Jobs(t.Context(), "o/r", 7, sha)
	found, unread := map[int64]forge.Job{}, map[int64]error{}
	for _, entry := range entries {
		job, proven, err := jobOf(entry)
		if proven {
			found[entry.ID] = job
		}
		if err != nil {
			unread[entry.ID] = err
		}
	}
	return found, unread
}

func jobsClient(t *testing.T, runs, jobs string, requests *int) *Client {
	t.Helper()
	return serve(t, func(w http.ResponseWriter, r *http.Request) {
		*requests++
		switch {
		case r.URL.Path == "/sub/api/v1/repos/o/r/actions/runs" && r.URL.RawQuery == "run_number=3&page=1&limit=2":
			io.WriteString(w, runs)
		case r.URL.Path == "/sub/api/v1/repos/o/r/actions/runs/41/jobs", r.URL.Path == "/sub/api/v1/repos/o/r/actions/runs/0/jobs":
			io.WriteString(w, jobs)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestJobs(t *testing.T) {
	entry := forge.Status{ID: 2, Name: "CI / test (pull_request)", Link: "/sub/O/r/actions/runs/3/jobs/1"}
	want := map[int64]forge.Job{2: {ID: 6, Run: 41, Attempt: 2, Conclusion: contract.ConclusionFailure, Ran: true}}
	if got := jobsOf(t, runList, jobList, entry); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	target := strings.Replace(runList, `"trigger_event":"pull_request"`, `"trigger_event":"pull_request_target"`, 1)
	named := entry
	named.Name = "CI / test (pull_request_target)"
	if got := jobsOf(t, target, jobList, named); !reflect.DeepEqual(got, want) {
		t.Errorf("%+v", got)
	}
	// Forgejo cuts the space before the slash if the workflow has no name.
	named.Name = "/ test (pull_request)"
	if got := jobsOf(t, runList, jobList, named); !reflect.DeepEqual(got, want) {
		t.Errorf("workflow without a name: %+v", got)
	}
	// A run is read once for all its entries.
	requests := 0
	first := forge.Status{ID: 1, Name: "CI / lint (pull_request)", Link: "/o/r/actions/runs/3/jobs/0"}
	got, _ := lookUp(t, jobsClient(t, runList, jobList, &requests), first, entry)
	if len(got) != 2 || requests != 2 {
		t.Errorf("%d requests: %+v", requests, got)
	}
	change := func(body, old, new string) string {
		if !strings.Contains(body, old) {
			t.Fatalf("no %s", old)
		}
		return strings.Replace(body, old, new, 1)
	}
	link := func(link string) forge.Status { e := entry; e.Link = link; return e }
	for name, test := range map[string]struct {
		runs, jobs string
		entry      forge.Status
	}{
		"no link":              {runList, jobList, link("")},
		"other repository":     {runList, jobList, link("/o/other/actions/runs/3/jobs/1")},
		"absolute link":        {runList, jobList, link("https://forge.example/o/r/actions/runs/3/jobs/1")},
		"link with an attempt": {runList, jobList, link("/o/r/actions/runs/3/jobs/1/attempt/1")},
		"position of no job":   {runList, jobList, link("/o/r/actions/runs/3/jobs/2")},
		"job of another name":  {runList, jobList, link("/o/r/actions/runs/3/jobs/0")},
		"name of another job":  {runList, jobList, forge.Status{ID: 2, Name: "CI / a test (pull_request)", Link: entry.Link}},
		"another event":        {target, jobList, entry},
		"another commit":       {change(runList, sha, strings.Repeat("b", 40)), jobList, entry},
		"another pull request": {change(runList, `"#7"`, `"#8"`), jobList, entry},
		"a branch":             {change(runList, `"#7"`, `"main"`), jobList, entry},
		"another run number":   {change(runList, `"index_in_repo":3`, `"index_in_repo":4`), jobList, entry},
		"two runs":             {change(runList, `}]}`, `},{}]}`), jobList, entry},
		"no run":               {`{"workflow_runs":[]}`, jobList, entry},
		"runs not valid":       {`no`, jobList, entry},
		"jobs not valid":       {runList, `no`, entry},
		"jobs of another run":  {runList, change(jobList, `"run_id":41`, `"run_id":40`), entry},
		"jobs not in order":    {runList, change(jobList, `"id":5`, `"id":7`), entry},
		"no attempt":           {runList, change(jobList, `"attempt":2`, `"attempt":0`), entry},
		"run without an ID":    {change(runList, `"id":41`, `"id":0`), strings.ReplaceAll(jobList, `"run_id":41`, `"run_id":0`), entry},
		"job without a name":   {runList, change(jobList, `"name":"test"`, `"name":""`), forge.Status{ID: 2, Name: "CI /  (pull_request)", Link: entry.Link}},
	} {
		if got := jobsOf(t, test.runs, test.jobs, test.entry); len(got) != 0 {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// Another program can post the link of a job.
func TestLinkOfActionsOnly(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "2")
		io.WriteString(w, `[{"id":1,"context":"a","status":"success","description":"","target_url":"/o/r/1","creator":null},`+
			`{"id":2,"context":"a","status":"success","description":"","target_url":"/o/r/2","creator":{"id":3}}]`)
	})
	got, err := c.Statuses(t.Context(), "o/r", sha)
	if err != nil || len(got) != 2 || got[0].Link != "/o/r/1" || got[1].Link != "" {
		t.Errorf("%+v %v", got, err)
	}
}

func TestLog(t *testing.T) {
	code := http.StatusOK
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sub/api/v1/repos/o/r/actions/jobs/6/logs" || r.URL.RawQuery != "attempt=2" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.WriteHeader(code)
		io.WriteString(w, forgetest.Text)
	})
	job := forge.Job{ID: 6, Attempt: 2}
	log, err := c.Log(t.Context(), "o/r", job, len(forgetest.Text))
	if err != nil || log != forgetest.Text {
		t.Errorf("%q %v", log, err)
	}
	log, err = c.Log(t.Context(), "o/r", job, len(forgetest.Text)-1)
	check(t, err, forge.ErrInvalid)
	if log != "" {
		t.Errorf("a part of a log: %q", log)
	}
	code = http.StatusNotFound
	log, err = c.Log(t.Context(), "o/r", job, 100)
	check(t, err, forge.ErrNotFound)
	if log != "" {
		t.Errorf("an error reply as a log: %q", log)
	}
}

// An entry whose run cannot be read is not one without a job.
func TestJobsNotRead(t *testing.T) {
	entry := forge.Status{ID: 2, Name: "CI / test (pull_request)", Link: "/o/r/actions/runs/3/jobs/1"}
	for _, test := range []struct {
		code int
		body string
		want error
	}{
		{http.StatusBadGateway, "", forge.ErrUnavailable},
		{http.StatusTooManyRequests, "", forge.ErrRateLimited},
		{http.StatusForbidden, "", forge.ErrNotPermitted},
		{http.StatusOK, "no", forge.ErrInvalid},
		// The forge says that there is no such run.
		{http.StatusNotFound, "", nil},
		{http.StatusOK, "{}", nil},
		{http.StatusOK, strings.Replace(runList, "#7", "#8", 1), nil},
	} {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(test.code)
			io.WriteString(w, test.body)
		})
		found, unread := lookUp(t, c, entry, forge.Status{ID: 3, Link: entry.Link})
		if len(found) != 0 || (test.want == nil) != (len(unread) == 0) {
			t.Errorf("%d %q: %+v %v", test.code, test.body, found, unread)
		}
		if test.want != nil {
			check(t, unread[2], test.want)
			check(t, unread[3], test.want)
		}
	}
}

func TestJobsPagedAndTrigger(t *testing.T) {
	makeJobs := func(from, count int) string {
		rows := make([]map[string]any, 0, count)
		for i := range count {
			id := from + i
			rows = append(rows, map[string]any{
				"id": id, "run_id": 41, "attempt": 1,
				"name": fmt.Sprintf("job-%d", id), "task_id": id, "status": "success",
			})
		}
		b, err := json.Marshal(rows)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	t.Run("paged with total count", func(t *testing.T) {
		var queries []string
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/sub/api/v1/repos/o/r/actions/runs":
				io.WriteString(w, runList)
			case "/sub/api/v1/repos/o/r/actions/runs/41/jobs":
				queries = append(queries, r.URL.RawQuery)
				w.Header().Set("X-Total-Count", "3")
				if r.URL.Query().Get("page") == "1" {
					io.WriteString(w, makeJobs(1, 2))
					return
				}
				io.WriteString(w, makeJobs(3, 1))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		entry := forge.Status{ID: 3, Name: "CI / job-3 (pull_request)", Link: "/sub/o/r/actions/runs/3/jobs/2"}
		found, unread := lookUp(t, c, entry)
		want := forge.Job{ID: 3, Run: 41, Attempt: 1, Conclusion: contract.ConclusionSuccess, Ran: true}
		if len(unread) != 0 || !reflect.DeepEqual(found[3], want) || !reflect.DeepEqual(queries, []string{"page=1&limit=50", "page=2&limit=50"}) {
			t.Errorf("found=%+v unread=%v queries=%v", found, unread, queries)
		}
	})
	t.Run("paged without total count", func(t *testing.T) {
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/sub/api/v1/repos/o/r/actions/runs":
				io.WriteString(w, runList)
			case "/sub/api/v1/repos/o/r/actions/runs/41/jobs":
				if r.URL.Query().Get("page") == "1" {
					io.WriteString(w, makeJobs(1, pageSize))
					return
				}
				io.WriteString(w, makeJobs(pageSize+1, 1))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		entry := forge.Status{ID: 51, Name: "CI / job-51 (pull_request)", Link: "/o/r/actions/runs/3/jobs/50"}
		found, unread := lookUp(t, c, entry)
		want := forge.Job{ID: 51, Run: 41, Attempt: 1, Conclusion: contract.ConclusionSuccess, Ran: true}
		if len(unread) != 0 || !reflect.DeepEqual(found[51], want) {
			t.Errorf("found=%+v unread=%v", found, unread)
		}
	})
	t.Run("paged errors", func(t *testing.T) {
		for name, tc := range map[string]struct {
			serve func(w http.ResponseWriter, page string)
			want  error
			calls int
		}{
			"null body": {func(w http.ResponseWriter, _ string) {
				io.WriteString(w, "null")
			}, forge.ErrInvalid, 1},
			"count changes": {func(w http.ResponseWriter, page string) {
				if page == "1" {
					w.Header().Set("X-Total-Count", "3")
					io.WriteString(w, makeJobs(1, 2))
					return
				}
				w.Header().Set("X-Total-Count", "4")
				io.WriteString(w, makeJobs(3, 1))
			}, forge.ErrInvalid, 2},
			"header flips": {func(w http.ResponseWriter, page string) {
				if page == "1" {
					w.Header().Set("X-Total-Count", "3")
					io.WriteString(w, makeJobs(1, 2))
					return
				}
				io.WriteString(w, makeJobs(3, 1))
			}, forge.ErrInvalid, 2},
			"empty before count": {func(w http.ResponseWriter, page string) {
				w.Header().Set("X-Total-Count", "2")
				if page == "1" {
					io.WriteString(w, makeJobs(1, 1))
					return
				}
				io.WriteString(w, "[]")
			}, forge.ErrInvalid, 2},
			"too many rows": {func(w http.ResponseWriter, _ string) {
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, makeJobs(1, 2))
			}, forge.ErrInvalid, 1},
			"count over maxRows": {func(w http.ResponseWriter, _ string) {
				w.Header().Set("X-Total-Count", strconv.Itoa(maxRows+1))
				io.WriteString(w, makeJobs(1, 2))
			}, forge.ErrTooLarge, 1},
			"rows over maxRows": {func(w http.ResponseWriter, _ string) {
				io.WriteString(w, makeJobs(1, maxRows+1))
			}, forge.ErrTooLarge, 1},
			"non-ascending across pages": {func(w http.ResponseWriter, page string) {
				w.Header().Set("X-Total-Count", "3")
				if page == "1" {
					io.WriteString(w, makeJobs(1, 2))
					return
				}
				io.WriteString(w, makeJobs(2, 1))
			}, forge.ErrInvalid, 2},
			"page 2 rate limited": {func(w http.ResponseWriter, page string) {
				if page == "1" {
					w.Header().Set("X-Total-Count", "3")
					io.WriteString(w, makeJobs(1, 2))
					return
				}
				w.WriteHeader(http.StatusTooManyRequests)
			}, forge.ErrRateLimited, 2},
			"page 2 not found": {func(w http.ResponseWriter, page string) {
				if page == "1" {
					w.Header().Set("X-Total-Count", "3")
					io.WriteString(w, makeJobs(1, 2))
					return
				}
				w.WriteHeader(http.StatusNotFound)
			}, forge.ErrInvalid, 2},
		} {
			t.Run(name, func(t *testing.T) {
				calls := 0
				c := serve(t, func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/sub/api/v1/repos/o/r/actions/runs" {
						io.WriteString(w, runList)
						return
					}
					calls++
					tc.serve(w, r.URL.Query().Get("page"))
				})
				entry := forge.Status{ID: 1, Name: "CI / job-1 (pull_request)", Link: "/o/r/actions/runs/3/jobs/0"}
				found, unread := lookUp(t, c, entry)
				if len(found) != 0 || calls != tc.calls {
					t.Errorf("got %+v after %d calls (want %d)", found, calls, tc.calls)
				}
				check(t, unread[1], tc.want)
			})
		}
	})
	t.Run("trigger event", func(t *testing.T) {
		custom := strings.Replace(runList, `"trigger_event":"pull_request"`, `"trigger_event":"workflow_dispatch"`, 1)
		matching := forge.Status{ID: 2, Name: "CI / test (workflow_dispatch)", Link: "/o/r/actions/runs/3/jobs/1"}
		wrong := forge.Status{ID: 3, Name: "CI / test (pull_request)", Link: "/o/r/actions/runs/3/jobs/1"}
		want := map[int64]forge.Job{2: {ID: 6, Run: 41, Attempt: 2, Conclusion: contract.ConclusionFailure, Ran: true}}
		if got := jobsOf(t, custom, jobList, matching); !reflect.DeepEqual(got, want) {
			t.Errorf("custom trigger: %+v", got)
		}
		if got := jobsOf(t, custom, jobList, wrong); len(got) != 0 {
			t.Errorf("wrong trigger matched: %+v", got)
		}
		empty := strings.Replace(runList, `,"trigger_event":"pull_request"`, ``, 1)
		fallback := forge.Status{ID: 2, Name: "CI / test (pull_request)", Link: "/o/r/actions/runs/3/jobs/1"}
		if got := jobsOf(t, empty, jobList, fallback); !reflect.DeepEqual(got, want) {
			t.Errorf("empty trigger fallback: %+v", got)
		}
	})
}
