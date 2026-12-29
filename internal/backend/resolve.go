package backend

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

func resolve(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.ResolveRequest) contract.Response {
		res := underLock(ctx, cfg, req, contract.OpResolve, r.Handle, workspace.BeginRefreshIn,
			func(p *publisher) contract.Response { return p.resolve(ctx, r) })
		res.Version = r.Version // Resolve compares it with the request.
		return res
	}
	return contract.Resolve(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

// heldText is for each other write.
const heldText = "The workspace holds a merge with conflicts. End it first: call resolve with complete or abort."

// resolve ends the merge that a refresh holds.
func (p *publisher) resolve(ctx context.Context, r contract.ResolveRequest) contract.Response {
	m := p.turn.Merging()
	if m == nil || m.Conflicts == nil {
		return unmet("No merge is held.")
	}
	if r.Step == contract.StepAbort {
		return p.abort(ctx, *m)
	}
	return p.complete(ctx, *m, r.Keep)
}

// complete commits the merge as the files have it, and delivers it as a refresh
// does. Each refusal comes before the first change.
func (p *publisher) complete(ctx context.Context, m workspace.Merging, keep []string) contract.Response {
	s, stopped := p.settle(ctx)
	if stopped != nil {
		return *stopped
	}
	pull, stopped := p.publishedPull(ctx, s)
	if stopped != nil {
		return *stopped
	}
	paths, same, err := p.turn.Held(ctx, s.git)
	if err != nil {
		return notMovedCtx(ctx, err)
	}
	if p.delivery.Target != m.Base {
		return stale("handle") // A refresh says what to do.
	}
	if stopped := p.overtaken(ctx, s, m); stopped != nil {
		return *stopped
	}
	repo, err := p.turn.View.Worktree()
	if err != nil {
		return refusedPreview(ctx, err)
	}
	who := p.identity()
	commit, problems, err := publish.Conclude(ctx, s.git, repo, publish.Resolution{Head: m.Head, Base: m.Base,
		Tree: m.Tree, Paths: paths, Same: same, Conflicts: m.Conflicts, Keep: keep}, who, who)
	var refused workspace.Refusal
	switch {
	case errors.As(err, &refused), errors.Is(err, publish.ErrStale):
		return unmet(err.Error())
	case err != nil: // It can name a path.
		return refuseCtx(ctx, "cannot make the merge commit")
	case len(problems) > 0:
		res := unmet(problems[0])
		for _, message := range problems[1:] {
			*res.Problems = append(*res.Problems, (*unmet(message).Problems)...)
		}
		return res
	}
	move := m
	move.Commit = commit
	return p.bring(ctx, s, pull, m.Head, move, false)
}

// overtaken refuses if the remote branch has commits that the held merge does
// not have.
func (p *publisher) overtaken(ctx context.Context, s settled, m workspace.Merging) *contract.Response {
	if s.tip == contract.TipAbsent || s.tip == m.Head {
		return nil
	}
	if err := p.delivery.Fetch(ctx, s.tip); err != nil {
		res := refuseCtx(ctx, "cannot compare the workspace with the remote branch")
		return &res
	}
	below, err := p.delivery.Below(ctx, s.tip, m.Head)
	res := unmet("The remote branch has commits that the held merge does not have. " +
		"Call resolve with abort, then refresh again.")
	if err != nil {
		res = refuseCtx(ctx, "cannot compare the workspace with the remote branch")
	} else if below {
		return nil
	}
	return &res
}

// abort needs nothing from the forge.
func (p *publisher) abort(ctx context.Context, m workspace.Merging) contract.Response {
	git, err := newGit()
	if err != nil {
		return refuseCtx(ctx, err.Error())
	}
	if err := p.turn.Abort(ctx, git); err != nil {
		return notMovedCtx(ctx, err)
	}
	return contract.Response{Outcome: contract.OK, Data: contract.Refreshed{Repository: p.turn.View.Repository,
		Handle: p.req.Handle, Base: m.Base, Head: m.Head, State: contract.RefreshAborted}}
}
