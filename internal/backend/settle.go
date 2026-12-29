package backend

import (
	"context"
	"errors"
	"os/exec"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

var errStore = errors.New("cannot store the record of the publication")

// settleRecord compares the last publication with Git. Of an unfinished one it stores
// what is left, and returns that and whether it stays unfinished. A closed one
// is returned as it is. With keep, so is one whose commit HEAD does not have: the
// record can be the last thing that names it.
func settleRecord(ctx context.Context, turn *workspace.Publication, repo gitcmd.Repo, d publish.Delivery,
	tip string, keep bool) (publish.Outcome, *workspace.Pending, bool, error) {
	record, unfinished := turn.Record()
	outcome, next, err := publish.Settle(ctx, repo, d, record, tip)
	if err != nil || !unfinished {
		return outcome, record, unfinished, err
	}
	// The record below an unfinished one is closed, see workspace.Pending.
	same := next != nil && next.Commit == record.Commit
	if keep && !same && record.Commit != "" {
		return outcome, record, true, nil
	}
	unfinished = same && (outcome == publish.Unpushed || outcome == publish.Unproven || outcome == publish.Unreadable)
	if turn.Store(next, unfinished) != nil {
		err = errStore
	}
	return outcome, next, unfinished, err
}

// settleFirst settles an unfinished publication before a claim or a preview reports.
// It never pushes and makes no commit. It takes at most tipLimit, and it never
// fails the request: what it cannot prove stays unfinished, and so does a commit that
// HEAD does not have any more. Without an unfinished publication it does nothing. It reads the forge before it takes the lock of the
// workspace, so a slow forge stops no other request.
//
// read says that it has read the remote branch, and tip is the result. closed
// says that the publication is not unfinished any more.
func settleFirst(ctx context.Context, cfg *config.Config, repository config.Repository, git *gitcmd.Runner,
	view *workspace.View) (tip string, read, closed bool) {
	if !view.Unfinished() || cfg.Forge == nil {
		return "", false, false
	}
	ctx, cancel := context.WithTimeout(ctx, getTipLimit(ctx))
	defer cancel()
	worktree, err := view.Worktree()
	if err != nil {
		return "", false, false
	}
	tip, remote := remoteTip(ctx, cfg, repository, git, view)
	if tip == "" {
		return "", true, false
	}
	d := publish.Delivery{Hooks: hook.Runner{Git: git, Repo: view.Clone.Dir}, Remote: remote,
		Branch: workspace.Branch(view.Handle)}
	if contract.IsCommit(tip) && d.Fetch(ctx, tip) != nil {
		tellCtx(ctx, "cannot read the remote branch")
		return tip, true, false
	}
	turn, err := view.Settling()
	if err != nil {
		tellCtx(ctx, "cannot settle the publication")
	}
	if turn == nil {
		return tip, true, false
	}
	defer turn.Close()
	_, _, unfinished, err := settleRecord(ctx, turn, worktree, d, tip, true)
	if err != nil {
		tellCtx(ctx, "cannot settle the publication")
		return tip, true, false
	}
	return tip, true, !unfinished
}

// settleClaimed is settleFirst for a claim, which has made the connection the holder
// already. The lease counts from the end of the claim, so it is renewed again.
func settleClaimed(ctx context.Context, cfg *config.Config, session, handle string) (closed bool) {
	if !cfg.HasWorkspaceDir() {
		return false
	}
	view, err := workspace.LookIn(cfg.StateDir, workspaceRoots(cfg), cfg.Principal, handle)
	if err != nil {
		return false
	}
	repository, missing := find(cfg, view.Repository)
	if missing != nil {
		return false
	}
	path, err := exec.LookPath("git")
	if err != nil {
		tellCtx(ctx, "cannot find git")
		return false
	}
	git, err := gitcmd.New(path)
	if err != nil {
		tellCtx(ctx, "cannot run git")
		return false
	}
	_, _, closed = settleFirst(ctx, cfg, repository, git, view)
	if view.Renew(session) != nil {
		tellCtx(ctx, "the lease of the workspace is not renewed") // The first one holds.
	}
	return closed
}
