package adapter

import (
	"context"
	"errors"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// All six reads describe the same immutable example, not a local repository.
// It is the only visible repository, so a read can omit its name.
const (
	exampleRepo = "example"
	exampleHead = "0123456789abcdef0123456789abcdef01234567"
	examplePR   = 1
	checkName   = "test"
	conclusion  = "success"
)

// notFound names the argument whose target is not in the example.
type notFound string

func (field notFound) Error() string { return string(field) + " not found in example" }

// outsideLimit names an argument that only the example rejects.
type outsideLimit string

func (field outsideLimit) Error() string { return string(field) + " is outside the example's limits" }

type lanesInput struct {
	Repository string `json:"repository,omitempty" jsonschema:"Repository alias. Omit it to include every visible repository."`
}

type pullInput struct {
	Repository  string `json:"repository,omitempty" jsonschema:"One of the repositories that lanes returns. Required if there is more than one."`
	PullRequest int64  `json:"pull_request" jsonschema:"Positive pull request number."`
}

func (in pullInput) resolve(ctx context.Context) (contract.Revision, error) {
	if err := ctx.Err(); err != nil {
		return contract.Revision{}, err
	}
	if in.PullRequest < 1 {
		return contract.Revision{}, errors.New("pull_request must be positive")
	}
	if in.Repository != "" && in.Repository != exampleRepo {
		return contract.Revision{}, notFound("repository")
	}
	if in.PullRequest != examplePR {
		return contract.Revision{}, notFound("pull_request")
	}
	return contract.Revision{Synthetic: true, Repository: exampleRepo, PullRequest: examplePR, Head: exampleHead}, nil
}

func status(ctx context.Context, in pullInput) (contract.CheckSummary, error) {
	rev, err := in.resolve(ctx)
	return contract.CheckSummary{Revision: rev, Check: conclusion}, err
}

// ExampleStatus lets the benchmark time the same synthetic read without MCP.
func ExampleStatus(ctx context.Context, number int64) (contract.CheckSummary, error) {
	return status(ctx, pullInput{PullRequest: number})
}

func lanes(ctx context.Context, in lanesInput) (contract.LaneList, error) {
	if in.Repository != "" && in.Repository != exampleRepo {
		return contract.LaneList{}, notFound("repository")
	}
	return contract.LaneList{Synthetic: true, Repositories: []string{exampleRepo}, Lanes: []contract.Lane{{Lane: "example", Repository: exampleRepo, PullRequest: examplePR, Head: exampleHead}}}, ctx.Err()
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
	After     int64 `json:"after" jsonschema:"Last cursor received for this repository and pull request, or 0 to start."`
	TimeoutMS int   `json:"timeout_ms" jsonschema:"Maximum wait in milliseconds (1 to 600000). A backend can allow less."`
}

func waitEvent(ctx context.Context, in waitInput) (contract.Event, error) {
	run, err := in.run(ctx)
	if err != nil {
		return contract.Event{}, err
	}
	if in.After < 0 || in.After > 1 {
		return contract.Event{}, outsideLimit("after")
	}
	if in.TimeoutMS < 1 || in.TimeoutMS > 30000 {
		return contract.Event{}, outsideLimit("timeout_ms")
	}
	if in.After == 0 {
		return contract.Event{Revision: run.Revision, RunID: run.RunID, Attempt: run.Attempt, Cursor: 1, Event: "ci_completed"}, nil
	}
	// The fixture has no second event. Cancellation is not a timeout observation.
	timer := time.NewTimer(time.Duration(in.TimeoutMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return contract.Event{}, ctx.Err()
	case <-timer.C:
		return contract.Event{Revision: run.Revision, Cursor: 1, Event: contract.EventTimeout}, ctx.Err()
	}
}
