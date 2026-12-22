package adapter

import (
	"context"
	"errors"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// All six reads describe the same immutable example, not a local repository.
const (
	exampleHead = "0123456789abcdef0123456789abcdef01234567"
	examplePR   = 1
	checkName   = "test"
	conclusion  = "success"
)

var errNotFound = errors.New("pull request not found in example")

type pullInput struct {
	PullRequest int `json:"pull_request" jsonschema:"Positive pull request number. The example contains only PR 1."`
}

func (in pullInput) resolve(ctx context.Context) (contract.Revision, error) {
	if err := ctx.Err(); err != nil {
		return contract.Revision{}, err
	}
	if in.PullRequest < 1 {
		return contract.Revision{}, errors.New("pull_request must be positive")
	}
	if in.PullRequest != examplePR {
		return contract.Revision{}, errNotFound
	}
	return contract.Revision{Synthetic: true, PullRequest: examplePR, Head: exampleHead}, nil
}

func status(ctx context.Context, in pullInput) (contract.CheckSummary, error) {
	return ExampleStatus(ctx, in.PullRequest)
}

// ExampleStatus lets the benchmark time the same synthetic read without MCP.
func ExampleStatus(ctx context.Context, number int) (contract.CheckSummary, error) {
	rev, err := (pullInput{PullRequest: number}).resolve(ctx)
	return contract.CheckSummary{Revision: rev, Check: conclusion}, err
}

func lanes(ctx context.Context, _ struct{}) (contract.LaneList, error) {
	return contract.LaneList{Synthetic: true, Lanes: []contract.Lane{{Lane: "example", PullRequest: examplePR, Head: exampleHead}}}, ctx.Err()
}

func requirements(ctx context.Context, in pullInput) (contract.RequiredChecks, error) {
	rev, err := in.resolve(ctx)
	return contract.RequiredChecks{Revision: rev, Checks: []string{checkName}}, err
}

func workflow(ctx context.Context, in pullInput) (contract.PullState, error) {
	rev, err := in.resolve(ctx)
	return contract.PullState{Revision: rev, State: "open"}, err
}

func (in pullInput) run(ctx context.Context) (contract.Run, error) {
	rev, err := in.resolve(ctx)
	return contract.Run{Revision: rev, RunID: 1, Attempt: 1}, err
}

func ci(ctx context.Context, in pullInput) (contract.CheckResult, error) {
	run, err := in.run(ctx)
	return contract.CheckResult{Run: run, Check: checkName, Conclusion: conclusion}, err
}

type waitInput struct {
	pullInput
	After     int `json:"after" jsonschema:"Last observed cursor: 0 before the event or 1 after it."`
	TimeoutMS int `json:"timeout_ms" jsonschema:"Maximum wait in milliseconds (1 to 30000)."`
}

func waitEvent(ctx context.Context, in waitInput) (contract.Event, error) {
	run, err := in.run(ctx)
	if err != nil {
		return contract.Event{}, err
	}
	if in.After < 0 || in.After > 1 {
		return contract.Event{}, errors.New("after must be 0 or 1")
	}
	if in.TimeoutMS < 1 || in.TimeoutMS > 30000 {
		return contract.Event{}, errors.New("timeout_ms must be between 1 and 30000")
	}
	if in.After == 0 {
		return contract.Event{Run: run, Cursor: 1, Event: "ci_completed"}, nil
	}
	// The fixture has no second event. Cancellation is not a timeout observation.
	timer := time.NewTimer(time.Duration(in.TimeoutMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return contract.Event{}, ctx.Err()
	case <-timer.C:
		return contract.Event{Run: run, Cursor: 1, Event: "timeout"}, ctx.Err()
	}
}
