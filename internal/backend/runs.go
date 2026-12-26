package backend

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/checks"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/redact"
)

// The limits of the contract for excerpts.
const (
	maxExcerpts = 5
	maxExcerpt  = 4000
)

// For all runs and logs of one answer together. Tests shorten it.
var runLimit = time.Minute

// addRuns sets run, attempt and excerpt of the checks whose job the reader can
// prove. It changes no conclusion, and what it cannot read stays absent.
func addRuns(ctx context.Context, reader forge.Reader, repository config.Repository, rev contract.Revision,
	entries []forge.Status, list []contract.Check, token string) {
	jobReader, ok := reader.(forge.JobReader)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, runLimit)
	defer cancel()
	newest := checks.Newest(entries)
	current := make([]forge.Status, 0, len(newest))
	seen := map[string]bool{}
	for _, check := range list {
		if seen[check.Name] { // Two names look the same, so no entry is proven for either.
			delete(newest, check.Name)
		}
		seen[check.Name] = true
	}
	for _, check := range list {
		if entry, found := newest[check.Name]; found {
			current = append(current, entry)
		}
	}
	jobs := jobReader.Jobs(ctx, repository.Repository, rev.PullRequest, rev.Head, current)
	type failed struct {
		check int
		job   forge.Job
	}
	var logs []failed
	for i := range list {
		job, proven := jobs[newest[list[i].Name].ID] // No entry has the ID 0.
		// Another conclusion is from another attempt than the result.
		if !proven || job.Conclusion != list[i].Conclusion {
			continue
		}
		list[i].RunID, list[i].Attempt = job.Run, job.Attempt
		if job.Ran && (job.Conclusion == contract.ConclusionFailure || job.Conclusion == contract.ConclusionCanceled) {
			logs = append(logs, failed{i, job})
		}
	}
	// Required names first, and failure before canceled.
	rank := func(f failed) int {
		rank := 0
		if !slices.Contains(repository.RequiredChecks, list[f.check].Name) {
			rank = 2
		}
		if f.job.Conclusion == contract.ConclusionCanceled {
			rank++
		}
		return rank
	}
	slices.SortStableFunc(logs, func(a, b failed) int { return cmp.Compare(rank(a), rank(b)) })
	for _, f := range logs[:min(len(logs), maxExcerpts)] {
		log, err := jobReader.Log(ctx, repository.Repository, f.job, redact.MaxLog)
		if err != nil {
			continue
		}
		list[f.check].Excerpt = redact.Tail(strings.TrimSpace(redact.Log(log, token)), maxExcerpt)
	}
}
