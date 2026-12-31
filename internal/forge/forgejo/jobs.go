package forgejo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.EventReader = (*Client)(nil)

// OrderedStatusIDs reports that Forgejo status entry IDs grow with completion order.
func (*Client) OrderedStatusIDs() bool { return true }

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
	err   error // why the run could not be read
}

// Jobs reads each run that a link names once.
func (c *Client) Jobs(ctx context.Context, repo string, number int64, commit string) func(forge.Status) (forge.Job, bool, error) {
	parts, bad := split(repo)
	runs := map[int64]run{} // by number; the zero value is a run without proof
	return func(entry forge.Status) (forge.Job, bool, error) {
		var none forge.Job
		link := jobLink.FindStringSubmatch(entry.Link)
		if bad != nil || number <= 0 || !contract.IsCommit(commit) ||
			link == nil || !strings.EqualFold(link[1], parts[0]) || !strings.EqualFold(link[2], parts[1]) {
			return none, false, nil
		}
		index, _ := strconv.ParseInt(link[3], 10, 64) // The pattern has only digits.
		position, _ := strconv.Atoi(link[4])
		r, read := runs[index]
		if !read {
			// An error gives the zero value, which has no jobs.
			var err error
			r, err = c.run(ctx, parts, index, number, commit)
			// The forge says that there is no such run, or no runs at all.
			if !errors.Is(err, forge.ErrNotFound) {
				r.err = err
			}
			runs[index] = r
		}
		if r.err != nil || position >= len(r.jobs) {
			return none, false, r.err
		}
		j := r.jobs[position]
		// The space: the name of a workflow without a name begins with "/ ".
		if !strings.HasSuffix(" "+entry.Name, " / "+j.Name+" ("+r.event+")") {
			return none, false, nil
		}
		return forge.Job{ID: j.ID, Run: r.id, Attempt: j.Attempt, Conclusion: jobStates[j.Status], Ran: j.Task > 0,
			Queued: j.Status == "waiting" || j.Status == "blocked"}, true, nil
	}
}

type runRow struct {
	ID       int64  `json:"id"`
	Index    int64  `json:"index_in_repo"`
	Workflow string `json:"workflow_id"` // the file name
	Commit   string `json:"commit_sha"`
	Ref      string `json:"prettyref"`
	Trigger  string `json:"trigger_event"`
	Payload  string `json:"event_payload"` // JSON with the action
}

// runByNumber returns the run with that number, or the zero value without an
// error if the forge lists none.
func (c *Client) runByNumber(ctx context.Context, repo []string, index int64) (runRow, error) {
	const what = "run"
	path := c.base.JoinPath("api/v1/repos", repo[0], repo[1], "actions/runs")
	path.RawQuery = fmt.Sprintf("run_number=%d&page=1&limit=2", index)
	var list struct {
		Runs []runRow `json:"workflow_runs"`
	}
	if _, err := c.get(ctx, what, path, &list); err != nil {
		return runRow{}, err
	}
	// The filter is not enough: a server can ignore it.
	switch {
	case len(list.Runs) == 0:
		return runRow{}, nil
	case len(list.Runs) != 1 || list.Runs[0].ID <= 0 || list.Runs[0].Index != index:
		return runRow{}, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return list.Runs[0], nil
}

// run returns a run only if it is of this pull request and commit, and the zero
// value without an error if it is not.
func (c *Client) run(ctx context.Context, repo []string, index, number int64, commit string) (run, error) {
	const what = "run"
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	tooLarge := fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
	row, err := c.runByNumber(ctx, repo, index)
	if err != nil {
		return run{}, err
	}
	if row.ID == 0 || row.Commit != commit || row.Ref != "#"+strconv.FormatInt(number, 10) {
		return run{}, nil
	}
	r := run{id: row.ID, event: cmp.Or(row.Trigger, "pull_request")}
	path := c.base.JoinPath("api/v1/repos", repo[0], repo[1], "actions/runs", strconv.FormatInt(row.ID, 10), "jobs")
	var last, total int64
	hasTotal := false
	for page := 1; ; page++ {
		path.RawQuery = fmt.Sprintf("page=%d&limit=%d", page, pageSize)
		var rows *[]runJob
		header, err := c.get(ctx, what, path, &rows)
		if err != nil {
			// The forge just listed the run, so a 404 does not say that it has no job.
			if errors.Is(err, forge.ErrNotFound) {
				err = invalid
			}
			return run{}, err
		}
		if rows == nil {
			return run{}, invalid
		}
		for _, j := range *rows {
			// A link counts the jobs by ID.
			if j.ID <= last || j.Run != row.ID || j.Attempt <= 0 || j.Name == "" {
				return run{}, invalid
			}
			last = j.ID
		}
		r.jobs = append(r.jobs, *rows...)
		if len(r.jobs) > maxRows {
			return run{}, tooLarge
		}
		countHeader := header.Get("X-Total-Count")
		if page > 1 && (countHeader != "") != hasTotal {
			return run{}, invalid
		}
		if countHeader == "" {
			if len(*rows) < pageSize {
				break
			}
			continue
		}
		count, err := strconv.ParseUint(countHeader, 10, 63)
		if err != nil {
			return run{}, invalid
		}
		if count > maxRows {
			return run{}, tooLarge
		}
		if hasTotal && int64(count) != total {
			return run{}, invalid
		}
		hasTotal, total = true, int64(count)
		if int64(len(r.jobs)) == total {
			break
		}
		if len(*rows) == 0 || int64(len(r.jobs)) > total {
			return run{}, invalid
		}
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
