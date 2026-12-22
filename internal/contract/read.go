package contract

// Revision identifies the pull request and commit that a read describes.
// Synthetic marks example data that no real repository or forge produced.
type Revision struct {
	Synthetic   bool   `json:"synthetic"`
	PullRequest int    `json:"pull_request"`
	Head        string `json:"head"`
}

type CheckSummary struct {
	Revision
	Check string `json:"check"`
}

type Lane struct {
	Lane        string `json:"lane"`
	PullRequest int    `json:"pull_request"`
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
	RunID   int `json:"run"`
	Attempt int `json:"attempt"`
}

type CheckResult struct {
	Run
	Check      string `json:"check"`
	Conclusion string `json:"conclusion"`
}

type Event struct {
	Run
	Cursor int    `json:"cursor"`
	Event  string `json:"event"`
}

func (CheckSummary) Operation() Operation   { return Status }
func (LaneList) Operation() Operation       { return Lanes }
func (RequiredChecks) Operation() Operation { return PublishRequirements }
func (PullState) Operation() Operation      { return WorkflowStatus }
func (CheckResult) Operation() Operation    { return CIStatus }
func (Event) Operation() Operation          { return WaitEvent }
