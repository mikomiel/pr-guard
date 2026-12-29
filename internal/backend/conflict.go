package backend

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sync"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// After a plan that failed, a wait_event makes no other one for this time, so a
// fetch that never ends in time does not run again on every read.
const planPause = 5 * time.Minute

// lastPlan is the last plan of this process, which answers one request. With it,
// a wait_event plans again only for another head or target.
var lastPlan struct {
	mu           sync.Mutex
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
// conflict, planned as refresh does it. handle is a workspace of the pull request,
// or empty when probing cross-host through refs/pull/<number>/head. It changes
// no ref, record or file of a workspace, and only initializes the bare clone in
// state_dir when absent. false also means that it cannot say.
func planConflict(ctx context.Context, cfg *config.Config, repository config.Repository, number int64, head, handle string,
	token secret.Token) bool {
	lastPlan.mu.Lock()
	paused := time.Since(lastPlan.failed) < planPause
	lastPlan.mu.Unlock()
	if paused {
		return false
	}
	// The rest of the read, and the last read of a wait, need time too.
	limit := getTipLimit(ctx)
	if end, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(end)/2)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	conflict, err := plan(ctx, cfg, repository, number, head, handle, token)
	if err != nil {
		tellCtx(ctx, "cannot plan the merge of the target branch")
		lastPlan.mu.Lock()
		lastPlan.failed = time.Now()
		lastPlan.mu.Unlock()
		return false
	}
	return conflict
}

// plan brings lastPlan up to date. It asks the forge for the target branch each
// time, and fetches only commits that the clone does not have.
func plan(ctx context.Context, cfg *config.Config, repository config.Repository, number int64, head, handle string, token secret.Token) (bool, error) {
	git, err := newGit()
	if err != nil {
		return false, err
	}
	clone := workspace.Clone(cfg.StateDir, repository.Alias)
	remote := workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(cfg.Forge.URL, repository.Repository),
		Branch: repository.TargetBranch, Token: token}
	clones, err := store.Open(cfg.StateDir, "clones")
	if err != nil {
		return false, err
	}
	clones.Close()
	cached := func(target string) (bool, bool) {
		lastPlan.mu.Lock()
		defer lastPlan.mu.Unlock()
		if lastPlan.head == head && lastPlan.target == target {
			return lastPlan.conflict, true
		}
		return false, false
	}
	var target string
	switch root, err := store.OpenExistingRoot(clone.Dir); {
	case errors.Is(err, fs.ErrNotExist):
		if clone, target, err = workspace.FetchTarget(ctx, git, cfg.StateDir, remote); err != nil {
			return false, err
		}
		if conflict, hit := cached(target); hit {
			return conflict, nil
		}
	case err != nil:
		return false, err
	default:
		root.Close()
		if target, _, err = remote.Tip(ctx, git, clone, repository.TargetBranch, getTipLimit(ctx)); err != nil {
			return false, err
		}
		if target == contract.TipAbsent {
			return false, errNoTarget
		}
		if conflict, hit := cached(target); hit {
			return conflict, nil
		}
		if err := fetchRef(ctx, git, clone, remote, "refs/heads/"+repository.TargetBranch, target); err != nil {
			return false, err
		}
	}
	headRef := fmt.Sprintf("refs/pull/%d/head", number)
	if handle != "" {
		headRef = "refs/heads/" + workspace.Branch(handle)
	}
	if err := fetchRef(ctx, git, clone, remote, headRef, head); err != nil {
		return false, err
	}
	conflict, err := workspace.Conflicts(ctx, git, clone, head, target)
	if err == nil {
		lastPlan.mu.Lock()
		lastPlan.head, lastPlan.target, lastPlan.conflict = head, target, conflict
		lastPlan.mu.Unlock()
	}
	return conflict, err
}

// fetchRef gets a commit of ref into the clone without writing a local ref.
// So it needs no lock of the clone, unlike workspace.FetchTarget.
func fetchRef(ctx context.Context, git *gitcmd.Runner, clone gitcmd.Repo, remote workspace.Remote, ref, commit string) error {
	return publish.Delivery{Hooks: hook.Runner{Git: git, Repo: clone.Dir}, Remote: remote}.FetchRef(ctx, ref, commit)
}
