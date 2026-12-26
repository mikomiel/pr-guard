package forgejo

import "github.com/mikomiel/pr-guard/internal/contract"

// Forgejo writes this itself. It is the only sign of a canceled job.
const canceledText = "Has been cancelled"

// conclude gives the conclusion of one commit status.
func conclude(state, description string) string {
	switch state {
	case "success":
		return contract.ConclusionSuccess
	case "pending":
		return contract.ConclusionPending
	case "skipped":
		return contract.ConclusionSkipped
	case "canceled", "cancelled":
		return contract.ConclusionCanceled
	case "failure":
		if description == canceledText {
			return contract.ConclusionCanceled
		}
	}
	// error, warning, blocked, neutral, empty and unknown states are failure, not
	// pending: nothing says that they will change, so a wait might never end.
	return contract.ConclusionFailure
}
