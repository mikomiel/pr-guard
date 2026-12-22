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

// LaneList names every repository that the caller can see, or only the one it
// asked for. A repository can have no lane.
type LaneList struct {
	Synthetic    bool     `json:"synthetic"`
	Repositories []string `json:"repositories"`
	Lanes        []Lane   `json:"lanes"`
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

// Run binds a check result to one attempt.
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

// Event has a cursor above the requested one and the run and attempt that it is
// about. Its head is the commit of that run. A timeout has the requested cursor,
// no run or attempt, and the head at the end of the wait.
//
// A cursor belongs to one repository, pull request and commit. Cursors are
// ordered, but the size of a step means nothing.
type Event struct {
	Revision
	RunID   int64  `json:"run,omitempty" jsonschema:"Absent for a timeout."`
	Attempt int    `json:"attempt,omitempty" jsonschema:"Absent for a timeout."`
	Cursor  int64  `json:"cursor"`
	Event   string `json:"event"`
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
		return r.Operation == Lanes && d.Repositories != nil && d.Lanes != nil &&
			(r.Repository == "" || slices.Contains(d.Repositories, r.Repository)) &&
			!slices.ContainsFunc(d.Repositories, func(name string) bool { return !named(name) }) &&
			!slices.ContainsFunc(d.Lanes, func(l Lane) bool { return !slices.Contains(d.Repositories, l.Repository) })
	case CheckSummary:
		rev = d.Revision
	case RequiredChecks:
		if d.Checks == nil {
			return false
		}
		rev = d.Revision
	case PullState:
		rev = d.Revision
	case CheckResult:
		rev = d.Revision
	case Event:
		rev = d.Revision
		timeout := d.Event == EventTimeout
		if d.Cursor > maxInteger || d.Cursor < r.After || timeout != (d.Cursor == r.After) ||
			timeout != (d.RunID == 0) || timeout != (d.Attempt == 0) {
			return false
		}
	default:
		return false
	}
	return data.Operation() == r.Operation && rev.PullRequest == r.PullRequest && named(rev.Repository)
}
