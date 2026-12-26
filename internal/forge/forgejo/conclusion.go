package forgejo

import "github.com/mikomiel/pr-guard/internal/contract"

// Forgejo writes this itself. It is the only sign of a canceled job.
const canceledText = "Has been cancelled"

// conclude gives the conclusion of one commit status, and whether it has a rule
// for the state.
func conclude(state, description string) (string, bool) {
	switch state {
	case "success":
		return contract.ConclusionSuccess, true
	case "pending":
		return contract.ConclusionPending, true
	case "skipped":
		return contract.ConclusionSkipped, true
	case "canceled", "cancelled":
		return contract.ConclusionCanceled, true
	case "failure":
		if description == canceledText {
			return contract.ConclusionCanceled, true
		}
	case "error", "warning":
	default:
		// blocked, neutral, empty and other states are failure, not pending:
		// nothing says that they will change, so a wait might never end.
		return contract.ConclusionFailure, false
	}
	return contract.ConclusionFailure, true
}
