package github

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

type checkRun struct {
	ID         int64   `json:"id"`
	Name       *string `json:"name"`
	HeadSHA    string  `json:"head_sha"`
	Status     string  `json:"status"`
	Conclusion string  `json:"conclusion"` // null until completed
	Suite      struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

type commitStatus struct {
	ID      int64   `json:"id"`
	Context *string `json:"context"`
	State   string  `json:"state"`
}

type workflowRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	HeadSHA    string    `json:"head_sha"`
	HeadBranch string    `json:"head_branch"`
	Event      string    `json:"event"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Attempt    int64     `json:"run_attempt"`
	Started    time.Time `json:"run_started_at"` // of the latest attempt
	WorkflowID int64     `json:"workflow_id"`
	SuiteID    int64     `json:"check_suite_id"`
	Repository struct {
		ID int64 `json:"id"`
	} `json:"head_repository"` // null after its deletion
}

// counted has the events whose jobs GitHub evaluates for a pull request. dynamic
// is the event of the runs that GitHub sets up itself, for example CodeQL.
var counted = map[string]bool{
	"push": true, "pull_request": true, "pull_request_review": true, "pull_request_target": true,
	"deployment": true, "deployment_status": true, "dynamic": true,
}

// replaces reports whether n is a later run of the same work as r. A skipped run
// did nothing, so it replaces nothing. Two forks can have one branch name, so a
// run of an unknown head repository is never replaced.
func (n workflowRun) replaces(r workflowRun) bool {
	later := n.Started.After(r.Started) || n.Started.Equal(r.Started) && n.ID > r.ID
	return later && n.WorkflowID == r.WorkflowID && n.Event == r.Event && n.HeadBranch == r.HeadBranch &&
		n.Repository.ID == r.Repository.ID && r.Repository.ID != 0 && n.Conclusion != "skipped"
}

// Statuses joins the check runs, the commit statuses and the workflow runs of a
// commit into one entry for each name. GitHub numbers these separately, so their
// IDs do not say which is newer: of the current results of a name, the worst one
// counts. The ID of an entry only makes it the newest of its name.
func (c *Client) Statuses(ctx context.Context, repo, commit string) ([]forge.Status, error) {
	if CheckRepository(repo) != nil || !contract.IsCommit(commit) {
		return nil, errors.New("read statuses: bad repository name or commit ID")
	}
	var suites struct {
		Total *int64 `json:"total_count"`
	}
	if _, err := c.get(ctx, "check suites", c.path(repo, "commits", commit, "check-suites"), "per_page=1", &suites); err != nil {
		return nil, err
	}
	if suites.Total == nil || *suites.Total >= searchLimit {
		return nil, fmt.Errorf("read check suites: %w", forge.ErrInvalid)
	}
	jobs, err := readList(ctx, c, "check runs", c.path(repo, "commits", commit, "check-runs"),
		url.Values{"filter": {"latest"}}, "check_runs", "", func(r checkRun) int64 { return r.ID })
	if err != nil {
		return nil, err
	}
	statuses, err := readList(ctx, c, "statuses", c.path(repo, "commits", commit, "status"),
		url.Values{}, "statuses", commit, func(s commitStatus) int64 { return s.ID })
	if err != nil {
		return nil, err
	}
	// Last, so that a run that started since the check runs were read is seen.
	runs, err := readList(ctx, c, "workflow runs", c.path(repo, "actions", "runs"),
		url.Values{"head_sha": {commit}}, "workflow_runs", "", func(r workflowRun) int64 { return r.ID })
	if err != nil {
		return nil, err
	}

	// Of equal results, one that says more than "unknown" counts.
	worst, running, started := map[string]forge.Status{}, map[string]bool{}, map[string]bool{}
	// state is the status of a check run or a workflow run. A commit status has
	// none, so it does not say that nothing runs.
	add := func(name, state, conclusion, link string, known bool) {
		pending := known && conclusion == contract.ConclusionPending
		running[name] = running[name] || pending
		started[name] = started[name] || pending && state != "queued" && state != "requested" && state != "pending"
		old, found := worst[name]
		switch {
		case !found || rank[conclusion] > rank[old.Conclusion] || rank[conclusion] == rank[old.Conclusion] && known && old.Unknown:
			worst[name] = forge.Status{Name: name, Conclusion: conclusion, Link: link, Unknown: !known}
		case rank[conclusion] == rank[old.Conclusion] && old.Unknown == !known:
			old.Link = ""
			worst[name] = old
		}
	}
	bySuite := map[int64]workflowRun{}
	for _, run := range runs {
		if run.HeadSHA != commit || run.WorkflowID <= 0 || run.SuiteID <= 0 || run.Attempt <= 0 || run.Started.IsZero() {
			return nil, fmt.Errorf("read workflow runs: %w", forge.ErrInvalid)
		}
		bySuite[run.SuiteID] = run
	}
	replaced := func(run workflowRun) bool {
		return slices.ContainsFunc(runs, func(n workflowRun) bool { return n.replaces(run) })
	}
	type suiteJob struct {
		suite int64
		name  string
	}
	ran := map[suiteJob]bool{} // false: the suite only skipped the job
	for _, job := range jobs {
		if job.Name == nil || job.HeadSHA != commit {
			return nil, fmt.Errorf("read check runs: %w", forge.ErrInvalid)
		}
		key := suiteJob{job.Suite.ID, *job.Name}
		ran[key] = ran[key] || job.Conclusion != "skipped"
	}
	// A later run that skipped a job says nothing new about it.
	jobReplaced := func(run workflowRun, name string) bool {
		return slices.ContainsFunc(runs, func(n workflowRun) bool {
			did, has := ran[suiteJob{n.SuiteID, name}]
			return n.replaces(run) && (did || !has)
		})
	}
	shown := map[int64][]string{} // the results of the jobs of each suite
	for _, job := range jobs {
		run, found := bySuite[job.Suite.ID]
		if found && (!counted[run.Event] || jobReplaced(run, *job.Name)) {
			continue
		}
		state := job.Status
		result, known := conclude(state, job.Conclusion)
		link := ""
		// While a run is tried again, a finished job can be of the old attempt.
		// It has the state of the run: a run that waits for a person does not run.
		if found && run.Attempt > 1 && run.Status != "completed" && job.Status == "completed" {
			state = run.Status
			result, known = conclude(state, "")
		} else if found && job.ID > 0 && run.ID > 0 && run.Attempt > 0 {
			link = "actions/runs/" + strconv.FormatInt(run.ID, 10) +
				"/attempts/" + strconv.FormatInt(run.Attempt, 10) +
				"/jobs/" + strconv.FormatInt(job.ID, 10)
		}
		add(*job.Name, state, result, link, known)
		shown[job.Suite.ID] = append(shown[job.Suite.ID], result)
	}
	// A run can fail or wait without a job that shows it. It is then an entry
	// with the name of the workflow. A run never adds a success.
	for _, run := range runs {
		result, known := conclude(run.Status, run.Conclusion)
		if counted[run.Event] && !replaced(run) && rank[result] > rank[contract.ConclusionSuccess] && !slices.Contains(shown[run.SuiteID], result) {
			add(run.Name, run.Status, result, "", known)
		}
	}
	for _, status := range statuses {
		if status.Context == nil {
			return nil, fmt.Errorf("read statuses: %w", forge.ErrInvalid)
		}
		conclusion, known := concludeState(status.State)
		add(*status.Context, "", conclusion, "", known)
	}
	var entries []forge.Status
	for i, name := range slices.Sorted(maps.Keys(worst)) {
		entry := worst[name]
		entry.ID = int64(i) + 1
		entry.Running = running[name] && (entry.Unknown || entry.Conclusion != contract.ConclusionPending)
		entry.Queued = !entry.Unknown && entry.Conclusion == contract.ConclusionPending && !started[name]
		entries = append(entries, entry)
	}
	return entries, nil
}
