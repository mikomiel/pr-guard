package backend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

type hooksKey struct{}

// hooks overrides package-level backend globals for one call tree.
type hooks struct {
	diagnostics  io.Writer
	publishStep  func(string)
	afterCommit  func(context.Context) context.Context
	openReader   func(kind, address, token string) (forge.Reader, error)
	cloneURL     func(forgeURL, repository string) string
	tipLimit     time.Duration
	readLimit    time.Duration
	runLimit     time.Duration
	pollInterval time.Duration
}

// withHooks merges non-nil and non-zero fields of h over any hooks on ctx.
func withHooks(ctx context.Context, h hooks) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	merged := ctxHooks(ctx)
	if h.diagnostics != nil {
		merged.diagnostics = h.diagnostics
	}
	if h.publishStep != nil {
		merged.publishStep = h.publishStep
	}
	if h.afterCommit != nil {
		merged.afterCommit = h.afterCommit
	}
	if h.openReader != nil {
		merged.openReader = h.openReader
	}
	if h.cloneURL != nil {
		merged.cloneURL = h.cloneURL
	}
	if h.tipLimit != 0 {
		merged.tipLimit = h.tipLimit
	}
	if h.readLimit != 0 {
		merged.readLimit = h.readLimit
	}
	if h.runLimit != 0 {
		merged.runLimit = h.runLimit
	}
	if h.pollInterval != 0 {
		merged.pollInterval = h.pollInterval
	}
	return context.WithValue(ctx, hooksKey{}, merged)
}

func ctxHooks(ctx context.Context) hooks {
	if ctx == nil {
		return hooks{}
	}
	h, _ := ctx.Value(hooksKey{}).(hooks)
	return h
}

func getDiagnostics(ctx context.Context) io.Writer {
	if w := ctxHooks(ctx).diagnostics; w != nil {
		return w
	}
	return diagnostics
}

func tellCtx(ctx context.Context, cause string) {
	fmt.Fprintln(getDiagnostics(ctx), "pr-guard: backend:", cause)
}

func refuseCtx(ctx context.Context, cause string) contract.Response {
	tellCtx(ctx, cause)
	return unavailable
}

func answerCtx(ctx context.Context, data contract.Payload, err error) contract.Response {
	refused := func(reason contract.Reason, field string, problem ...contract.ProblemEntry) contract.Response {
		res := contract.Response{Outcome: contract.Refused, Reason: reason, Field: field}
		if problem != nil {
			res.Problems = &problem
		}
		return res
	}
	var rewritten *workspace.RewrittenError
	switch {
	case err == nil:
		return contract.Response{Outcome: contract.OK, Data: data}
	case errors.Is(err, workspace.ErrUnresolved), errors.Is(err, workspace.ErrUncertain):
		refuseCtx(ctx, err.Error())
		return contract.Response{Outcome: contract.Uncertain}
	case errors.As(err, &rewritten):
		return refused(contract.RequirementsNotMet, "", contract.ProblemEntry{Message: rewritten.Error() + ". The operator must deal with it."})
	case errors.Is(err, workspace.ErrStaleBase):
		return refused(contract.StaleRevision, "base")
	case errors.Is(err, workspace.ErrLimit):
		return refused(contract.RequirementsNotMet, "", contract.ProblemEntry{Field: "repository",
			Message: "The repository has as many workspaces as max_workspaces allows. Retire a workspace that is no longer needed, or ask the operator."})
	case errors.Is(err, workspace.ErrUnknown):
		return refused(contract.UnknownWorkspace, "")
	case errors.Is(err, workspace.ErrHeld):
		return refused(contract.Held, "")
	case err == store.ErrBusy: // Not the wait for a lock that ran out of time.
		return refused(contract.Busy, "")
	}
	return refuseCtx(ctx, err.Error()) // The errors of workspace hold nothing private.
}

func callPublishStep(ctx context.Context, name string) {
	if fn := ctxHooks(ctx).publishStep; fn != nil {
		fn(name)
		return
	}
	publishStep(name)
}

func callAfterCommit(ctx context.Context) context.Context {
	if fn := ctxHooks(ctx).afterCommit; fn != nil {
		return fn(ctx)
	}
	return afterCommit(ctx)
}

func openReaderCtx(ctx context.Context, kind, address, token string) (forge.Reader, error) {
	if fn := ctxHooks(ctx).openReader; fn != nil {
		return fn(kind, address, token)
	}
	return open.Reader(kind, address, token)
}

func cloneURLCtx(ctx context.Context, forgeURL, repository string) string {
	if fn := ctxHooks(ctx).cloneURL; fn != nil {
		return fn(forgeURL, repository)
	}
	return workspace.CloneURL(forgeURL, repository)
}

func getTipLimit(ctx context.Context) time.Duration {
	if d := ctxHooks(ctx).tipLimit; d != 0 {
		return d
	}
	return tipLimit
}

func getReadLimit(ctx context.Context) time.Duration {
	if d := ctxHooks(ctx).readLimit; d != 0 {
		return d
	}
	return readLimit
}

func getRunLimit(ctx context.Context) time.Duration {
	if d := ctxHooks(ctx).runLimit; d != 0 {
		return d
	}
	return runLimit
}

func getPollInterval(ctx context.Context) time.Duration {
	if d := ctxHooks(ctx).pollInterval; d != 0 {
		return d
	}
	return pollInterval
}
