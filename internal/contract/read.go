package contract

import "slices"

// Revision identifies the repository, pull request and commit that a read
// describes. Synthetic marks example data that no real forge produced.
type Revision struct {
	Synthetic   bool   `json:"synthetic"`
	Repository  string `json:"repository"`
	PullRequest int64  `json:"pull_request"`
	Head        string `json:"head"`
}

type CheckSummary struct {
	Revision
	Check string `json:"check"`
}

type Lane struct {
	Lane        string `json:"lane"`
	Repository  string `json:"repository"`
	PullRequest int64  `json:"pull_request"`
	Head        string `json:"head"`
}

type LaneList struct {
	Synthetic bool   `json:"synthetic"`
	Lanes     []Lane `json:"lanes"`
}

type RequiredChecks struct {
	Revision
	Checks []string `json:"required_checks"`
}

type PullState struct {
	Revision
	State string `json:"state"`
	Draft bool   `json:"draft"`
}

// Run binds a check result and its completion event to the same attempt.
type Run struct {
	Revision
	RunID   int64 `json:"run"`
	Attempt int   `json:"attempt"`
}

type CheckResult struct {
	Run
	Check      string `json:"check"`
	Conclusion string `json:"conclusion"`
}

// EventTimeout reports that the full wait passed without a later event.
const EventTimeout = "timeout"

// Event has a cursor above the requested one, or the same cursor on a timeout.
// Cursors are ordered, but the size of a step means nothing.
type Event struct {
	Run
	Cursor int64  `json:"cursor"`
	Event  string `json:"event"`
}

func (CheckSummary) Operation() Operation   { return Status }
func (LaneList) Operation() Operation       { return Lanes }
func (RequiredChecks) Operation() Operation { return PublishRequirements }
func (PullState) Operation() Operation      { return WorkflowStatus }
func (CheckResult) Operation() Operation    { return CIStatus }
func (Event) Operation() Operation          { return WaitEvent }

// matches reports whether data is the public type for this read and describes
// what the caller asked for.
func (r Request) matches(data Payload) bool {
	named := func(repository string) bool {
		return alias.MatchString(repository) && (r.Repository == "" || repository == r.Repository)
	}
	var rev Revision
	switch d := data.(type) {
	case LaneList:
		return r.Operation == Lanes && !slices.ContainsFunc(d.Lanes, func(l Lane) bool { return !named(l.Repository) })
	case CheckSummary:
		rev = d.Revision
	case RequiredChecks:
		rev = d.Revision
	case PullState:
		rev = d.Revision
	case CheckResult:
		rev = d.Revision
	case Event:
		rev = d.Revision
		if d.Cursor > maxInteger || (d.Event == EventTimeout) != (d.Cursor == r.After) || d.Cursor < r.After {
			return false
		}
	default:
		return false
	}
	return data.Operation() == r.Operation && rev.PullRequest == r.PullRequest && named(rev.Repository)
}
