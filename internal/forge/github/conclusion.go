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

// conclude gives the conclusion of a check run or a workflow run. It is not
// known for a state without a rule, and while a person must act.
func conclude(status, conclusion string) (string, bool) {
	switch status {
	case "queued", "in_progress", "requested", "pending":
		return contract.ConclusionPending, true
	case "waiting": // for the approval of a deployment
		return contract.ConclusionPending, false
	case "completed":
	default: // Nothing says that an unknown status will end.
		return contract.ConclusionFailure, false
	}
	switch conclusion {
	case "success":
		return contract.ConclusionSuccess, true
	case "skipped", "neutral": // GitHub lets both pass, but nothing was passed.
		return contract.ConclusionSkipped, true
	case "cancelled", "stale": // GitHub marks a run stale that never finished.
		return contract.ConclusionCanceled, true
	case "action_required": // A person must act, then it can still pass.
		return contract.ConclusionPending, false
	case "failure", "timed_out", "startup_failure":
		return contract.ConclusionFailure, true
	}
	return contract.ConclusionFailure, false
}

// concludeState gives the conclusion of a commit status.
func concludeState(state string) (string, bool) {
	switch state {
	case "success":
		return contract.ConclusionSuccess, true
	case "pending":
		return contract.ConclusionPending, true
	case "failure", "error":
		return contract.ConclusionFailure, true
	}
	return contract.ConclusionFailure, false
}
