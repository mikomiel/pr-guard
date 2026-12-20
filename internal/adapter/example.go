package adapter

import (
	"context"
	"errors"
	"time"
)

// All six reads describe the same immutable example, not a local repository.
const (
	exampleHead = "0123456789abcdef0123456789abcdef01234567"
	examplePR   = 1
	checkName   = "test"
	conclusion  = "success"
)

type pullInput struct {
	PullRequest int `json:"pull_request" jsonschema:"Positive pull request number. The example contains only PR 1."`
}

// Revision identifies the fixture shared by all pull request observations.
type Revision struct {
	Synthetic   bool   `json:"synthetic"`
	PullRequest int    `json:"pull_request"`
	Head        string `json:"head"`
}

func (in pullInput) resolve(ctx context.Context) (Revision, error) {
	if err := ctx.Err(); err != nil {
		return Revision{}, err
	}
	if in.PullRequest < 1 {
		return Revision{}, errors.New("pull_request must be positive")
	}
	if in.PullRequest != examplePR {
		return Revision{}, errors.New("pull request not found in example")
	}
	return Revision{Synthetic: true, PullRequest: examplePR, Head: exampleHead}, nil
}

type observation struct {
	Revision
	Check string `json:"check"`
}

func status(ctx context.Context, in pullInput) (observation, error) {
	return ExampleStatus(ctx, in.PullRequest)
}

// ExampleStatus lets the benchmark time the same synthetic read without MCP.
func ExampleStatus(ctx context.Context, number int) (observation, error) {
	rev, err := (pullInput{PullRequest: number}).resolve(ctx)
	return observation{Revision: rev, Check: conclusion}, err
}

type lane struct {
	Lane        string `json:"lane"`
	PullRequest int    `json:"pull_request"`
	Head        string `json:"head"`
}

type listing struct {
	Synthetic bool   `json:"synthetic"`
	Lanes     []lane `json:"lanes"`
}

func lanes(ctx context.Context, _ struct{}) (listing, error) {
	return listing{Synthetic: true, Lanes: []lane{{Lane: "example", PullRequest: examplePR, Head: exampleHead}}}, ctx.Err()
}

type preview struct {
	Revision
	RequiredChecks []string `json:"required_checks"`
}

func requirements(ctx context.Context, in pullInput) (preview, error) {
	rev, err := in.resolve(ctx)
	return preview{Revision: rev, RequiredChecks: []string{checkName}}, err
}

type pullState struct {
	Revision
	State string `json:"state"`
	Draft bool   `json:"draft"`
}

func workflow(ctx context.Context, in pullInput) (pullState, error) {
	rev, err := in.resolve(ctx)
	return pullState{Revision: rev, State: "open"}, err
}

// Run binds a check result and its completion event to the same attempt.
type Run struct {
	Revision
	RunID   int `json:"run"`
	Attempt int `json:"attempt"`
}

func (in pullInput) run(ctx context.Context) (Run, error) {
	rev, err := in.resolve(ctx)
	return Run{Revision: rev, RunID: 1, Attempt: 1}, err
}

type checkResult struct {
	Run
	Check      string `json:"check"`
	Conclusion string `json:"conclusion"`
}

func ci(ctx context.Context, in pullInput) (checkResult, error) {
	run, err := in.run(ctx)
	return checkResult{Run: run, Check: checkName, Conclusion: conclusion}, err
}

type waitInput struct {
	pullInput
	After     int `json:"after" jsonschema:"Last observed cursor: 0 before the event or 1 after it."`
	TimeoutMS int `json:"timeout_ms" jsonschema:"Maximum wait in milliseconds (1 to 30000)."`
}

type event struct {
	Run
	Cursor int    `json:"cursor"`
	Event  string `json:"event"`
}

func waitEvent(ctx context.Context, in waitInput) (event, error) {
	run, err := in.run(ctx)
	if err != nil {
		return event{}, err
	}
	if in.After < 0 || in.After > 1 {
		return event{}, errors.New("after must be 0 or 1")
	}
	if in.TimeoutMS < 1 || in.TimeoutMS > 30000 {
		return event{}, errors.New("timeout_ms must be between 1 and 30000")
	}
	if in.After == 0 {
		return event{Run: run, Cursor: 1, Event: "ci_completed"}, nil
	}
	// The fixture has no second event. Cancellation is not a timeout observation.
	timer := time.NewTimer(time.Duration(in.TimeoutMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return event{}, ctx.Err()
	case <-timer.C:
		return event{Run: run, Cursor: 1, Event: "timeout"}, ctx.Err()
	}
}
