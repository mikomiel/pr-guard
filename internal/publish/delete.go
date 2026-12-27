package publish

import (
	"context"
	"errors"
	"strings"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// Refusals of DeleteBranch. The branch has not changed.
const (
	ErrNotDeleted = workspace.Refusal("the forge refused to delete the remote branch")
	errTarget     = workspace.Refusal("pr-guard never deletes the target branch")
)

var (
	errDelete  = errors.New("a deletion needs an expected tip, a branch and a write token, and no commit")
	errDeleted = errors.New("it is unknown whether the remote branch was deleted")
)

// DeleteBranch deletes the branch of d if it is at d.Expected, a commit that the
// caller has proven to be in the target branch. It sends no commit, so it cannot
// create or update a branch. The caller has read the pull requests just before.
//
// Without an error, the branch is gone and the tip is contract.TipAbsent, or it stays
// at the returned other tip. With a workspace.Refusal it stays at d.Expected. After
// any other error that is not known, and a repeat is safe.
func DeleteBranch(ctx context.Context, d Delivery) (string, error) {
	// Forgejo can store its branches on a disk that ignores case.
	if strings.EqualFold(d.Branch, d.Remote.Branch) {
		return d.Expected, errTarget
	}
	if !d.Remote.Valid() || !config.IsBranch(d.Branch) || !fullID(d.Expected) || d.Commit != "" {
		return "", errDelete
	}
	tip, shadowed, err := d.read(ctx)
	switch {
	case err != nil:
		return "", workspace.Hide(ctx, errRead, err)
	case tip != d.Expected:
		return tip, nil
	case shadowed: // Git could delete the other ref.
		return tip, ErrShadowed
	// Git would report this without a status for the branch.
	case d.Remote.PushDenied(ctx, readLimit):
		return tip, ErrNotDeleted
	case short(ctx, pushLimit+readLimit):
		return "", errors.New("not enough time is left to delete the remote branch")
	}
	// The empty source deletes. With the lease, Git and the server take it only
	// for a branch at the expected commit.
	out, _ := d.git(ctx, gitcmd.Command{Env: d.once(), Limit: pushLimit, Keep: d.Hooks.Keep,
		Args: []string{"push", "--porcelain", "--force-with-lease=" + d.ref() + ":" + d.Expected, d.Remote.URL, ":" + d.ref()}})
	switch tip, _, err = d.read(ctx); { // As after Push, only a read proves the end.
	case err != nil:
		return "", errDeleted
	case tip != d.Expected:
		return tip, nil
	case d.rejected(out):
		return tip, ErrNotDeleted
	}
	return "", errDeleted
}
