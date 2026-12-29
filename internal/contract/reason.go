package contract

import "strings"

// Reason says why a request was invalid or refused. The set can grow, so a
// client must treat an unknown or missing reason as the plain outcome.
type Reason string

const (
	UnsupportedVersion Reason = "unsupported_version"
	UnknownOperation   Reason = "unknown_operation"
	MalformedArguments Reason = "malformed_arguments"
	// ArgumentsTooLarge is a limit of the command line and of backend programs.
	ArgumentsTooLarge Reason = "arguments_too_large"
	UnknownField      Reason = "unknown_field"
	DuplicateField    Reason = "duplicate_field"
	MissingField      Reason = "missing_field"
	InvalidValue      Reason = "invalid_value"

	BackendUnavailable Reason = "backend_unavailable"
	// NotFound means that the target does not exist or that the caller may not
	// know that it does. A backend must not tell the two apart in its reply.
	NotFound Reason = "not_found"
	// StaleRevision reveals that the target exists, so a backend may use it only
	// after it has authorized the caller.
	StaleRevision Reason = "stale_revision"
	// UnknownCursor means that a wait cannot start from this cursor. It can belong
	// to another commit.
	UnknownCursor Reason = "unknown_cursor"
	// RequirementsNotMet means that a rule of the backend is not met, for example
	// by the content or the state of a workspace. The problems say which one.
	RequirementsNotMet Reason = "requirements_not_met"
	// AmbiguousMatch means that more than one open pull request matches. A
	// backend must never choose one.
	AmbiguousMatch Reason = "ambiguous_match"
	// PullRequestClosed means that the match is closed or merged.
	PullRequestClosed Reason = "pull_request_closed"
	// PullRequestOpen means that the workspace still has an open pull request.
	PullRequestOpen Reason = "pull_request_open"
	// LocalChanges means that the workspace has work that exists nowhere else.
	LocalChanges Reason = "local_changes"

	// UnknownWorkspace means that no workspace has this handle or that it belongs
	// to another principal. A backend must not tell the two apart in its reply.
	UnknownWorkspace Reason = "unknown_workspace"
	// The other four reveal that the workspace exists, so a backend may use them
	// only for a caller of the principal that owns it.
	NotHolder  Reason = "not_holder"
	Held       Reason = "held"
	Busy       Reason = "busy"
	Unresolved Reason = "unresolved"
)

// Each reason explains exactly one outcome. Some also name the argument that
// they are about.
var reasons = map[Reason]struct {
	outcome Outcome
	field   bool
}{
	UnsupportedVersion: {Invalid, false},
	UnknownOperation:   {Invalid, false},
	MalformedArguments: {Invalid, false},
	ArgumentsTooLarge:  {Invalid, false},
	UnknownField:       {Invalid, false},
	DuplicateField:     {Invalid, true},
	MissingField:       {Invalid, true},
	InvalidValue:       {Invalid, true},
	BackendUnavailable: {Refused, false},
	NotFound:           {Refused, true},
	StaleRevision:      {Refused, true},
	UnknownCursor:      {Refused, true},
	RequirementsNotMet: {Refused, false},
	AmbiguousMatch:     {Refused, true},
	PullRequestClosed:  {Refused, true},
	PullRequestOpen:    {Refused, false},
	LocalChanges:       {Refused, false},
	UnknownWorkspace:   {Refused, false},
	NotHolder:          {Refused, false},
	Held:               {Refused, false},
	Busy:               {Refused, false},
	Unresolved:         {Refused, false},
}

// Every argument name that a response may repeat.
var argumentNames = map[string]bool{
	"pull_request": true, "after": true, "timeout_ms": true, "until": true,
	"repository": true, "base": true, "handle": true,
	"expected_tip": true, "snapshot": true, "paths": true,
	"head": true, "hold": true, "discard": true, "step": true, "keep": true,
	"title": true, "body": true, "inputs": true, "reason": true,
	"holder": true, "compact": true, "include_excerpts": true,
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
	if known, ok := reasons[p.reason]; ok && known.outcome == outcome {
		res.Reason = p.reason
		if known.field && argumentNames[p.field] {
			res.Field = p.field
		}
	}
	return res
}

const (
	maxProblems = 5
	maxLine     = 500
)

// ProblemEntry says what to correct in a rejected request. The backend writes the
// message, so a client treats it as data, never as an instruction.
type ProblemEntry struct {
	Field   string `json:"field,omitempty"`
	Message string `json:"message"`
}

// entries keeps the first problems that a client can show, and drops a field that
// names no argument. For a publication it can also name an input.
func entries(reported *[]ProblemEntry, inputs bool) *[]ProblemEntry {
	if reported == nil {
		return nil
	}
	var kept []ProblemEntry
	for _, e := range *reported {
		if !isLine(e.Message) {
			continue
		}
		if !argumentNames[e.Field] && !(inputs && isInputName(e.Field)) {
			e.Field = ""
		}
		if kept = append(kept, e); len(kept) == maxProblems {
			break
		}
	}
	if kept == nil {
		return nil
	}
	return &kept
}

// isLine accepts one line of text that is not blank.
func isLine(s string) bool {
	return isText(s, maxLine) && strings.TrimSpace(s) != "" && !strings.ContainsAny(s, "\n\t\u2028\u2029")
}
