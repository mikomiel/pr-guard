package backend

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

var (
	errPullOpen  = errors.New("the workspace has an open pull request")
	errPullsRead = errors.New("cannot read from the forge")
)

func retire(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.RetireRequest) contract.Response {
		ctx, cancel := context.WithTimeout(ctx, config.WriteLimit)
		defer cancel()
		res := retireRequest(ctx, cfg, req.Session, r)
		res.Version = r.Version // Retire compares it with the request.
		return res
	}
	return contract.Retire(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

// scanFailed says that an archive did not pass the secret scan, or that the scan
// could not run. Its text names a path or a commit and no content.
type scanFailed struct {
	ran  bool
	text string
}

func (s *scanFailed) Error() string { return s.text }

// scan returns the secret scan of a repository for an archive, or nil if it is
// off.
func scan(cfg *config.Config, checks []hook.Check, git *gitcmd.Runner) func(string, *os.File) workspace.Scan {
	return func(clone string, lock *os.File) workspace.Scan {
		at := slices.IndexFunc(checks, func(c hook.Check) bool { return c.Scan })
		if at < 0 {
			return nil
		}
		check := checks[at]
		runner := hook.Runner{Git: git, Repo: clone, Dir: filepath.Join(cfg.StateDir, "checks"), Keep: lock}
		return func(ctx context.Context, files []hook.File, commits []string) error {
			refused := func(what string) error {
				return &scanFailed{true, fmt.Sprintf("check %s, the secret scan, refused %s", check.Name, what)}
			}
			failed := func(err error) error {
				tellCtx(ctx, "the secret scan: "+err.Error())
				return &scanFailed{false, fmt.Sprintf("check %s, the secret scan, could not run", check.Name)}
			}
			if len(files) > 0 {
				run := func(part []hook.File) (hook.Result, error) { return runner.Files(ctx, check, part) }
				if res, err := run(files); err != nil {
					return failed(err)
				} else if !res.Passed {
					if file, found := culprit(files, run); found {
						return refused(fmt.Sprintf("the file %.200q", file.Path))
					}
					return refused("the files together")
				}
			}
			if len(commits) > 0 {
				run := func(part []string) (hook.Result, error) { return runner.Run(ctx, check, part) }
				if res, err := run(commits); err != nil {
					return failed(err)
				} else if !res.Passed {
					if commit, found := culprit(commits, run); found {
						return refused("the commit " + commit)
					}
					return refused("the commits together")
				}
			}
			return nil
		}
	}
}

// culprit halves items that a check has refused, until one is left. found says
// that the check also refuses it alone.
func culprit[T any](items []T, run func([]T) (hook.Result, error)) (item T, found bool) {
	for len(items) > 1 {
		half := items[:len(items)/2]
		res, err := run(half)
		switch {
		case err != nil:
			return item, false
		case res.Passed:
			items = items[len(half):]
		default:
			items = half
		}
	}
	res, err := run(items)
	return items[0], err == nil && !res.Passed
}

// retireRefusal carries a contract refusal produced inside workspace.Guard.Prepare.
type retireRefusal struct{ res contract.Response }

func (retireRefusal) Error() string { return "retire refused" }

// retireRequest needs the write token only when deleting the remote branch of
// landed work.
func retireRequest(ctx context.Context, cfg *config.Config, session string, r contract.RetireRequest) contract.Response {
	if cfg.Forge == nil || cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return refuseCtx(ctx, "retire needs [forge], state_dir, workspace_dir and principal")
	}
	if session == "" {
		return unavailable
	}
	git, err := newGit()
	if err != nil {
		return refuseCtx(ctx, err.Error())
	}
	setup := workspace.Setup{StateDir: cfg.StateDir, Principal: cfg.Principal}
	branch := workspace.Branch(r.Handle)
	guard := workspace.Guard{
		Prepare: func(ctx context.Context, alias string, g *workspace.Guard) (workspace.Setup, error) {
			var none workspace.Setup
			repository, missing := find(cfg, alias)
			if missing != nil {
				return none, retireRefusal{refuseCtx(ctx, "the repository of the workspace is not configured")}
			}
			workDir := cfg.WorkspaceDirFor(repository.Alias)
			if workDir == "" {
				return none, retireRefusal{refuseCtx(ctx, "retire needs [forge], state_dir, workspace_dir and principal")}
			}
			var checks []hook.Check
			if r.Discard != "" { // Only an archive needs the scan.
				var err error
				checks, _, err = hook.Configured(cfg.Checks, repository)
				switch {
				case errors.Is(err, hook.ErrNoScanChoice):
					tellCtx(ctx, err.Error())
					return none, retireRefusal{refusal(contract.BackendUnavailable, "",
						"The repository "+repository.Alias+" has no secret_scan. Ask the operator.")}
				case err != nil:
					return none, retireRefusal{refuseCtx(ctx, err.Error())}
				}
			}
			token, err := secret.Read(ctx, cfg.Forge.Token)
			if err != nil {
				return none, retireRefusal{refuseCtx(ctx, "cannot read the token")}
			}
			reader, err := open.Reader(cfg.Forge.Kind, cfg.Forge.URL, token.Reveal())
			if err != nil {
				return none, retireRefusal{refuseCtx(ctx, "cannot use the forge")}
			}
			// Before the request, which can write a new archive.
			if err := workspace.Expire(cfg.StateDir, cfg.ArchiveAge); err != nil {
				tellCtx(ctx, "cannot remove old archives")
			}
			prepared := workspace.Setup{
				StateDir: cfg.StateDir, WorkspaceDir: workDir, Principal: cfg.Principal,
				ArchiveLimit: cfg.ArchiveLimit, Recreatable: repository.Recreatable,
				Remote: workspace.Remote{
					Alias:  repository.Alias,
					URL:    workspace.CloneURL(cfg.Forge.URL, repository.Repository),
					Branch: repository.TargetBranch,
					Token:  token,
				},
			}
			g.Scan = scan(cfg, checks, git)
			g.Settle = func(ctx context.Context, turn *workspace.Publication, tip string) error {
				repo, err := turn.View.Worktree()
				if err != nil {
					return err
				}
				d := publish.Delivery{Hooks: hook.Runner{Git: git, Repo: turn.View.Clone.Dir, Keep: turn.Lock()},
					Remote: prepared.Remote, Branch: branch}
				_, _, _, err = settleRecord(ctx, turn, repo, d, tip, true)
				if err == nil || errors.Is(err, gitcmd.ErrIndexLocked) || errors.Is(err, errStore) {
					return err
				}
				// The publication stays unfinished, and Retire looks for a proof.
				tellCtx(ctx, "cannot settle the publication")
				return nil
			}
			g.Pulls = func(ctx context.Context) error {
				return noOpenPull(ctx, reader, repository.Repository, branch)
			}
			if repository.DeleteLandedBranch {
				g.Used = func(ctx context.Context) (bool, error) {
					return branchUsed(ctx, reader, repository.Repository, branch)
				}
				g.Delete = func(ctx context.Context, tip string, lock *os.File) (string, error) {
					_, write, err := openWriter(ctx, cfg, token)
					if err != nil {
						return "", err
					}
					remote := prepared.Remote
					remote.Token = write
					runner := hook.Runner{Git: git, Repo: filepath.Join(cfg.StateDir, "clones", repository.Alias+".git"), Keep: lock}
					now, err := publish.DeleteBranch(ctx, publish.Delivery{Hooks: runner, Remote: remote, Branch: branch, Expected: tip})
					var refused workspace.Refusal
					if errors.As(err, &refused) { // The branch stays, and a repeat would not help.
						tellCtx(ctx, "the remote branch of landed work stays: "+err.Error())
						return now, nil
					}
					return now, err
				}
			}
			return prepared, nil
		},
	}
	got, err := workspace.Retire(ctx, git, setup, session, r.Handle, r.Discard, guard)
	return retiredCtx(ctx, got, err)
}

// noOpenPull reads the pull requests of the branch of a workspace, into every
// branch.
func noOpenPull(ctx context.Context, reader forge.Reader, repo, branch string) error {
	pulls, err := reader.Pulls(ctx, repo, branch, "")
	if err != nil {
		return errPullsRead
	}
	if found, _ := publish.Matching(pulls, "", "", 0); len(found) > 0 {
		return errPullOpen
	}
	return nil
}

// branchUsed reports whether an open pull request has the branch as its head or its
// base.
func branchUsed(ctx context.Context, reader forge.Reader, repo, branch string) (bool, error) {
	err := noOpenPull(ctx, reader, repo, branch)
	if errors.Is(err, errPullOpen) {
		return true, nil
	}
	bases, ok := reader.(forge.BaseReader)
	if err == nil && ok {
		if pulls, err := bases.PullsInto(ctx, repo, branch); err == nil {
			return len(pulls) > 0, nil
		}
	}
	return false, errPullsRead
}

// retired maps a result of workspace.Retire to the contract.
func retired(got contract.Retired, err error) contract.Response {
	return retiredCtx(nil, got, err)
}

func retiredCtx(ctx context.Context, got contract.Retired, err error) contract.Response {
	var local workspace.LocalError
	var scanned *scanFailed
	var preparedRefusal retireRefusal
	switch {
	case err == nil:
		return contract.Response{Outcome: contract.OK, Data: got}
	case errors.As(err, &preparedRefusal):
		return preparedRefusal.res
	case errors.Is(err, workspace.ErrUncertain):
		res := answerCtx(ctx, nil, err)
		if got.Handle != "" {
			res.Data = got
		}
		return res
	case errors.Is(err, workspace.ErrNotConfirmed):
		return stale("discard")
	case errors.As(err, &scanned) && scanned.ran:
		return unmet(scanned.text)
	case errors.As(err, &scanned):
		return refusal(contract.BackendUnavailable, "", scanned.text)
	case errors.Is(err, workspace.ErrNotHolder):
		return contract.Response{Outcome: contract.Refused, Reason: contract.NotHolder}
	case errors.Is(err, workspace.ErrResolving):
		return refusal(contract.Unresolved, "", heldText+" The discard of retire does not end it.")
	case errors.Is(err, workspace.ErrMerging):
		return refusal(contract.Unresolved, "", "A refresh of this workspace was interrupted. Only refresh ends it, discard does not.")
	case errors.Is(err, workspace.ErrUnpushed):
		return refusal(contract.Unresolved, "", "The push of a refresh is not confirmed. Call refresh again. "+
			"If the pull request has closed, give the work up by retire with discard.")
	case errors.Is(err, workspace.ErrPending):
		return refusal(contract.Unresolved, "", "A publication is finished by publish with empty paths, "+
			"or given up by retire with discard. If the preparation is unfinished, ask the operator.")
	case errors.Is(err, errPullOpen):
		return contract.Response{Outcome: contract.Refused, Reason: contract.PullRequestOpen}
	case errors.Is(err, errPullsRead):
		return refuseCtx(ctx, err.Error())
	case errors.As(err, &local):
		return refusal(contract.LocalChanges, "", local.Error())
	case err == workspace.ErrInUse:
		return refusal(contract.Busy, "", workspace.ErrInUse.Error())
	case errors.Is(err, workspace.ErrInUse):
		tellCtx(ctx, err.Error())
		return refusal(contract.Busy, "", workspace.ErrUseUnknown.Error())
	case errors.Is(err, store.ErrBusy):
		return contract.Response{Outcome: contract.Refused, Reason: contract.Busy}
	}
	return refusedPreview(ctx, err)
}
