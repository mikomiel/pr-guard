package backend

import (
	"context"
	"errors"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// After a plan that failed, a wait_event makes no other one for this time, so a
// fetch that never ends in time does not run again on every read.
const planPause = 5 * time.Minute

// lastPlan is the last plan of this process, which answers one request. With it,
// a wait_event plans again only for another head or target.
var lastPlan struct {
	head, target string
	conflict     bool
	failed       time.Time
}

var errNoTarget = errors.New("the forge has no target branch")

// plannable reports whether a plan can say more than the forge. Forgejo does not
// say why it does not call a pull request mergeable.
func plannable(cfg *config.Config, repository config.Repository, pull forge.Pull) bool {
	return cfg.Forge.Kind == forge.Forgejo && pull.State == contract.StateOpen && !pull.Draft &&
		pull.Conflict == forge.ConflictUnknown && pull.Base == repository.TargetBranch
}

// planConflict reports whether the merge of the target branch into head has a
// conflict, planned as refresh does it. handle is a workspace of the pull request.
// It is part of a read: it takes no lock and changes no ref, record or file of a
// workspace. false also means that it cannot say.
func planConflict(ctx context.Context, cfg *config.Config, repository config.Repository, head, handle string,
	token secret.Token) bool {
	if time.Since(lastPlan.failed) < planPause {
		return false
	}
	// The rest of the read, and the last read of a wait, need time too.
	limit := tipLimit
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := plan(ctx, cfg, repository, head, handle, token); err != nil {
		tell("cannot plan the merge of the target branch")
		lastPlan.failed = time.Now()
		return false
	}
	return lastPlan.conflict
}

// plan brings lastPlan up to date. It asks the forge for the target branch each
// time, and fetches only commits that the clone does not have.
func plan(ctx context.Context, cfg *config.Config, repository config.Repository, head, handle string, token secret.Token) error {
	git, err := newGit()
	if err != nil {
		return err
	}
	clone := workspace.Clone(cfg.StateDir, repository.Alias)
	remote := workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
		Branch: repository.TargetBranch, Token: token}
	target, _, err := remote.Tip(ctx, git, clone, repository.TargetBranch, tipLimit)
	switch {
	case err != nil:
		return err
	case target == contract.TipAbsent:
		return errNoTarget
	case lastPlan.head == head && lastPlan.target == target:
		return nil
	}
	if err := fetchCommit(ctx, git, clone, remote, repository.TargetBranch, target); err != nil {
		return err
	}
	if err := fetchCommit(ctx, git, clone, remote, workspace.Branch(handle), head); err != nil {
		return err
	}
	conflict, err := workspace.Conflicts(ctx, git, clone, head, target)
	if err == nil {
		lastPlan.head, lastPlan.target, lastPlan.conflict = head, target, conflict
	}
	return err
}

// fetchCommit gets a commit of a branch into the clone without a ref. So it needs
// no lock of the clone, unlike workspace.FetchTarget.
func fetchCommit(ctx context.Context, git *gitcmd.Runner, clone gitcmd.Repo, remote workspace.Remote, branch, commit string) error {
	return publish.Delivery{Hooks: hook.Runner{Git: git, Repo: clone.Dir}, Remote: remote, Branch: branch}.Fetch(ctx, commit)
}
