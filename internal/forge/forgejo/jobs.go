package forgejo

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.JobReader = (*Client)(nil)

// The link that Forgejo writes: owner, repository, number of the run and the
// position of the job in the run.
var jobLink = regexp.MustCompile(`^(?:/[^/]+)*?/([^/]+)/([^/]+)/actions/runs/([1-9][0-9]{0,17})/jobs/(0|[1-9][0-9]{0,8})$`)

// The states of a job that Forgejo writes to a result. Every other one matches
// no result.
var jobStates = map[string]string{
	"success":   contract.ConclusionSuccess,
	"failure":   contract.ConclusionFailure,
	"cancelled": contract.ConclusionCanceled,
	"skipped":   contract.ConclusionSkipped,
	"waiting":   contract.ConclusionPending,
	"running":   contract.ConclusionPending,
	"blocked":   contract.ConclusionPending,
}

type runJob struct {
	ID      int64  `json:"id"`
	Run     int64  `json:"run_id"`
	Attempt int64  `json:"attempt"`
	Name    string `json:"name"`
	Task    int64  `json:"task_id"`
	Status  string `json:"status"`
}

type run struct {
	id    int64
	event string // as in the names of its results
	jobs  []runJob
}

// Jobs reads each run that a link names once.
func (c *Client) Jobs(ctx context.Context, repo string, number int64, commit string, entries []forge.Status) map[int64]forge.Job {
	parts, err := split(repo)
	if err != nil || number <= 0 || !contract.IsCommit(commit) {
		return nil
	}
	runs := map[int64]run{} // by number; the zero value is a run without proof
	found := map[int64]forge.Job{}
	for _, entry := range entries {
		link := jobLink.FindStringSubmatch(entry.Link)
		if link == nil || !strings.EqualFold(link[1], parts[0]) || !strings.EqualFold(link[2], parts[1]) {
			continue
		}
		index, _ := strconv.ParseInt(link[3], 10, 64) // The pattern has only digits.
		position, _ := strconv.Atoi(link[4])
		r, read := runs[index]
		if !read {
			// An error gives the zero value, which has no jobs.
			r, _ = c.run(ctx, parts, index, number, commit)
			runs[index] = r
		}
		if position >= len(r.jobs) {
			continue
		}
		j := r.jobs[position]
		// The space: the name of a workflow without a name begins with "/ ".
		if !strings.HasSuffix(" "+entry.Name, " / "+j.Name+" ("+r.event+")") {
			continue
		}
		found[entry.ID] = forge.Job{ID: j.ID, Run: r.id, Attempt: j.Attempt, Conclusion: jobStates[j.Status], Ran: j.Task > 0}
	}
	return found
}

// run returns a run only if it is of this pull request and commit.
func (c *Client) run(ctx context.Context, repo []string, index, number int64, commit string) (run, error) {
	const what = "run"
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	path := c.base.JoinPath("api/v1/repos", repo[0], repo[1], "actions/runs")
	path.RawQuery = fmt.Sprintf("run_number=%d&page=1&limit=2", index)
	var list struct {
		Runs []struct {
			ID      int64  `json:"id"`
			Index   int64  `json:"index_in_repo"`
			Commit  string `json:"commit_sha"`
			Ref     string `json:"prettyref"`
			Trigger string `json:"trigger_event"`
		} `json:"workflow_runs"`
	}
	if _, err := c.get(ctx, what, path, &list); err != nil {
		return run{}, err
	}
	// The filter is not enough: a server can ignore it.
	if len(list.Runs) != 1 {
		return run{}, invalid
	}
	row := list.Runs[0]
	if row.ID <= 0 || row.Index != index || row.Commit != commit || row.Ref != "#"+strconv.FormatInt(number, 10) {
		return run{}, invalid
	}
	r := run{id: row.ID, event: "pull_request"}
	if row.Trigger == "pull_request_target" {
		r.event = row.Trigger
	}
	path = c.base.JoinPath("api/v1/repos", repo[0], repo[1], "actions/runs", strconv.FormatInt(row.ID, 10), "jobs")
	if _, err := c.get(ctx, what, path, &r.jobs); err != nil {
		return run{}, err
	}
	// A link counts the jobs by ID.
	var last int64
	for _, j := range r.jobs {
		if j.ID <= last || j.Run != row.ID || j.Attempt <= 0 || j.Name == "" {
			return run{}, invalid
		}
		last = j.ID
	}
	return r, nil
}

// Log reads the log of one attempt.
func (c *Client) Log(ctx context.Context, repo string, job forge.Job, limit int) (string, error) {
	parts, err := split(repo)
	if err != nil || job.ID <= 0 || job.Attempt <= 0 {
		return "", errors.New("read log: bad repository name or job")
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "actions/jobs", strconv.FormatInt(job.ID, 10), "logs")
	path.RawQuery = "attempt=" + strconv.FormatInt(job.Attempt, 10)
	_, body, err := c.read(ctx, "log", path, limit)
	return string(body), err
}
