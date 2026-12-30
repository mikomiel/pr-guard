package adapter

import (
	"context"
	"errors"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// Example handles validated reads using only the immutable synthetic fixture.
func Example(ctx context.Context, r contract.Request) contract.Response {
	res := contract.Response{Version: r.Version, Outcome: contract.Invalid}
	if r.Version != contract.Version {
		return res
	}
	in := pullInput{Repository: r.Repository, PullRequest: r.PullRequest}
	var err error
	switch r.Operation {
	case contract.Status:
		res.Data, err = status(ctx, in)
	case contract.Lanes:
		res.Data, err = lanes(ctx, lanesInput{Repository: r.Repository, Holder: r.Holder, Compact: r.Compact})
	case contract.PublishRequirements:
		res.Data, err = requirements(ctx, in)
	case contract.WorkflowStatus:
		res.Data, err = workflow(ctx, in)
	case contract.CIStatus:
		res.Data, err = ci(ctx, ciInput{pullInput: in, Compact: r.Compact, IncludeExcerpts: r.IncludeExcerpts})
	case contract.WaitEvent:
		res.Data, err = waitEvent(ctx, waitInput{pullInput: in, After: r.After, TimeoutMS: r.TimeoutMS, Until: r.Until})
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
	} else if field, ok := errors.AsType[notFound](err); ok {
		res.Reason, res.Field = contract.NotFound, string(field)
	} else if errors.Is(err, errUnknownCursor) {
		res.Reason, res.Field = contract.UnknownCursor, "after"
	} else if field, ok := errors.AsType[outsideLimit](err); ok {
		res.Outcome, res.Reason, res.Field = contract.Invalid, contract.InvalidValue, string(field)
	}
	return res
}
