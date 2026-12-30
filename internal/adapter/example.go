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
	exampleBase = "89abcdef0123456789abcdef0123456789abcdef"
	examplePR   = 1
	exampleRun  = 1
	checkName   = "test"
)

// notFound names the argument whose target is not in the example.
type notFound string

func (field notFound) Error() string { return string(field) + " not found in example" }

// outsideLimit names an argument that only the example rejects.
type outsideLimit string

func (field outsideLimit) Error() string { return string(field) + " is outside the example's limits" }

var errUnknownCursor = errors.New("the example has no such cursor")

type lanesInput struct {
	Repository string `json:"repository,omitempty" jsonschema:"Repository alias. Omit it to include every visible repository."`
	Holder     string `json:"holder,omitempty" jsonschema:"Filter by lease holder: self, other, or none."`
	Compact    bool   `json:"compact,omitempty" jsonschema:"Omit workspace paths."`
}

type ciInput struct {
	pullInput
	Compact         bool  `json:"compact,omitempty" jsonschema:"Omit passed/skipped checks and excerpts."`
	IncludeExcerpts *bool `json:"include_excerpts,omitempty" jsonschema:"Set false to omit failure log excerpts."`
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
	return contract.CheckSummary{Revision: rev, Conclusion: contract.ConclusionSuccess}, err
}

// ExampleStatus lets the benchmark time the same synthetic read without MCP.
func ExampleStatus(ctx context.Context, number int64) (contract.CheckSummary, error) {
	return status(ctx, pullInput{PullRequest: number})
}

func lanes(ctx context.Context, in lanesInput) (contract.LaneList, error) {
	if in.Repository != "" && in.Repository != exampleRepo {
		return contract.LaneList{}, notFound("repository")
	}
	list := []contract.Lane{{
		Handle: "example", Repository: exampleRepo, Base: exampleBase, CreatedAt: "2026-01-01T00:00:00Z", Holder: contract.HolderNone,
		PullRequest: examplePR, Head: exampleHead,
	}}
	if in.Holder != "" && list[0].Holder != in.Holder {
		list = []contract.Lane{}
	}
	if in.Compact && len(list) > 0 {
		list[0].Path = ""
	}
	return contract.LaneList{Synthetic: true, Repositories: []string{exampleRepo}, Lanes: list}, ctx.Err()
}

func requirements(ctx context.Context, in pullInput) (contract.RequiredChecks, error) {
	rev, err := in.resolve(ctx)
	return contract.RequiredChecks{Revision: rev, Checks: []contract.RequiredCheck{{Name: checkName}}}, err
}

func workflow(ctx context.Context, in pullInput) (contract.PullState, error) {
	rev, err := in.resolve(ctx)
	return contract.PullState{Revision: rev, State: contract.StateOpen}, err
}

func ci(ctx context.Context, in ciInput) (contract.CheckList, error) {
	rev, err := in.resolve(ctx)
	checks := []contract.Check{{Name: checkName, RunID: exampleRun, Attempt: 1, Conclusion: contract.ConclusionSuccess}}
	if in.Compact {
		checks = []contract.Check{}
	} else if in.IncludeExcerpts != nil && !*in.IncludeExcerpts {
		checks[0].Excerpt = ""
	}
	return contract.CheckList{Revision: rev, Checks: checks}, err
}

type waitInput struct {
	pullInput
	After     int64  `json:"after" jsonschema:"Last cursor for this head, or 0 to start."`
	TimeoutMS int    `json:"timeout_ms" jsonschema:"Max wait in ms (1-7200000); backend may cap lower."`
	Until     string `json:"until,omitempty" jsonschema:"Omit for next CI completion; settled for author/maintainer action."`
}

func waitEvent(ctx context.Context, in waitInput) (contract.Event, error) {
	rev, err := in.resolve(ctx)
	if err != nil {
		return contract.Event{}, err
	}
	if in.After < 0 || in.After > 1 {
		return contract.Event{}, errUnknownCursor
	}
	if in.TimeoutMS < 1 || in.TimeoutMS > 30000 {
		return contract.Event{}, outsideLimit("timeout_ms")
	}
	if in.After == 0 && in.Until == "" {
		return contract.Event{Revision: rev, RunID: exampleRun, Attempt: 1, Cursor: 1, Event: contract.EventCompleted}, nil
	}
	// The fixture has no second event and does not say what its pull request needs,
	// so a wait until it is settled also ends in a timeout. Cancellation is not a timeout observation.
	timer := time.NewTimer(time.Duration(in.TimeoutMS) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return contract.Event{}, ctx.Err()
	case <-timer.C:
		return contract.Event{Revision: rev, Cursor: in.After, Event: contract.EventTimeout}, ctx.Err()
	}
}
