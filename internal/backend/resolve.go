package backend

import (
	"context"
	"encoding/json"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

func resolve(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.ResolveRequest) contract.Response {
		res := underLock(cfg, req.Session, contract.OpResolve, r.Handle, workspace.BeginRefresh,
			func(p *publisher) contract.Response { return p.resolve(ctx, r) })
		res.Version = r.Version // Resolve compares it with the request.
		return res
	}
	return contract.Resolve(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

// heldText is for each other write.
const heldText = "The workspace holds a merge with conflicts. End it first: call resolve with abort."

// resolve ends the merge that a refresh holds.
func (p *publisher) resolve(ctx context.Context, r contract.ResolveRequest) contract.Response {
	m := p.turn.Merging()
	if m == nil || m.Conflicts == nil {
		return unmet("No merge is held.")
	}
	if r.Step != contract.StepAbort {
		return refuse("the built-in backend cannot complete a merge yet")
	}
	return p.abort(ctx, *m)
}

// abort needs nothing from the forge.
func (p *publisher) abort(ctx context.Context, m workspace.Merging) contract.Response {
	git, err := newGit()
	if err != nil {
		return refuse(err.Error())
	}
	if err := p.turn.Abort(ctx, git); err != nil {
		return notMoved(err)
	}
	return contract.Response{Outcome: contract.OK, Data: contract.Refreshed{Repository: p.turn.View.Repository,
		Handle: p.req.Handle, Base: m.Base, Head: m.Head, State: contract.RefreshAborted}}
}
