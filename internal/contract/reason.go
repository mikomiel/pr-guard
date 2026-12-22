package contract

// Reason says why a request was invalid or refused. The set can grow, so a
// client must treat an unknown or missing reason as the plain outcome.
type Reason string

const (
	UnsupportedVersion Reason = "unsupported_version"
	UnknownOperation   Reason = "unknown_operation"
	MalformedArguments Reason = "malformed_arguments"
	UnknownField       Reason = "unknown_field"
	DuplicateField     Reason = "duplicate_field"
	MissingField       Reason = "missing_field"
	InvalidValue       Reason = "invalid_value"

	BackendUnavailable Reason = "backend_unavailable"
	NotFound           Reason = "not_found"
	StaleRevision      Reason = "stale_revision"
)

// Each reason explains exactly one outcome.
var reasons = map[Reason]Outcome{
	UnsupportedVersion: Invalid, UnknownOperation: Invalid, MalformedArguments: Invalid,
	UnknownField: Invalid, DuplicateField: Invalid, MissingField: Invalid, InvalidValue: Invalid,
	BackendUnavailable: Refused, NotFound: Refused, StaleRevision: Refused,
}

// Every argument name that a response may repeat.
var argumentNames = map[string]bool{
	"pull_request": true, "after": true, "timeout_ms": true,
	"repository": true, "base": true, "handle": true,
	"expected_tip": true, "snapshot": true, "paths": true,
}

// problem explains a rejected request. It never holds text from the caller:
// even an unknown argument name could be a misplaced secret.
type problem struct {
	reason Reason
	field  string
}

// rejection is the only way a reason or field enters a response. It drops any
// that are not in the closed sets, including those from a backend.
func rejection(version int, outcome Outcome, p problem) Response {
	res := Response{Version: version, Outcome: outcome}
	if want, ok := reasons[p.reason]; ok && want == outcome {
		res.Reason = p.reason
		if outcome == Invalid && argumentNames[p.field] {
			res.Field = p.field
		}
	}
	return res
}
