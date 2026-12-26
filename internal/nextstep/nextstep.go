// Package nextstep decides what an open pull request needs from its author. It
// reads nothing: the caller passes every fact, complete.
package nextstep

import (
	"slices"
	"time"

	"github.com/mikomiel/pr-guard/internal/checks"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

// Decide returns the first next step of docs/contract.md that applies, or "" if
// it cannot say. statuses are those of pull.Head. No result, also not "", says
// that the pull request may be merged.
func Decide(pull forge.Pull, statuses []forge.Status, reviews []forge.Review, repository config.Repository, now time.Time) string {
	if pull.State != contract.StateOpen {
		return ""
	}
	switch pull.Conflict {
	case forge.ConflictFound:
		return contract.NextRefresh
	case forge.ConflictNone:
	default: // A later rule must not hide a conflict.
		return ""
	}
	// Only required checks and the waiting names count as running: another
	// entry can stay pending for ever.
	newest, running, passed := checks.Newest(statuses), false, true
	for _, name := range repository.RequiredChecks {
		entry, found := newest[name]
		passed = passed && entry.Conclusion == contract.ConclusionSuccess
		switch {
		case !found:
			late := repository.StartLimit > 0 && !pull.Changed.IsZero() && now.Sub(pull.Changed) >= repository.StartLimit
			running = running || !late
		case entry.Conclusion == contract.ConclusionFailure && !entry.Unknown:
			return contract.NextFixChecks
		default:
			running = running || runs(entry)
		}
	}
	// Somebody else is at work on a waiting name, also when a person must act.
	for _, name := range repository.WaitingChecks {
		entry := newest[name]
		running = running || entry.Running || entry.Conclusion == contract.ConclusionPending
	}
	for _, review := range reviews {
		switch {
		case review.State == forge.ReviewRequested:
			running = true
		case review.State != forge.ReviewChangesRequested || review.Dismissed || answered(reviews, review):
		// The author pushed and asked this reviewer again.
		case review.Commit == pull.Head || !asked(reviews, review.Author):
			return contract.NextAddressReview
		}
	}
	switch {
	case running:
		return contract.NextWait
	// Without a required check, pr-guard cannot tell that nothing runs. A draft
	// that passed them must be marked as ready, for which there is no step.
	case len(repository.RequiredChecks) == 0, pull.Draft && passed:
		return ""
	}
	return contract.NextAskMaintainer
}

// runs reports whether a result of the name of entry still runs.
func runs(entry forge.Status) bool {
	return entry.Running || entry.Conclusion == contract.ConclusionPending && !entry.Unknown
}

// answered reports whether the author of review approved or asked for changes
// later. A comment does not replace a change request.
func answered(reviews []forge.Review, review forge.Review) bool {
	return review.Author != 0 && slices.ContainsFunc(reviews, func(later forge.Review) bool {
		return later.Author == review.Author && later.ID > review.ID &&
			(later.State == forge.ReviewApproved || later.State == forge.ReviewChangesRequested)
	})
}

// asked reports whether a request for a review of author has no answer.
func asked(reviews []forge.Review, author int64) bool {
	return author != 0 && slices.ContainsFunc(reviews, func(r forge.Review) bool {
		return r.State == forge.ReviewRequested && r.Author == author
	})
}
