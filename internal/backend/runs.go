package backend

import (
	"cmp"
	"context"
	"errors"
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

// markQueued sets Queued on each pending required entry whose job waits to
// start and returns the IDs of pending entries whose run lookup failed. It
// reads nothing for a reader that has no jobs: its entries say it.
func markQueued(ctx context.Context, reader forge.Reader, repository config.Repository, rev contract.Revision,
	entries []forge.Status) (map[int64]bool, error) {
	jobReader, ok := reader.(forge.JobReader)
	if !ok {
		return nil, nil
	}
	jobOf := jobReader.Jobs(ctx, repository.Repository, rev.PullRequest, rev.Head)
	newest := checks.Newest(entries)
	var unresolved map[int64]bool
	var errs []error
	for _, name := range repository.RequiredChecks {
		entry, found := newest[name]
		if !found || entry.Conclusion != contract.ConclusionPending {
			continue
		}
		job, proven, err := jobOf(entry)
		if err != nil {
			if stopPolling(err) {
				return nil, err
			}
			if unresolved == nil {
				unresolved = map[int64]bool{}
			}
			unresolved[entry.ID] = true
			errs = append(errs, err)
			continue
		}
		if proven && job.Queued {
			entries[slices.IndexFunc(entries, func(e forge.Status) bool { return e.ID == entry.ID })].Queued = true
		}
	}
	return unresolved, errors.Join(errs...)
}

// uniqueShown returns the newest status entry of each unambiguous shown check
// name, matching what ci_status can attribute to one run. Two distinct raw
// names that share a shown name, or a shown name that collides with a missing
// required check, are omitted so neither ci_status nor wait_event proves a run
// for them.
func uniqueShown(rawNewest map[string]forge.Status, required []string) map[string]forge.Status {
	newest := map[string]forge.Status{}
	ambiguous := map[string]bool{}
	for rawName, entry := range rawNewest {
		shown := checks.Shown(rawName)
		if _, exists := newest[shown]; exists || ambiguous[shown] {
			delete(newest, shown)
			ambiguous[shown] = true
			continue
		}
		newest[shown] = entry
	}
	for _, req := range required {
		if _, found := rawNewest[req]; !found {
			// A synthetic pending check in ci_status shares checks.Shown(req).
			delete(newest, checks.Shown(req))
		}
	}
	return newest
}

// jobMatchesConclusion reports whether job's conclusion matches a status entry.
// Forgejo reports canceled Actions jobs as commit status "failure" with an
// English description; if that description differs, attempt 1 cannot be a
// rerun of an earlier failed attempt, so a canceled job still matches.
func jobMatchesConclusion(conclusion string, job forge.Job) bool {
	return job.Conclusion == conclusion ||
		job.Attempt == 1 && conclusion == contract.ConclusionFailure && job.Conclusion == contract.ConclusionCanceled
}

// addRuns sets run, attempt and excerpt of the checks whose job the reader can
// prove. It changes no conclusion, and what it cannot read stays absent.
func addRuns(ctx context.Context, reader forge.Reader, repository config.Repository, rev contract.Revision,
	entries []forge.Status, list []contract.Check, token string) {
	addRunsExcerpts(ctx, reader, repository, rev, entries, list, token, true)
}

func addRunsExcerpts(ctx context.Context, reader forge.Reader, repository config.Repository, rev contract.Revision,
	entries []forge.Status, list []contract.Check, token string, includeExcerpts bool) {
	jobReader, ok := reader.(forge.JobReader)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, getRunLimit(ctx))
	defer cancel()
	newest := uniqueShown(checks.Newest(entries), repository.RequiredChecks)
	jobOf := jobReader.Jobs(ctx, repository.Repository, rev.PullRequest, rev.Head)
	type failed struct {
		check int
		job   forge.Job
		raw   string
	}
	var logs []failed
	for i := range list {
		// An entry that was not read gets no run, as one that has none.
		entry, found := newest[list[i].Name]
		if !found {
			continue
		}
		job, proven, err := jobOf(entry)
		if stopPolling(err) {
			return
		}
		// Another conclusion is from another attempt than the result.
		if !proven || !jobMatchesConclusion(list[i].Conclusion, job) {
			continue
		}
		list[i].RunID, list[i].Attempt = job.Run, job.Attempt
		if job.Ran && (job.Conclusion == contract.ConclusionFailure || job.Conclusion == contract.ConclusionCanceled) {
			logs = append(logs, failed{i, job, entry.Name})
		}
	}
	if !includeExcerpts {
		return
	}
	// Required names first, and failure before canceled.
	rank := func(f failed) int {
		rank := 0
		if !slices.Contains(repository.RequiredChecks, f.raw) {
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
		if stopPolling(err) {
			return
		}
		if err != nil {
			continue
		}
		list[f.check].Excerpt = redact.Tail(strings.TrimSpace(redact.Log(log, token)), maxExcerpt)
	}
}
