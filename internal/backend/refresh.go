package backend

import (
	"context"
	"encoding/json"
	"errors"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// The bytes of file names in one reply, below its limit also when escaped.
const maxPathBytes = 128 << 10

func refresh(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.RefreshRequest) contract.Response {
		res := underLock(ctx, cfg, req, contract.OpRefresh, r.Handle, workspace.BeginRefreshIn,
			func(p *publisher) contract.Response { return p.refresh(ctx) })
		res.Version = r.Version // Refresh compares it with the request.
		return res
	}
	return contract.Refresh(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

// refresh brings the target branch into the workspace, and pushes the result if
// the workspace has a remote branch. A conflict is held in the files of the
// workspace. An interrupted move is finished first. Each refusal comes before the
// first new change, and after an interrupted refresh a repeat goes on from the
// workspace and the remote branch.
func (p *publisher) refresh(ctx context.Context) contract.Response {
	s, stopped := p.settle(ctx)
	if stopped != nil {
		return *stopped
	}
	view, target, remote := p.turn.View, p.delivery.Target, s.tip != contract.TipAbsent
	// An interrupted move is finished first, also if the pull request has ended.
	// Else the recorded merge would stay for ever. A held merge is with the client,
	// and a stopped abort is finished, so that the merge is planned again.
	if m := p.turn.Merging(); m != nil && m.Aborting {
		if err := p.turn.Abort(ctx, s.git); err != nil {
			return notMovedCtx(ctx, err)
		}
	}
	m := p.turn.Merging()
	resumed := m != nil && !m.Waiting()
	if m != nil && !(m.Waiting() && m.Held && m.Next == nil) {
		if err := p.turn.Resume(ctx, s.git); err != nil {
			return notMovedCtx(ctx, err)
		}
	}
	// Before the first new change: it does not depend on HEAD.
	pull, stopped := p.publishedPull(ctx, s)
	if stopped != nil {
		return *stopped
	}
	if m := p.turn.Merging(); m.Waiting() {
		return p.stillResolving(ctx, s, pull, *m)
	}
	state, err := view.State(ctx, s.git, s.tip)
	if err != nil {
		return refusedPreview(ctx, err)
	}
	head := state.Head
	if !view.Own(head, s.record) {
		return refusedPreview(ctx, workspace.ErrOtherHead)
	}
	if remote && len(state.Changes) > 0 {
		return refusal(contract.LocalChanges, "",
			"The workspace has a remote branch and uncommitted changes. Publish them first.")
	}

	// start is the remote tip if it only has more commits.
	start := head
	if remote && s.tip != head {
		behind, err := p.delivery.Below(ctx, head, s.tip)
		if err != nil {
			return refuseCtx(ctx, "cannot fetch the remote branch")
		}
		if behind {
			start = s.tip
		} else if ahead, err := workspace.IsAncestor(ctx, s.git, view.Clone.Dir, s.tip, head); err != nil {
			return refuseCtx(ctx, "cannot compare the workspace with the remote branch")
		} else if !ahead {
			return unmet("The workspace and its remote branch both have commits that the other does not have. " +
				"Prepare a new workspace and copy the changes into it.")
		}
	}
	// A closed record was pushed once. A branch that lost it stays without it.
	if remote && s.record != nil && !s.unfinished && s.outcome == publish.Unpushed {
		return unmet("The remote branch no longer has the published commit. " +
			"Prepare a new workspace and copy the changes into it.")
	}
	who := p.identity()
	move, err := p.turn.PlanMerge(ctx, s.git, head, start, target, publish.Env(who, who))
	var blocked *workspace.InTheWayError
	switch {
	case errors.As(err, &blocked):
		return p.inTheWayCtx(ctx, head, blocked)
	case err != nil:
		return refusedPreview(ctx, err)
	case move.Waiting():
		return p.hold(ctx, s, pull, start, move)
	}

	return p.bring(ctx, s, pull, head, move, resumed)
}

// bring moves the workspace from head as planned and pushes the result, if the
// workspace has a remote branch.
func (p *publisher) bring(ctx context.Context, s settled, pull int64, head string, move workspace.Merging,
	resumed bool) contract.Response {
	remote, target := s.tip != contract.TipAbsent, p.delivery.Target
	var blocked *workspace.InTheWayError
	// The checks run before the workspace moves, so that a refusal changes nothing.
	push := remote && move.Commit != s.tip
	move.Send = push
	var delivery publish.Delivery
	if push {
		switch {
		case p.shadowed:
			return notSent(ctx, publish.ErrShadowed)
		case p.cfg.Forge.WriteToken == nil:
			return refuseCtx(ctx, "refresh needs forge.write_token to push")
		}
		if _, err := p.writer(ctx); err != nil {
			return refuseCtx(ctx, err.Error())
		}
		p.setHookContext(p.clientFor(s.record), recordInputs(s.record))
		delivery = p.delivery
		delivery.Commit, delivery.Expected = move.Commit, s.tip
		verdict, err := publish.Judge(ctx, delivery)
		if err != nil {
			res := notSent(ctx, err)
			// The commit is in the workspace already, so a repeat gets the same.
			if res.Reason == contract.RequirementsNotMet && p.turn.Unpushed() == head {
				*res.Problems = append(*res.Problems, contract.ProblemEntry{
					Message: "If the check refuses it each time, prepare a new workspace and copy your changes into it."})
			}
			return res
		}
		delivery.Judged = verdict
	}
	if err := p.turn.Merge(ctx, s.git, move); err != nil {
		if errors.As(err, &blocked) {
			return p.inTheWayCtx(ctx, head, blocked)
		}
		return notMovedCtx(ctx, err)
	}
	callPublishStep(ctx, "merged")

	moved := resumed || move.Commit != head
	result := contract.RefreshCurrent
	if moved {
		result = contract.RefreshUpdated
	}
	if !push {
		if pull != 0 {
			p.turn.Pull(pull, move.Commit) // Others can have moved the branch.
		}
		// An earlier push can have left the description behind.
		return p.redescribed(ctx, s.record, pull, target, move.Commit,
			p.refreshed(contract.OK, result, move.Commit, nil))
	}
	// Before the push, so that a repeat knows of the missing write.
	if p.text != nil && s.record != nil {
		s.record.Undescribed = true
		if p.turn.Store(s.record, s.unfinished) != nil {
			return p.refreshed(contract.Uncertain, result, move.Commit, nil)
		}
	}
	tip, err := publish.Push(ctx, delivery)
	callPublishStep(ctx, "pushed")
	if err != nil {
		tellCtx(ctx, err.Error())
		switch {
		// Its own text sends to publish, which cannot push the result of a refresh.
		case !moved && (errors.Is(err, publish.ErrRefused) || errors.Is(err, publish.ErrDenied)):
			return unmet("The forge refused the push, and nothing was sent. " +
				"Check the branch protection and forge.write_token, then call refresh again.")
		case !moved && errors.Is(err, publish.ErrMoved):
			return refuseCtx(ctx, "the remote branch has moved, call refresh again")
		case !moved && !errors.Is(err, publish.ErrUnknown):
			return notSent(ctx, err)
		}
		return p.refreshed(contract.Uncertain, result, move.Commit, nil)
	}
	// The remote branch has the commit of an unfinished publication too.
	if s.unfinished && p.turn.Store(s.record, false) != nil || p.turn.ClearUnpushed() != nil {
		return p.refreshed(contract.Uncertain, contract.RefreshUpdated, move.Commit, nil)
	}
	if pull != 0 {
		p.turn.Pull(pull, tip)
	}
	return p.redescribed(ctx, s.record, pull, target, tip,
		p.refreshed(contract.OK, contract.RefreshUpdated, move.Commit, nil))
}

// hold takes over start, the commits of the remote branch, and then holds the
// merge with its conflicts.
func (p *publisher) hold(ctx context.Context, s settled, pull int64, start string, m workspace.Merging) contract.Response {
	moves := []workspace.Merging{m}
	if start != m.Head {
		moves = []workspace.Merging{{Head: m.Head, Commit: start, Base: p.turn.View.Base}, m}
		moves[1].Head = start
	}
	for i, move := range moves {
		if err := p.turn.Merge(ctx, s.git, move); err != nil {
			var blocked *workspace.InTheWayError
			switch {
			case i > 0: // The first move has changed the workspace.
				tellCtx(ctx, "the merge has no confirmed end")
				return contract.Response{Outcome: contract.Uncertain}
			case errors.As(err, &blocked):
				return p.inTheWayCtx(ctx, m.Head, blocked)
			}
			return notMovedCtx(ctx, err)
		}
	}
	callPublishStep(ctx, "held")
	return p.resolving(ctx, s, pull, moves[len(moves)-1])
}

// stillResolving returns the merge that the workspace holds. If the target
// branch has moved, it first moves the merge there. A commit that was made on top
// of it is refused.
func (p *publisher) stillResolving(ctx context.Context, s settled, pull int64, m workspace.Merging) contract.Response {
	var err error
	if p.delivery.Target == m.Base {
		err = p.turn.Resume(ctx, s.git)
	} else if stopped := p.overtaken(ctx, s, m); stopped != nil {
		return *stopped
	} else {
		err = p.turn.MoveHeld(ctx, s.git, p.delivery.Target)
	}
	if err != nil {
		return notMovedCtx(ctx, err)
	}
	return p.resolving(ctx, s, pull, *p.turn.Merging())
}

// resolving answers for a held merge, which is ok. So a description that an
// earlier push has left behind is written first. That would close the record of
// an unfinished publication.
func (p *publisher) resolving(ctx context.Context, s settled, pull int64, m workspace.Merging) contract.Response {
	if pull != 0 {
		p.turn.Pull(pull, s.tip) // It can be newer than the recorded one.
	}
	res := p.refreshed(contract.OK, contract.RefreshResolving, m.Head, m.Conflicts)
	if s.unfinished {
		return res
	}
	return p.redescribed(ctx, s.record, pull, p.turn.View.Base, s.tip, res)
}

// redescribed ends a refresh with res. It writes the description of the pull
// request for tip, the head of the remote branch, if the text command still has
// to. A missing write makes res uncertain. Without a record, pr-guard does not
// have the texts of the request, so the description stays.
func (p *publisher) redescribed(ctx context.Context, record *workspace.Pending, pull int64, base, tip string,
	res contract.Response) contract.Response {
	if p.undescribed(record) {
		body, err := p.description(ctx, record, base, tip, p.pull)
		if err == nil && body == "" {
			record.Undescribed = false
			err = p.turn.Store(record, false)
		} else if err == nil {
			err = p.describe(ctx, record, pull, tip, body)
		}
		if err != nil {
			tellCtx(ctx, err.Error())
			res.Outcome = contract.Uncertain
		}
	}
	return res
}

// publishedPull refuses a workspace whose pull request has ended or whose
// publication has none yet. It returns the number of the open one, or 0.
func (p *publisher) publishedPull(ctx context.Context, s settled) (int64, *contract.Response) {
	stop := func(res contract.Response) (int64, *contract.Response) { return 0, &res }
	if s.record == nil && s.tip == contract.TipAbsent {
		return 0, nil
	}
	pulls, err := p.pulls(ctx)
	if err != nil {
		return stop(refuseCtx(ctx, "cannot read from the forge"))
	}
	commit := ""
	if s.record != nil {
		commit = s.record.Commit
	}
	head := s.tip
	if head == contract.TipAbsent {
		head = commit
	}
	open, closed := publish.Matching(pulls, commit, head, p.turn.PullRequest())
	if closed && len(open) == 0 {
		return stop(closedPull())
	}
	if s.record != nil {
		landed, err := workspace.IsAncestor(ctx, s.git, p.turn.View.Clone.Dir, commit, p.delivery.Target)
		switch {
		case err != nil:
			return stop(refuseCtx(ctx, "cannot compare the commit with the target branch"))
		case landed:
			return stop(closedPull())
		// Without a remote branch, its own commit allows no merge.
		case len(open) == 0 || s.tip == contract.TipAbsent:
			return stop(unmet("The pull request of the publication is not confirmed. " +
				"Finish it first: call publish with empty paths."))
		}
	}
	// Describe could not choose between them after the push.
	if p.text != nil && s.record != nil && len(open) > 1 {
		return stop(ambiguous())
	}
	p.pull = singlePull(open)
	return number(open), nil
}

func number(open []forge.Pull) int64 {
	if len(open) != 1 {
		return 0
	}
	return open[0].Number
}

// notMoved is for an error of a move of the workspace.
func notMoved(err error) contract.Response {
	return notMovedCtx(nil, err)
}

func notMovedCtx(ctx context.Context, err error) contract.Response {
	var blocked *workspace.InTheWayError
	var outside workspace.OutsideError
	var edited workspace.EditedError
	var refused workspace.Refusal
	switch {
	case errors.As(err, &outside):
		return refusal(contract.LocalChanges, "", outside.Error()+". Undo or move that change.")
	case errors.As(err, &blocked):
		return refusal(contract.LocalChanges, "", blocked.Error()+". Move or delete them.")
	case errors.As(err, &edited):
		return refusal(contract.LocalChanges, "", edited.Error()+". Save your change and undo it.")
	case errors.Is(err, workspace.ErrMergeUnresolved):
		tellCtx(ctx, err.Error())
		return refusal(contract.Unresolved, "", err.Error())
	case errors.As(err, &refused), errors.Is(err, gitcmd.ErrIndexLocked):
		return refusedPreview(ctx, err)
	}
	tellCtx(ctx, "the merge has no confirmed end")
	return contract.Response{Outcome: contract.Uncertain}
}

// inTheWay answers for local files that the move would change. With a change of
// a tracked file it is a conflict, as in the contract.
func (p *publisher) inTheWay(head string, blocked *workspace.InTheWayError) contract.Response {
	return p.inTheWayCtx(nil, head, blocked)
}

func (p *publisher) inTheWayCtx(ctx context.Context, head string, blocked *workspace.InTheWayError) contract.Response {
	var paths []string
	for _, file := range blocked.Files {
		if contract.IsPath(file.Path) {
			paths = append(paths, file.Path)
		}
	}
	tracked := slices.ContainsFunc(blocked.Files, func(o workspace.Obstacle) bool { return o.Tracked })
	if !tracked || len(paths) != len(blocked.Files) {
		return notMovedCtx(ctx, blocked)
	}
	return p.refreshed(contract.OK, contract.RefreshConflicted, head, paths)
}

func (p *publisher) refreshed(outcome contract.Outcome, state, head string, paths []string) contract.Response {
	data := contract.Refreshed{Repository: p.repository.Alias, Handle: p.req.Handle, Base: p.delivery.Target,
		Head: head, State: state}
	size := 0
	for _, path := range paths {
		if size += len(path); size > maxPathBytes {
			data.Truncated = true
			break
		}
		data.Paths = append(data.Paths, path)
	}
	return contract.Response{Outcome: outcome, Data: data}
}
