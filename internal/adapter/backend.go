package adapter

import (
	"context"
	"errors"

	"github.com/mikomiel/pr-guard/internal/contract"
)

func (observation) Operation() contract.Operation { return contract.Status }
func (listing) Operation() contract.Operation     { return contract.Lanes }
func (preview) Operation() contract.Operation     { return contract.PublishRequirements }
func (pullState) Operation() contract.Operation   { return contract.WorkflowStatus }
func (checkResult) Operation() contract.Operation { return contract.CIStatus }
func (event) Operation() contract.Operation       { return contract.WaitEvent }

// Example handles validated reads using only the immutable synthetic fixture.
func Example(ctx context.Context, r contract.Request) contract.Response {
	res := contract.Response{Version: r.Version, Outcome: contract.Invalid}
	if r.Version != contract.Version {
		return res
	}
	in := pullInput{PullRequest: r.PullRequest}
	var err error
	switch r.Operation {
	case contract.Status:
		res.Data, err = status(ctx, in)
	case contract.Lanes:
		res.Data, err = lanes(ctx, struct{}{})
	case contract.PublishRequirements:
		res.Data, err = requirements(ctx, in)
	case contract.WorkflowStatus:
		res.Data, err = workflow(ctx, in)
	case contract.CIStatus:
		res.Data, err = ci(ctx, in)
	case contract.WaitEvent:
		res.Data, err = waitEvent(ctx, waitInput{pullInput: in, After: r.After, TimeoutMS: r.TimeoutMS})
	default:
		return res
	}
	if err == nil {
		res.Outcome = contract.OK
		return res
	}
	res.Data = nil
	res.Outcome = contract.Refused
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		res.Outcome = contract.Canceled
	}
	return res
}
