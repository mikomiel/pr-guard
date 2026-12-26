package github

import "github.com/mikomiel/pr-guard/internal/contract"

// rank orders the results of one name, the worst last. A success is above
// skipped: a job that did not run for one event does not undo one that passed.
var rank = map[string]int{
	contract.ConclusionSkipped:  0,
	contract.ConclusionSuccess:  1,
	contract.ConclusionPending:  2,
	contract.ConclusionCanceled: 3,
	contract.ConclusionFailure:  4,
}

// conclude gives the conclusion of a check run or a workflow run.
func conclude(status, conclusion string) string {
	switch status {
	case "queued", "in_progress", "waiting", "requested", "pending":
		return contract.ConclusionPending
	case "completed":
	default: // Nothing says that an unknown status will end.
		return contract.ConclusionFailure
	}
	switch conclusion {
	case "success":
		return contract.ConclusionSuccess
	case "skipped", "neutral": // GitHub lets both pass, but nothing was passed.
		return contract.ConclusionSkipped
	case "cancelled", "stale": // GitHub marks a run stale that never finished.
		return contract.ConclusionCanceled
	case "action_required": // A person must act, then it can still pass.
		return contract.ConclusionPending
	}
	// failure, timed_out, startup_failure, empty and unknown values.
	return contract.ConclusionFailure
}

// concludeState gives the conclusion of a commit status.
func concludeState(state string) string {
	switch state {
	case "success":
		return contract.ConclusionSuccess
	case "pending":
		return contract.ConclusionPending
	}
	// failure, error and unknown states.
	return contract.ConclusionFailure
}
