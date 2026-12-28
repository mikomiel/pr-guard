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
// it cannot say. statuses are those of pull.Head. held says that a hold of the
// caller is on the pull request. A hold of another owner changes nothing: nothing
// runs for it, so it ends as ask_maintainer. No result, also not "", says that
// the pull request may be merged.
func Decide(pull forge.Pull, statuses []forge.Status, reviews []forge.Review, held bool, repository config.Repository,
	now time.Time) string {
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
	newest, checksRunning, passed := checks.Newest(statuses), false, true
	late := Late(pull, repository, now)
	for _, name := range repository.RequiredChecks {
		entry, found := newest[name]
		passed = passed && entry.Conclusion == contract.ConclusionSuccess
		switch {
		case !found:
			checksRunning = checksRunning || !late
		case entry.Conclusion == contract.ConclusionFailure && !entry.Unknown:
			return contract.NextFixChecks
		default:
			checksRunning = checksRunning || runs(entry) && !(entry.Queued && late)
		}
	}
	// Somebody else is at work on a waiting name, also when a person must act.
	for _, name := range repository.WaitingChecks {
		entry := newest[name]
		checksRunning = checksRunning || entry.Running || entry.Conclusion == contract.ConclusionPending
	}
	reviewRequested, staleChanges := false, false
	for _, review := range reviews {
		switch {
		case review.State == forge.ReviewRequested:
			reviewRequested = true
		case review.State != forge.ReviewChangesRequested || review.Dismissed || Answered(reviews, review, pull.Head):
		case review.Commit == pull.Head:
			return contract.NextAddressReview
		// The author pushed without asking this reviewer again.
		case !asked(reviews, review.Author):
			staleChanges = true
		}
	}
	switch {
	case staleChanges && !checksRunning:
		return contract.NextAddressReview
	case held:
		return contract.NextReleaseHold
	case checksRunning || reviewRequested:
		return contract.NextWait
	// Without a required check, pr-guard cannot tell that nothing runs. A draft
	// that passed them must be marked as ready, for which there is no step.
	case len(repository.RequiredChecks) == 0, pull.Draft && passed:
		return ""
	}
	return contract.NextAskMaintainer
}

// Late reports whether a required check that has not started no longer counts
// as running.
func Late(pull forge.Pull, repository config.Repository, now time.Time) bool {
	return repository.StartLimit > 0 && !pull.Changed.IsZero() && now.Sub(pull.Changed) >= repository.StartLimit
}

// runs reports whether a result of the name of entry still runs.
func runs(entry forge.Status) bool {
	return entry.Running || entry.Conclusion == contract.ConclusionPending && !entry.Unknown
}

// Answered reports whether the author of review approved or asked for changes
// later, in reviews. A review of head is answered only by one of head. A comment
// does not replace a change request. A dismissed review was one of the two: no
// forge dismisses a comment, and GitHub does not say which of the two it was.
func Answered(reviews []forge.Review, review forge.Review, head string) bool {
	return review.Author != 0 && slices.ContainsFunc(reviews, func(later forge.Review) bool {
		return later.Author == review.Author && later.ID > review.ID && (review.Commit != head || later.Commit == head) &&
			(later.Dismissed || later.State == forge.ReviewApproved || later.State == forge.ReviewChangesRequested)
	})
}

// asked reports whether a request for a review of author has no answer.
func asked(reviews []forge.Review, author int64) bool {
	return author != 0 && slices.ContainsFunc(reviews, func(r forge.Review) bool {
		return r.State == forge.ReviewRequested && r.Author == author
	})
}
